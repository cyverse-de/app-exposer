package operatorclient

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/cyverse-de/app-exposer/constants"
	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
)

// ErrSuspendNotSupported is returned by Suspend and Resume when the operator
// does not advertise Features.Suspend, including every legacy operator.
var ErrSuspendNotSupported = errors.New("operator does not support suspending analyses")

// ErrResumeHoldNotSupported is returned by HoldResume when the operator does
// not advertise Features.ResumeHold.
var ErrResumeHoldNotSupported = errors.New("operator does not support resume holds")

// LegacyContainerComponents maps vice-operator container names onto v1 log
// components. The legacy logs route took container names, and app-exposer's
// own logs endpoint still does, so the client translates them for v1.
var LegacyContainerComponents = map[string]string{
	constants.AnalysisContainerName:      opapi.ComponentApp,
	constants.VICEProxyContainerName:     opapi.ComponentProxy,
	constants.FileTransfersContainerName: opapi.ComponentTransfers,
}

// IsNotFound reports whether err is an operator 404.
func IsNotFound(err error) bool {
	var se *HTTPStatusError
	return errors.As(err, &se) && se.StatusCode == http.StatusNotFound
}

// Info returns the operator's /v1/info document, or nil for a legacy operator
// that predates the v1 API. The answer is cached for the life of the Client;
// Scheduler.Sync rebuilds clients, so an upgraded operator is picked up on the
// next sync. Probe failures are not cached. The lock is not held during the
// probe, so concurrent first callers may each probe, but none waits on
// another's slow request.
func (c *Client) Info(ctx context.Context) (*opapi.Info, error) {
	c.infoMu.Lock()
	info, known := c.info, c.infoKnown
	c.infoMu.Unlock()
	if known {
		return info, nil
	}

	var probed opapi.Info
	err := c.doJSON(ctx, http.MethodGet, c.baseURL.JoinPath(opapi.PathPrefix, opapi.RouteInfo), nil, &probed)
	switch {
	case IsNotFound(err):
		log.Infof("operator %s has no %s%s; using the legacy API", c.name, opapi.PathPrefix, opapi.RouteInfo)
		info = nil
	case err != nil:
		return nil, fmt.Errorf("probing operator %s API version: %w", c.name, err)
	default:
		info = &probed
	}

	c.infoMu.Lock()
	defer c.infoMu.Unlock()
	c.info, c.infoKnown = info, true
	return info, nil
}

// forgetInfo makes the next Info call probe the operator again.
func (c *Client) forgetInfo() {
	c.infoMu.Lock()
	defer c.infoMu.Unlock()
	c.info, c.infoKnown = nil, false
}

// apiPrefix returns the path prefix for this operator's API: "/v1" for a v1
// operator and "" for a legacy one.
func (c *Client) apiPrefix(ctx context.Context) (string, error) {
	info, err := c.Info(ctx)
	if err != nil {
		return "", err
	}
	if info == nil {
		return "", nil
	}
	return opapi.PathPrefix, nil
}

// isV1 reports whether the operator serves the v1 API.
func (c *Client) isV1(ctx context.Context) (bool, error) {
	prefix, err := c.apiPrefix(ctx)
	return prefix != "", err
}

// v1AnalysisURL builds a /v1/analyses/{id}/... URL.
func (c *Client) v1AnalysisURL(analysisID AnalysisID, subpath string) *url.URL {
	return c.baseURL.JoinPath(opapi.PathPrefix, opapi.RouteAnalyses, string(analysisID), subpath)
}

// ListAnalyses returns the operator's analyses matching filters, keyed by the
// opapi.Filter* names. Legacy operators are listed through their k8s-shaped
// listing and converted.
func (c *Client) ListAnalyses(ctx context.Context, filters map[string]string) ([]opapi.Analysis, error) {
	v1, err := c.isV1(ctx)
	if err != nil {
		return nil, err
	}

	params := make(url.Values, len(filters))
	for k, v := range filters {
		params.Set(k, v)
	}

	if !v1 {
		// Every v1 filter name is also a label the legacy listing selects on.
		info, err := c.legacyListing(ctx, params)
		if err != nil {
			return nil, err
		}
		return analysesFromResourceInfo(info), nil
	}

	u := c.baseURL.JoinPath(opapi.PathPrefix, opapi.RouteAnalyses)
	u.RawQuery = params.Encode()
	var list opapi.AnalysisList
	if err := c.doJSON(ctx, http.MethodGet, u, nil, &list); err != nil {
		return nil, fmt.Errorf("operator %s: listing analyses: %w", c.name, err)
	}
	return list.Analyses, nil
}

