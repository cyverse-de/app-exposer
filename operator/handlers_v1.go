package operator

import (
	"context"
	"net/http"
	"slices"

	"github.com/cyverse-de/app-exposer/constants"
	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
	"github.com/cyverse-de/app-exposer/operatorclient"
	"github.com/cyverse-de/app-exposer/vicebuild"
	"github.com/labstack/echo/v4"

	appsv1 "k8s.io/api/apps/v1"
	apiv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
)

// Handlers for the v1 operator API (operatorapi/v1/openapi.yaml). Routes whose
// behaviour is unchanged from the unversioned API reuse those handlers
// directly; the ones here translate the k8s view into the neutral v1 shapes.

// RegisterV1Routes registers the v1 operator API (operatorapi/v1/openapi.yaml)
// on g. The caller is responsible for g's auth middleware.
func (op *Operator) RegisterV1Routes(g *echo.Group) {
	g.GET(opapi.RouteInfo, op.HandleInfoV1)
	g.GET(opapi.RouteCapacity, op.HandleCapacity)
	g.POST(opapi.RouteAnalyses, op.HandleLaunchV1)
	g.GET(opapi.RouteAnalyses, op.HandleListV1)

	a := g.Group(opapi.RouteAnalysis)
	a.GET("", op.HandleGetAnalysisV1)
	a.DELETE("", op.HandleDeleteV1)
	a.POST(opapi.RouteSaveAndExit, op.HandleSaveAndExit)
	a.POST(opapi.RouteDownloadInputFiles, op.HandleDownloadInputFiles)
	a.POST(opapi.RouteSaveOutputFiles, op.HandleSaveOutputFiles)
	a.POST(opapi.RouteSuspend, op.HandleSuspendNotSupportedV1)
	a.POST(opapi.RouteResume, op.HandleSuspendNotSupportedV1)
	a.GET(opapi.RouteURLReady, op.HandleURLReady)
	a.GET(opapi.RoutePermissions, op.HandleGetPermissions)
	a.PUT(opapi.RoutePermissions, op.HandleUpdatePermissions)
	a.GET(opapi.RouteSessions, op.HandleGetActiveSessions)
	a.POST(opapi.RouteLogoutUser, op.HandleLogoutUser)
	a.GET(opapi.RouteLogs, op.HandleLogsV1)
	a.GET(opapi.RouteInstances, op.HandleInstancesV1)

	g.PUT(opapi.RouteImageCache, op.HandleCacheImages)
	g.POST(opapi.RouteImageCacheRefresh, op.HandleRefreshCachedImages)
	g.DELETE(opapi.RouteImageCache, op.HandleRemoveCachedImages)
	g.GET(opapi.RouteImageCache, op.HandleListCachedImages)
	g.GET(opapi.RouteImageCacheEntry, op.HandleGetCachedImage)
	g.DELETE(opapi.RouteImageCacheEntry, op.HandleDeleteCachedImage)
}

// componentContainers maps v1 log components onto this operator's container
// names: the inverse of the client's container-to-component translation.
var componentContainers = func() map[string]string {
	m := make(map[string]string, len(operatorclient.LegacyContainerComponents))
	for container, component := range operatorclient.LegacyContainerComponents {
		m[component] = container
	}
	return m
}()

// HandleInfoV1 describes this operator's contract version and features.
func (o *Operator) HandleInfoV1(c echo.Context) error {
	var specVersions []int
	if !o.disableSpecLaunch {
		specVersions = []int{opapi.CurrentSpecVersion}
	}
	return c.JSON(http.StatusOK, opapi.Info{
		APIVersion:   opapi.APIVersion,
		OperatorKind: opapi.OperatorKindVICE,
		SpecVersions: specVersions,
		BaseURL:      o.frontendBaseURL,
		ClusterName:  o.clusterName,
		Features:     o.features(),
	})
}

// features is the feature set this operator advertises in /v1/info and
// enforces at launch. Suspend is always false.
func (o *Operator) features() opapi.Features {
	return opapi.Features{
		GPU:            o.gpuVendor != "",
		DataStoreMount: o.useCSIDriver,
		FileTransfers:  true,
		ImageCache:     true,
		AnalysisKinds:  []opapi.AnalysisKind{opapi.AnalysisKindVICE},
	}
}

// HandleLaunchV1 launches an analysis from an AnalysisSpec and returns its
// initial description.
func (o *Operator) HandleLaunchV1(c echo.Context) error {
	ctx := c.Request().Context()
	if o.disableSpecLaunch {
		return echo.NewHTTPError(http.StatusServiceUnavailable, "spec launch is disabled on this operator")
	}
	var spec opapi.AnalysisSpec
	if err := c.Bind(&spec); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	if f := spec.UnsupportedFeature(o.features()); f != "" {
		return echo.NewHTTPError(http.StatusUnprocessableEntity, "this operator does not support "+f+", which the analysis needs")
	}
	if err := o.launchFromSpec(ctx, &spec); err != nil {
		return err
	}
	// The analysis exists now, so the launch must report success: a 5xx here
	// would send the scheduler to launch it again on another operator.
	a, err := o.getAnalysis(ctx, string(spec.AnalysisID))
	if err != nil {
		log.Warnf("analysis %s launched but describing it failed; answering from the spec. "+
			"This usually means the k8s API was briefly unavailable after the apply: %v", spec.AnalysisID, err)
		dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
			Labels:            vicebuild.BuildLabels(&spec),
			CreationTimestamp: metav1.Now(),
		}}
		described := o.analysisFromK8s(dep, nil)
		a = &described
	}
	return c.JSON(http.StatusCreated, a)
}

