package httphandlers

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"sync"

	"github.com/cyverse-de/app-exposer/adapter"
	"github.com/cyverse-de/app-exposer/apps"
	"github.com/cyverse-de/app-exposer/common"
	"github.com/cyverse-de/app-exposer/constants"
	"github.com/cyverse-de/app-exposer/db"
	"github.com/cyverse-de/app-exposer/imagecheck"
	"github.com/cyverse-de/app-exposer/incluster"
	"github.com/cyverse-de/app-exposer/operatorclient"
	"github.com/cyverse-de/app-exposer/reporting"
	"github.com/cyverse-de/model/v10"
	"github.com/labstack/echo/v4"
	"k8s.io/client-go/kubernetes"
)

var log = common.Log

// AnalysisLaunch is an alias for model.Analysis used as the HTTP request body
// for launching a VICE analysis.
type AnalysisLaunch model.Analysis

// HTTPHandlers holds the dependencies for all app-exposer HTTP handlers.
// launchSemaphore caps the number of in-flight launchAsync goroutines so
// workshop-scale bursts can't exhaust memory, goroutine budget, or flood
// downstream operators with simultaneous POSTs. Its capacity is set at
// construction time from the --max-concurrent-launches flag.
type HTTPHandlers struct {
	incluster       *incluster.Incluster
	apps            *apps.Apps
	clientset       kubernetes.Interface
	batchadapter    *adapter.JEXAdapter
	scheduler       *operatorclient.Scheduler
	db              *db.Database
	imageChecker    *imagecheck.Checker
	launchSemaphore chan struct{}
}

// DefaultMaxConcurrentLaunches bounds concurrent launchAsync goroutines per
// app-exposer instance unless --max-concurrent-launches overrides it. Set
// conservatively to contain workshop bursts without impacting steady-state
// traffic.
const DefaultMaxConcurrentLaunches = 50

// New creates an HTTPHandlers with the provided dependencies injected.
// maxConcurrentLaunches caps in-flight launchAsync goroutines; pass 0 to
// use DefaultMaxConcurrentLaunches.
func New(incluster *incluster.Incluster, apps *apps.Apps, clientset kubernetes.Interface, batchadapter *adapter.JEXAdapter, db *db.Database, imageChecker *imagecheck.Checker, maxConcurrentLaunches int) *HTTPHandlers {
	if maxConcurrentLaunches <= 0 {
		maxConcurrentLaunches = DefaultMaxConcurrentLaunches
	}
	return &HTTPHandlers{
		incluster:       incluster,
		apps:            apps,
		clientset:       clientset,
		batchadapter:    batchadapter,
		db:              db,
		imageChecker:    imageChecker,
		launchSemaphore: make(chan struct{}, maxConcurrentLaunches),
	}
}

// SetScheduler configures the operator scheduler for multi-cluster routing.
// When set, launches and lifecycle operations are routed to remote operators.
func (h *HTTPHandlers) SetScheduler(s *operatorclient.Scheduler) {
	h.scheduler = s
	h.incluster.SetScheduler(s)
}

// GetScheduler returns the operator scheduler.
func (h *HTTPHandlers) GetScheduler() *operatorclient.Scheduler {
	return h.scheduler
}

// operatorLabelParams is the set of query parameter names that the vice-operator
// understands as K8s label selectors on the GET /analyses listing endpoint.
// Any other params (pagination, sort, phase, etc.) must be stripped before
// forwarding, as the operator passes all query params directly to the K8s API
// as label selectors and unknown keys will cause list errors.
var operatorLabelParams = map[string]struct{}{
	constants.AnalysisIDLabel: {},
	constants.AppIDLabel:      {},
	constants.AppNameLabel:    {},
	constants.ExternalIDLabel: {},
	constants.UsernameLabel:   {},
	constants.UserIDLabel:     {},
	constants.SubdomainLabel:  {},
}

