package operatorclient

import (
	"context"
	"fmt"
	"net/http"
	"net/url"

	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
	"github.com/cyverse-de/app-exposer/reporting"
)

// Exit tells the operator to delete all resources for an analysis.
func (c *Client) Exit(ctx context.Context, analysisID AnalysisID) error {
	return c.analysisAction(ctx, http.MethodDelete, analysisID, "", nil)
}

// SaveAndExit tells the operator to save output files and then exit.
func (c *Client) SaveAndExit(ctx context.Context, analysisID AnalysisID) error {
	return c.analysisAction(ctx, http.MethodPost, analysisID, opapi.RouteSaveAndExit, nil)
}

// DownloadInputFiles tells the operator to trigger input file downloads.
func (c *Client) DownloadInputFiles(ctx context.Context, analysisID AnalysisID) error {
	return c.analysisAction(ctx, http.MethodPost, analysisID, opapi.RouteDownloadInputFiles, nil)
}

// SaveOutputFiles tells the operator to trigger output file uploads.
func (c *Client) SaveOutputFiles(ctx context.Context, analysisID AnalysisID) error {
	return c.analysisAction(ctx, http.MethodPost, analysisID, opapi.RouteSaveOutputFiles, nil)
}

// UpdatePermissions pushes a new allowed-users list to the operator for the
// given analysis.
func (c *Client) UpdatePermissions(ctx context.Context, analysisID AnalysisID, users []string) error {
	return c.analysisAction(ctx, http.MethodPut, analysisID, opapi.RoutePermissions, UpdatePermissionsRequest{AllowedUsers: users})
}

// LogoutUser invalidates all sessions for the given username in an analysis.
func (c *Client) LogoutUser(ctx context.Context, analysisID AnalysisID, username string) error {
	return c.analysisAction(ctx, http.MethodPost, analysisID, opapi.RouteLogoutUser, LogoutUserRequest{Username: username})
}

// analysisAction sends a request with no response body to an analysis-scoped
// endpoint, logging the outcome.
func (c *Client) analysisAction(ctx context.Context, method string, analysisID AnalysisID, subpath string, body any) error {
	u, err := c.analysisURL(ctx, analysisID, subpath)
	if err != nil {
		return err
	}
	log.Infof("operator %s: %s %s (analysis %s)", c.name, method, u, analysisID)
	if err := c.doJSON(ctx, method, u, body, nil); err != nil {
		log.Errorf("operator %s: %s %s failed for analysis %s: %v", c.name, method, u.Path, analysisID, err)
		return err
	}
	return nil
}

// getAnalysisJSON GETs an analysis-scoped endpoint and decodes it into out.
func (c *Client) getAnalysisJSON(ctx context.Context, analysisID AnalysisID, subpath string, out any) error {
	u, err := c.analysisURL(ctx, analysisID, subpath)
	if err != nil {
		return err
	}
	if err := c.doJSON(ctx, http.MethodGet, u, nil, out); err != nil {
		return fmt.Errorf("%s for analysis %s: %w", subpath, analysisID, err)
	}
	return nil
}

// ActiveSessions returns the list of currently active user sessions for an analysis.
func (c *Client) ActiveSessions(ctx context.Context, analysisID AnalysisID) (*ActiveSessionsResponse, error) {
	v1, err := c.isV1(ctx)
	if err != nil {
		return nil, err
	}
	subpath := "active-sessions"
	if v1 {
		subpath = opapi.RouteSessions
	}
	var resp ActiveSessionsResponse
	if err := c.getAnalysisJSON(ctx, analysisID, subpath, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// URLReady checks whether the analysis is ready for user access.
func (c *Client) URLReady(ctx context.Context, analysisID AnalysisID) (*URLReadyResponse, error) {
	var resp URLReadyResponse
	if err := c.getAnalysisJSON(ctx, analysisID, opapi.RouteURLReady, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// HasAnalysis checks whether this operator's cluster has the given analysis:
// GET /v1/analyses/{id} on a v1 operator, the legacy status endpoint otherwise.
func (c *Client) HasAnalysis(ctx context.Context, analysisID AnalysisID) (bool, error) {
	v1, err := c.isV1(ctx)
	if err != nil {
		return false, err
	}
	if !v1 {
		resp, err := c.Status(ctx, analysisID)
		if err != nil {
			return false, err
		}
		return len(resp.Deployments) > 0, nil
	}

	_, err = c.GetAnalysis(ctx, analysisID)
	if IsNotFound(err) {
		return false, nil
	}
	return err == nil, err
}

// Pods returns pod info for an analysis from the operator. On a v1 operator
// it is built from the analysis's instances, whose state fills Phase.
func (c *Client) Pods(ctx context.Context, analysisID AnalysisID) ([]StatusPod, error) {
	v1, err := c.isV1(ctx)
	if err != nil {
		return nil, err
	}
	if !v1 {
		var resp PodsResponse
		if err := c.getAnalysisJSON(ctx, analysisID, "pods", &resp); err != nil {
			return nil, err
		}
		return resp.Pods, nil
	}

	var list opapi.InstanceList
	if err := c.getAnalysisJSON(ctx, analysisID, opapi.RouteInstances, &list); err != nil {
		return nil, err
	}
	pods := make([]StatusPod, 0, len(list.Instances))
	for _, inst := range list.Instances {
		pods = append(pods, StatusPod{Name: inst.Name, Phase: inst.State, Ready: inst.Ready})
	}
	return pods, nil
}

// Logs returns container logs for an analysis from the operator: a single
// reporting.VICELogEntry (the first instance's logs). params use the legacy
// container names, which the client translates for v1 operators.
func (c *Client) Logs(ctx context.Context, analysisID AnalysisID, params url.Values) (*reporting.VICELogEntry, error) {
	info, err := c.Info(ctx)
	if err != nil {
		return nil, err
	}

	prefix := ""
	if info != nil {
		v1Params, ok := toV1LogParams(params)
		switch {
		case ok:
			prefix, params = opapi.PathPrefix, v1Params
		case info.OperatorKind != opapi.OperatorKindVICE:
			return nil, &HTTPStatusError{
				StatusCode: http.StatusBadRequest,
				Body:       fmt.Sprintf("container %q has no log component on operator %s", params.Get("container"), c.name),
			}
		}
		// vice-operator's unversioned logs route still serves containers that
		// have no v1 component, such as the init containers.
	}

	u := c.baseURL.JoinPath(prefix, opapi.RouteAnalyses, string(analysisID), opapi.RouteLogs)
	u.RawQuery = params.Encode()
	var entry reporting.VICELogEntry
	if err := c.doJSON(ctx, http.MethodGet, u, nil, &entry); err != nil {
		log.Errorf("operator %s: logs for analysis %s: %v", c.name, analysisID, err)
		return nil, err
	}
	return &entry, nil
}
