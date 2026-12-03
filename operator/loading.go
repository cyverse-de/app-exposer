package operator

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/cyverse-de/app-exposer/constants"
	"github.com/cyverse-de/app-exposer/vicepages"
	"github.com/labstack/echo/v4"
	apiv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
)

// errAnalysisNotFound is returned by resolveSubdomain when no deployment
// matches the subdomain. Callers use this to distinguish "not found" (404)
// from infrastructure errors (500).
var errAnalysisNotFound = errors.New("analysis not found")

// waitingRefreshSeconds is the interval between page reloads on the waiting page.
const waitingRefreshSeconds = 5

// computeStage determines the loading stage from pod state and resource readiness.
// Returns the stage and an error message (empty if no error).
func computeStage(pods []apiv1.Pod, depReady, svcExists bool) (vicepages.Stage, string) {
	if len(pods) == 0 {
		return vicepages.StageDeploying, ""
	}

	// Check for error conditions first.
	for _, pod := range pods {
		for _, cs := range pod.Status.ContainerStatuses {
			if cs.RestartCount > 2 && cs.State.Waiting != nil {
				reason := cs.State.Waiting.Reason
				if reason == "CrashLoopBackOff" || reason == "Error" {
					return vicepages.StageError, fmt.Sprintf("container %q is in %s (restarted %d times)",
						cs.Name, reason, cs.RestartCount)
				}
			}
		}
	}

	// Check if all pods are pending.
	allPending := true
	for _, pod := range pods {
		if pod.Status.Phase != apiv1.PodPending {
			allPending = false
			break
		}
	}
	if allPending {
		return vicepages.StageDeploying, ""
	}

	// Check if deployment is ready and service exists.
	if depReady && svcExists {
		return vicepages.StageReady, ""
	}

	// Check if all pod containers are ready.
	allContainersReady := true
	for _, pod := range pods {
		if !isPodReady(pod) {
			allContainersReady = false
			break
		}
	}
	if allContainersReady {
		return vicepages.StageAlmostReady, ""
	}

	return vicepages.StageStarting, ""
}

// buildLoadingPodInfo converts K8s Pod objects to vicepages.LoadingPodInfo.
func buildLoadingPodInfo(pods []apiv1.Pod) []vicepages.LoadingPodInfo {
	result := make([]vicepages.LoadingPodInfo, 0, len(pods))
	for _, pod := range pods {
		var totalRestarts int32
		var containers []vicepages.LoadingContainerStatus

		for _, cs := range pod.Status.ContainerStatuses {
			totalRestarts += cs.RestartCount
			containers = append(containers, containerStatusToLoading(cs))
		}
		for _, cs := range pod.Status.InitContainerStatuses {
			totalRestarts += cs.RestartCount
			containers = append(containers, containerStatusToLoading(cs))
		}

		result = append(result, vicepages.LoadingPodInfo{
			Name:              pod.Name,
			Phase:             string(pod.Status.Phase),
			Ready:             isPodReady(pod),
			RestartCount:      totalRestarts,
			ContainerStatuses: containers,
		})
	}
	return result
}

// containerStatusToLoading converts a K8s ContainerStatus to vicepages.LoadingContainerStatus.
func containerStatusToLoading(cs apiv1.ContainerStatus) vicepages.LoadingContainerStatus {
	state, reason := containerStateString(cs.State)
	return vicepages.LoadingContainerStatus{
		Name:         cs.Name,
		State:        state,
		Reason:       reason,
		Ready:        cs.Ready,
		RestartCount: cs.RestartCount,
	}
}

// containerStateString returns a human-readable state and reason from a ContainerState.
func containerStateString(state apiv1.ContainerState) (string, string) {
	if state.Running != nil {
		return "running", ""
	}
	if state.Waiting != nil {
		return "waiting", state.Waiting.Reason
	}
	if state.Terminated != nil {
		return "terminated", state.Terminated.Reason
	}
	return "unknown", ""
}

// HandleLoadingPage serves the loading page HTML for the analysis identified
// by the request's Host header subdomain.
func (o *Operator) HandleLoadingPage(c echo.Context) error {
	ctx := c.Request().Context()
	host := c.Request().Host

	analysisID, appName, err := o.resolveSubdomain(ctx, host)
	if err != nil {
		if errors.Is(err, errAnalysisNotFound) {
			// No analysis exists for this subdomain yet. Serve a waiting
			// page that periodically reloads until the analysis-specific
			// HTTPRoute takes over.
			return renderWaitingPage(c)
		}
		log.Errorf("resolveSubdomain failed for host %q: %v", host, err)
		return echo.NewHTTPError(http.StatusInternalServerError, "Failed to look up analysis.")
	}

	html, err := vicepages.LoadingPageHTML(vicepages.LoadingPage{
		AppName:    appName,
		AnalysisID: analysisID,
		TimeoutMs:  o.loadingTimeoutMs,
	})
	if err != nil {
		log.Errorf("rendering loading page for analysis %s: %v", analysisID, err)
		return echo.NewHTTPError(http.StatusInternalServerError, "failed to render loading page")
	}
	return c.HTML(http.StatusOK, html)
}