// operatorListingParams returns a copy of params containing only the keys
// that the vice-operator listing endpoint understands.
func operatorListingParams(params url.Values) url.Values {
	filtered := url.Values{}
	for k, v := range params {
		if _, ok := operatorLabelParams[k]; ok {
			filtered[k] = v
		}
	}
	return filtered
}

// aggregateListing queries all configured operators in parallel, applying the
// provided filters, and merges the results into a single ResourceInfo.
// Partial results are returned if some operators are unreachable.
func (h *HTTPHandlers) aggregateListing(ctx context.Context, params url.Values) (*reporting.ResourceInfo, []OperatorError, error) {
	merged := reporting.NewResourceInfo()
	clients := h.scheduler.Clients()
	if len(clients) == 0 {
		return merged, nil, nil
	}

	opParams := operatorListingParams(params)

	type result struct {
		info *reporting.ResourceInfo
		name string
		err  error
	}
	results := make([]result, len(clients))

	var wg sync.WaitGroup
	for i, client := range clients {
		wg.Go(func() {
			info, err := client.Listing(ctx, opParams)
			results[i] = result{info: info, name: client.Name(), err: err}
		})
	}
	wg.Wait()

	var opErrs []OperatorError
	for _, r := range results {
		if r.err != nil {
			log.Errorf("error listing analyses from operator %s: %v", r.name, r.err)
			opErrs = append(opErrs, OperatorError{Operator: r.name, Error: r.err.Error()})
			continue
		}
		merged.Deployments = append(merged.Deployments, r.info.Deployments...)
		merged.Pods = append(merged.Pods, r.info.Pods...)
		merged.ConfigMaps = append(merged.ConfigMaps, r.info.ConfigMaps...)
		merged.Services = append(merged.Services, r.info.Services...)
		merged.Ingresses = append(merged.Ingresses, r.info.Ingresses...)
		merged.Routes = append(merged.Routes, r.info.Routes...)
	}

	reporting.SortByCreationTime(merged)
	return merged, opErrs, nil
}

// OperatorError represents an error returned by an operator during a listing
// request.
type OperatorError struct {
	Operator string `json:"operator"`
	Error    string `json:"error"`
}

// aggregatedFailureResponse is the JSON body returned when every configured
// operator failed and no listing data is available.
type aggregatedFailureResponse struct {
	Message        string          `json:"error"`
	OperatorErrors []OperatorError `json:"operator_errors"`
}

// respondAggregated writes the response for an aggregateListing result. When
// no results are present and at least one operator errored, it returns 502
// Bad Gateway — the alternative (200 with an empty list) silently hides a
// cluster-wide outage. Callers pass the populated response body whose type
// is expected to carry a JSON-omitempty OperatorErrors field so partial-
// success can be surfaced without changing the 200 path for healthy clusters.
func respondAggregated(c echo.Context, body any, opErrs []OperatorError, hasResults bool) error {
	if !hasResults && len(opErrs) > 0 {
		return c.JSON(http.StatusBadGateway, aggregatedFailureResponse{
			Message:        "all operators unreachable or returned errors",
			OperatorErrors: opErrs,
		})
	}
	return c.JSON(http.StatusOK, body)
}

// ResourceInfoResponse wraps reporting.ResourceInfo with the list of
// per-operator errors encountered during aggregation. Consumers that care
// only about the resource data can keep ignoring the new field thanks to
// omitempty.
type ResourceInfoResponse struct {
	reporting.ResourceInfo
	OperatorErrors []OperatorError `json:"operator_errors,omitempty"`
}

// ExternalIDResp is the response body for the AdminGetExternalIDHandler endpoint.
type ExternalIDResp struct {
	ExternalID string `json:"external_id" example:"bb52aefb-e021-4ece-89e5-fd73ce30643c"`
}

