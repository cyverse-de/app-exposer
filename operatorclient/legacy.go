package operatorclient

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"time"

	"github.com/cyverse-de/app-exposer/common"
	"github.com/cyverse-de/app-exposer/constants"
	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
	"github.com/cyverse-de/app-exposer/reporting"
)

// Launch sends a legacy AnalysisBundle to the operator's unversioned
// POST /analyses. Returns ErrCapacityExhausted on 409 Conflict.
func (c *Client) Launch(ctx context.Context, bundle *AnalysisBundle) error {
	return c.postLaunch(ctx, c.baseURL.JoinPath("analyses"), bundle, bundle.AnalysisID)
}

// Status queries the unversioned status endpoint, which only legacy operators
// and vice-operator serve; v1 callers use GetAnalysis.
func (c *Client) Status(ctx context.Context, analysisID AnalysisID) (*StatusResponse, error) {
	var resp StatusResponse
	if err := c.doJSON(ctx, http.MethodGet, c.baseURL.JoinPath("analyses", string(analysisID), "status"), nil, &resp); err != nil {
		return nil, fmt.Errorf("status for analysis %s: %w", analysisID, err)
	}
	return &resp, nil
}

// legacyListing calls the unversioned GET /analyses listing.
func (c *Client) legacyListing(ctx context.Context, params url.Values) (*reporting.ResourceInfo, error) {
	u := c.baseURL.JoinPath("analyses")
	u.RawQuery = params.Encode()
	var info reporting.ResourceInfo
	if err := c.doJSON(ctx, http.MethodGet, u, nil, &info); err != nil {
		return nil, fmt.Errorf("listing analyses on operator %s: %w", c.name, err)
	}
	return &info, nil
}

// Listing returns the deprecated k8s-shaped resource info for the operator's
// analyses. vice-operator still serves it natively; for other v1 operators it
// is synthesized from ListAnalyses, so only identity and phase are populated.
// New callers should use ListAnalyses.
func (c *Client) Listing(ctx context.Context, params url.Values) (*reporting.ResourceInfo, error) {
	info, err := c.Info(ctx)
	if err != nil {
		return nil, err
	}
	if info == nil || info.OperatorKind == opapi.OperatorKindVICE {
		return c.legacyListing(ctx, params)
	}

	filters := make(map[string]string, len(params))
	var appName string
	for k := range params {
		v := params.Get(k)
		switch {
		case slices.Contains(opapi.ListFilters, k):
			filters[k] = v
		case k == constants.AppNameLabel:
			// Not a v1 filter, but the legacy listing accepted it.
			appName = v
		default:
			// Unknown filters never match, as in opapi.Analysis.Matches.
			return reporting.NewResourceInfo(), nil
		}
	}
	analyses, err := c.ListAnalyses(ctx, filters)
	if err != nil {
		return nil, err
	}
	if appName != "" {
		analyses = slices.DeleteFunc(analyses, func(a opapi.Analysis) bool { return a.AppName != appName })
	}
	return resourceInfoFromAnalyses(analyses), nil
}

// k8sTimeLayout parses reporting.MetaInfo.CreationTimestamp, which legacy
// operators fill from metav1.Time.String.
const k8sTimeLayout = "2006-01-02 15:04:05.999999999 -0700 MST"

// analysesFromResourceInfo converts a legacy operator's k8s-shaped listing
// into v1 analyses, one per Deployment. State comes from the newest pod's
// phase; legacy listings carry no readiness, so a running pod counts as ready.
func analysesFromResourceInfo(info *reporting.ResourceInfo) []opapi.Analysis {
	newest := make(map[AnalysisID]reporting.PodInfo, len(info.Pods))
	for _, p := range info.Pods {
		if cur, ok := newest[p.AnalysisID]; !ok || parseK8sTime(p.CreationTimestamp).After(parseK8sTime(cur.CreationTimestamp)) {
			newest[p.AnalysisID] = p
		}
	}

	analyses := make([]opapi.Analysis, 0, len(info.Deployments))
	for _, d := range info.Deployments {
		a := opapi.Analysis{
			AnalysisID:   d.AnalysisID,
			ExternalID:   d.ExternalID,
			UserID:       d.UserID,
			Username:     d.Username,
			AppID:        d.AppID,
			AppName:      d.AppName,
			AnalysisName: d.AnalysisName,
			Subdomain:    common.Subdomain(d.UserID, string(d.ExternalID)),
			CreatedAt:    parseK8sTime(d.CreationTimestamp),
			State:        opapi.StatePending,
		}
		if pod, ok := newest[d.AnalysisID]; ok {
			a.State = stateFromPodPhase(pod.Phase)
			a.StateMessage = pod.Message
		}
		a.Ready = a.State == opapi.StateRunning
		analyses = append(analyses, a)
	}
	return analyses
}

func stateFromPodPhase(phase string) opapi.AnalysisState {
	switch phase {
	case "Running":
		return opapi.StateRunning
	case "Succeeded":
		return opapi.StateCompleted
	case "Failed":
		return opapi.StateFailed
	default:
		return opapi.StatePending
	}
}

// parseK8sTime returns the zero time for an unparseable timestamp, which sorts
// it as oldest.
func parseK8sTime(s string) time.Time {
	t, err := time.Parse(k8sTimeLayout, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

// resourceInfoFromAnalyses synthesizes the deprecated k8s-shaped listing for
// operators that only serve v1 analyses: one Deployment and one Pod entry per
// analysis, carrying identity and a phase derived from the analysis state.
func resourceInfoFromAnalyses(analyses []opapi.Analysis) *reporting.ResourceInfo {
	info := reporting.NewResourceInfo()
	info.Deployments = make([]reporting.DeploymentInfo, 0, len(analyses))
	info.Pods = make([]reporting.PodInfo, 0, len(analyses))
	for _, a := range analyses {
		meta := reporting.MetaInfo{
			Name:              string(a.ExternalID),
			AnalysisID:        a.AnalysisID,
			AnalysisName:      a.AnalysisName,
			AppName:           a.AppName,
			AppID:             a.AppID,
			ExternalID:        a.ExternalID,
			UserID:            a.UserID,
			Username:          a.Username,
			CreationTimestamp: a.CreatedAt.Format(k8sTimeLayout),
		}
		info.Deployments = append(info.Deployments, reporting.DeploymentInfo{
			MetaInfo:    meta,
			State:       string(a.State),
			SuspendedAt: a.SuspendedAt,
		})
		info.Pods = append(info.Pods, reporting.PodInfo{
			MetaInfo: meta,
			Phase:    podPhaseFromState(a.State),
			Message:  a.StateMessage,
		})
	}
	return info
}

// podPhaseFromState maps an analysis state onto the closest pod phase. Every
// suspended-like state reads as Running, matching the DE job status.
func podPhaseFromState(s opapi.AnalysisState) string {
	switch s {
	case opapi.StatePending, opapi.StateStarting:
		return "Pending"
	case opapi.StateCompleted:
		return "Succeeded"
	case opapi.StateFailed:
		return "Failed"
	default:
		return "Running"
	}
}