// HandleLoadingStatus returns the current loading status for the analysis
// identified by the request's Host header subdomain. If the analysis is ready,
// performs the route swap before responding.
func (o *Operator) HandleLoadingStatus(c echo.Context) error {
	ctx := c.Request().Context()
	host := c.Request().Host

	analysisID, _, err := o.resolveSubdomain(ctx, host)
	if err != nil {
		if errors.Is(err, errAnalysisNotFound) {
			// No analysis yet — report deploying stage so callers get a
			// consistent JSON response rather than a 404.
			return c.JSON(http.StatusOK, vicepages.LoadingStatusResponse{
				Ready: false,
				Stage: vicepages.StageDeploying,
			})
		}
		log.Errorf("resolveSubdomain failed for host %q: %v", host, err)
		return echo.NewHTTPError(http.StatusInternalServerError, "Failed to look up analysis.")
	}

	opts := analysisLabelSelector(analysisID)

	// Check deployment readiness.
	deps, err := o.clientset.AppsV1().Deployments(o.namespace).List(ctx, opts)
	if err != nil {
		log.Errorf("listing deployments for analysis %s: %v", analysisID, err)
		return echo.NewHTTPError(http.StatusInternalServerError, "failed to check analysis status")
	}
	depReady := hasReadyDeployment(deps.Items)

	// Check service existence.
	svcs, err := o.clientset.CoreV1().Services(o.namespace).List(ctx, opts)
	if err != nil {
		log.Errorf("listing services for analysis %s: %v", analysisID, err)
		return echo.NewHTTPError(http.StatusInternalServerError, "failed to check analysis status")
	}
	svcExists := len(svcs.Items) > 0

	// Get pods.
	podList, err := o.clientset.CoreV1().Pods(o.namespace).List(ctx, opts)
	if err != nil {
		log.Errorf("listing pods for analysis %s: %v", analysisID, err)
		return echo.NewHTTPError(http.StatusInternalServerError, "failed to check analysis status")
	}

	stage, errMsg := computeStage(podList.Items, depReady, svcExists)
	ready := stage == vicepages.StageReady

	// Perform route swap if ready. If the swap fails, report an error to the
	// loading page so the user sees a meaningful message instead of being
	// redirected to a still-loading-page URL.
	if ready {
		if swapErr := o.SwapRoute(ctx, analysisID); swapErr != nil {
			log.Errorf("route swap failed for analysis %s: %v", analysisID, swapErr)
			stage = vicepages.StageError
			errMsg = fmt.Sprintf("route swap failed: %v", swapErr)
			ready = false
		}
	}

	return c.JSON(http.StatusOK, vicepages.LoadingStatusResponse{
		Ready: ready,
		Stage: stage,
		Error: errMsg,
		Pods:  buildLoadingPodInfo(podList.Items),
	})
}

// renderWaitingPage renders the waiting page template. Used when no analysis
// matches the requested subdomain yet.
func renderWaitingPage(c echo.Context) error {
	html, err := vicepages.WaitingPageHTML(waitingRefreshSeconds)
	if err != nil {
		log.Errorf("rendering waiting page: %v", err)
		return echo.NewHTTPError(http.StatusInternalServerError, "failed to render waiting page")
	}
	return c.HTML(http.StatusOK, html)
}

// resolveSubdomain extracts the subdomain from the Host header and looks up
// the analysis-id and app-name by listing Deployments with matching subdomain label.
// Returns analysisID, appName, error.
func (o *Operator) resolveSubdomain(ctx context.Context, host string) (string, string, error) {
	// Extract subdomain: take the first part before any dot or colon.
	subdomain := host
	if idx := strings.IndexByte(subdomain, '.'); idx != -1 {
		subdomain = subdomain[:idx]
	}
	if idx := strings.IndexByte(subdomain, ':'); idx != -1 {
		subdomain = subdomain[:idx]
	}

	if subdomain == "" {
		return "", "", fmt.Errorf("empty subdomain from host %q", host)
	}

	selector := labels.Set{constants.SubdomainLabel: subdomain}.AsSelector().String()
	deps, err := o.clientset.AppsV1().Deployments(o.namespace).List(ctx, metav1.ListOptions{
		LabelSelector: selector,
	})
	if err != nil {
		return "", "", fmt.Errorf("listing deployments for subdomain %s: %w", subdomain, err)
	}
	if len(deps.Items) == 0 {
		return "", "", fmt.Errorf("%w: no deployment for subdomain %s", errAnalysisNotFound, subdomain)
	}

	dep := deps.Items[0]
	analysisID := dep.Labels[constants.AnalysisIDLabel]
	appName := dep.Labels[constants.AppNameLabel]

	return analysisID, appName, nil
}