// GetAnalysis describes one analysis. A missing analysis yields an error for
// which IsNotFound is true.
func (c *Client) GetAnalysis(ctx context.Context, analysisID AnalysisID) (*opapi.Analysis, error) {
	v1, err := c.isV1(ctx)
	if err != nil {
		return nil, err
	}
	if !v1 {
		analyses, err := c.ListAnalyses(ctx, map[string]string{opapi.FilterAnalysisID: string(analysisID)})
		if err != nil {
			return nil, err
		}
		if len(analyses) == 0 {
			return nil, &HTTPStatusError{StatusCode: http.StatusNotFound, Body: "analysis not found"}
		}
		return &analyses[0], nil
	}

	var a opapi.Analysis
	if err := c.doJSON(ctx, http.MethodGet, c.v1AnalysisURL(analysisID, ""), nil, &a); err != nil {
		return nil, err
	}
	return &a, nil
}

// Suspend asks the operator to suspend an analysis. Returns
// ErrSuspendNotSupported when the operator lacks the feature.
func (c *Client) Suspend(ctx context.Context, analysisID AnalysisID) error {
	return c.suspendOrResume(ctx, analysisID, opapi.RouteSuspend)
}

// Resume asks the operator to resume a suspended analysis. Returns
// ErrSuspendNotSupported when the operator lacks the feature.
func (c *Client) Resume(ctx context.Context, analysisID AnalysisID) error {
	return c.suspendOrResume(ctx, analysisID, opapi.RouteResume)
}

// HoldResume keeps user traffic from resuming an analysis until the next
// Resume, which clears the hold. Returns ErrResumeHoldNotSupported when the
// operator lacks the feature.
func (c *Client) HoldResume(ctx context.Context, analysisID AnalysisID) error {
	info, err := c.Info(ctx)
	if err != nil {
		return err
	}
	if info == nil || !info.Features.ResumeHold {
		return ErrResumeHoldNotSupported
	}
	u := c.v1AnalysisURL(analysisID, opapi.RouteResumeHold)
	log.Infof("operator %s: PUT %s (analysis %s)", c.name, u, analysisID)
	if err := c.doJSON(ctx, http.MethodPut, u, nil, nil); err != nil {
		return fmt.Errorf("operator %s: hold analysis %s: %w", c.name, analysisID, err)
	}
	return nil
}

func (c *Client) suspendOrResume(ctx context.Context, analysisID AnalysisID, route string) error {
	info, err := c.Info(ctx)
	if err != nil {
		return err
	}
	if info == nil || !info.Features.Suspend {
		return ErrSuspendNotSupported
	}
	u := c.v1AnalysisURL(analysisID, route)
	log.Infof("operator %s: POST %s (analysis %s)", c.name, u, analysisID)
	if err := c.doJSON(ctx, http.MethodPost, u, nil, nil); err != nil {
		return fmt.Errorf("operator %s: %s analysis %s: %w", c.name, strings.TrimPrefix(route, "/"), analysisID, err)
	}
	return nil
}

// toV1LogParams rewrites legacy logs query parameters for the v1 route, which
// names a component instead of a container. ok is false when the container
// has no v1 component.
func toV1LogParams(params url.Values) (out url.Values, ok bool) {
	out = make(url.Values, len(params))
	for k, v := range params {
		out[k] = v
	}
	container := out.Get("container")
	if container == "" {
		return out, true
	}
	component, ok := LegacyContainerComponents[container]
	if !ok {
		return nil, false
	}
	out.Del("container")
	out.Set(opapi.LogsComponent, component)
	return out, true
}