// AdminGetExternalIDHandler returns the external ID associated with the analysis ID.
// There is only one external ID for each VICE analysis, unlike non-VICE analyses.
//
//	@ID				admin-get-external-id
//	@Summary		Returns external ID
//	@Description	Returns the external ID associated with the provided analysis ID.
//	@Description	Only returns the first external ID in multi-step analyses.
//	@Produces		json
//	@Param			analysis-id	path		string	true	"analysis UUID"	minLength(36)	maxLength(36)
//	@Success		200			{object}	ExternalIDResp
//	@Failure		500			{object}	common.ErrorResponse
//	@Failure		400			{object}	common.ErrorResponse	"id parameter is empty"
//	@Router			/vice/admin/analyses/{analysis-id}/external-id [get]
func (h *HTTPHandlers) AdminGetExternalIDHandler(c echo.Context) error {
	ctx := c.Request().Context()

	analysisID := constants.AnalysisID(c.Param(constants.AnalysisIDLabel))
	if analysisID == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "id parameter is empty")
	}

	externalID, err := h.incluster.GetExternalIDByAnalysisID(ctx, analysisID)
	if err != nil {
		return err
	}

	return c.JSON(http.StatusOK, ExternalIDResp{ExternalID: string(externalID)})
}

// AsyncData contains metadata that is computed asynchronously after job launch:
// the analysis ID, the routing subdomain, and the user's login IP.
type AsyncData struct {
	AnalysisID string `json:"analysisID"`
	Subdomain  string `json:"subdomain"`
	IPAddr     string `json:"ipAddr"`
}

// AsyncDataHandler returns data that is generated asynchronously from the job launch.
//
//	@ID				async-data
//	@Summary		Returns data that is generated asynchronously from the job launch.
//	@Description	Returns data that is applied to analyses outside of an API call.
//	@Description	The returned data is not returned asynchronously, despite the name of the call.
//	@Param			external-id	query		string	true	"External ID"
//	@Success		200			{object}	AsyncData
//	@Failure		500			{object}	common.ErrorResponse
//	@Failure		400			{object}	common.ErrorResponse
//	@Router			/vice/async-data [get]
func (h *HTTPHandlers) AsyncDataHandler(c echo.Context) error {
	ctx := c.Request().Context()
	externalID := constants.ExternalID(c.QueryParam(constants.ExternalIDLabel))
	if externalID == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "external-id not set")
	}

	analysisID, err := h.apps.GetAnalysisIDByExternalID(ctx, externalID)
	if errors.Is(err, sql.ErrNoRows) {
		return echo.NewHTTPError(http.StatusNotFound, "analysis not found for external ID")
	}
	if err != nil {
		log.Errorf("error looking up analysis for external ID %s; the database may be unreachable: %v", externalID, err)
		return echo.NewHTTPError(http.StatusInternalServerError, "failed to look up analysis")
	}

	client, err := h.operatorClientForAnalysis(ctx, analysisID)
	if err != nil {
		log.Errorf("operator routing unavailable for analysis %s: %v", analysisID, err)
		return echo.NewHTTPError(http.StatusServiceUnavailable, "operator routing temporarily unavailable")
	}
	if client == nil {
		return echo.NewHTTPError(http.StatusNotFound, "analysis not found on any operator")
	}

	analysis, err := client.GetAnalysis(ctx, analysisID)
	if operatorclient.IsNotFound(err) {
		return echo.NewHTTPError(http.StatusNotFound, "analysis not found on its operator")
	}
	if err != nil {
		return echo.NewHTTPError(http.StatusInternalServerError, err.Error())
	}
	userID := analysis.UserID
	if analysis.ExternalID != externalID || userID == "" {
		return echo.NewHTTPError(http.StatusNotFound, "user-id not found for analysis")
	}

	subdomain := common.Subdomain(userID, string(externalID))
	ipAddr, err := h.apps.GetUserIP(ctx, userID)
	if err != nil {
		log.Errorf("error looking up the login IP of user %s; the database may be unreachable: %v", userID, err)
		return echo.NewHTTPError(http.StatusInternalServerError, "failed to look up user login")
	}

	return c.JSON(http.StatusOK, AsyncData{
		AnalysisID: string(analysisID),
		Subdomain:  subdomain,
		IPAddr:     ipAddr,
	})
}