// HandleListV1 lists analyses matching the v1 equality filters.
func (o *Operator) HandleListV1(c echo.Context) error {
	ctx := c.Request().Context()
	query := c.QueryParams()
	for k := range query {
		if !slices.Contains(opapi.ListFilters, k) {
			return echo.NewHTTPError(http.StatusBadRequest, "unknown filter "+k)
		}
	}
	sel := labels.Set{constants.AppTypeLabel: string(constants.Interactive)}
	for _, f := range opapi.ListFilters {
		// Every v1 filter name is also the label the operator stamps. A filter
		// that is present but empty still applies, so it can't widen the result.
		if query.Has(f) {
			sel[f] = query.Get(f)
		}
	}
	analyses, err := o.listAnalyses(ctx, metav1.ListOptions{LabelSelector: sel.AsSelector().String()})
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, opapi.AnalysisList{Analyses: analyses})
}

// HandleGetAnalysisV1 describes one analysis, or returns 404.
func (o *Operator) HandleGetAnalysisV1(c echo.Context) error {
	analysisID, err := requiredParam(c, opapi.AnalysisIDParam)
	if err != nil {
		return err
	}
	a, err := o.getAnalysis(c.Request().Context(), analysisID)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, a)
}

// HandleDeleteV1 removes an analysis. Deleting an analysis that does not exist
// succeeds, so callers can retry freely.
func (o *Operator) HandleDeleteV1(c echo.Context) error {
	analysisID, err := requiredParam(c, opapi.AnalysisIDParam)
	if err != nil {
		return err
	}
	if err := o.deleteAnalysisResources(c.Request().Context(), analysisID); err != nil {
		log.Errorf("v1 delete failed for analysis %s; this usually means the k8s API rejected or timed out "+
			"a list or delete of one of its resources, and a retry is safe: %v", analysisID, err)
		return echo.NewHTTPError(http.StatusInternalServerError, "failed to delete analysis resources; see operator logs")
	}
	return c.NoContent(http.StatusNoContent)
}

// HandleSuspendNotSupportedV1 answers suspend and resume, which this operator
// does not implement (Features.Suspend is false).
func (o *Operator) HandleSuspendNotSupportedV1(c echo.Context) error {
	return echo.NewHTTPError(http.StatusNotImplemented, "this operator does not support suspending analyses")
}

// HandleInstancesV1 lists the pods backing an analysis as v1 instances.
func (o *Operator) HandleInstancesV1(c echo.Context) error {
	analysisID, err := requiredParam(c, opapi.AnalysisIDParam)
	if err != nil {
		return err
	}
	pods, err := o.clientset.CoreV1().Pods(o.namespace).List(c.Request().Context(), analysisLabelSelector(analysisID))
	if err != nil {
		return echo.NewHTTPError(http.StatusInternalServerError, err.Error())
	}
	instances := make([]opapi.Instance, 0, len(pods.Items))
	for _, p := range pods.Items {
		instances = append(instances, opapi.Instance{
			Name:    p.Name,
			State:   string(p.Status.Phase),
			Ready:   isPodReady(p),
			Message: waitingReason(&p),
		})
	}
	return c.JSON(http.StatusOK, opapi.InstanceList{Instances: instances})
}

// HandleLogsV1 translates the v1 component parameter into this operator's
// container name and serves the request with HandleLogs, whose response
// shape v1 shares.
func (o *Operator) HandleLogsV1(c echo.Context) error {
	// Read the raw URL rather than c.QueryParam, which would cache the query
	// before it is rewritten below.
	q := c.Request().URL.Query()
	component := q.Get(opapi.LogsComponent)
	if component == "" {
		component = opapi.ComponentApp
	}
	container, ok := componentContainers[component]
	if !ok {
		return echo.NewHTTPError(http.StatusBadRequest, "unknown log component "+component)
	}
	q.Del(opapi.LogsComponent)
	q.Set("container", container)
	c.Request().URL.RawQuery = q.Encode()
	return o.HandleLogs(c)
}

// getAnalysis describes one analysis, returning a 404 HTTPError when it has
// no Deployment.
func (o *Operator) getAnalysis(ctx context.Context, analysisID string) (*opapi.Analysis, error) {
	analyses, err := o.listAnalyses(ctx, analysisLabelSelector(analysisID))
	if err != nil {
		return nil, err
	}
	if len(analyses) == 0 {
		return nil, echo.NewHTTPError(http.StatusNotFound, "analysis not found")
	}
	return &analyses[0], nil
}

// listAnalyses describes every analysis whose Deployment matches opts, using
// one Deployment list and one pod list.
func (o *Operator) listAnalyses(ctx context.Context, opts metav1.ListOptions) ([]opapi.Analysis, error) {
	deps, err := o.clientset.AppsV1().Deployments(o.namespace).List(ctx, opts)
	if err != nil {
		return nil, echo.NewHTTPError(http.StatusInternalServerError, err.Error())
	}
	pods, err := o.clientset.CoreV1().Pods(o.namespace).List(ctx, opts)
	if err != nil {
		return nil, echo.NewHTTPError(http.StatusInternalServerError, err.Error())
	}
	podsByAnalysis := make(map[string][]apiv1.Pod, len(deps.Items))
	for _, p := range pods.Items {
		id := p.Labels[constants.AnalysisIDLabel]
		podsByAnalysis[id] = append(podsByAnalysis[id], p)
	}
	analyses := make([]opapi.Analysis, 0, len(deps.Items))
	for i := range deps.Items {
		dep := &deps.Items[i]
		analyses = append(analyses, o.analysisFromK8s(dep, podsByAnalysis[dep.Labels[constants.AnalysisIDLabel]]))
	}
	return analyses, nil
}
