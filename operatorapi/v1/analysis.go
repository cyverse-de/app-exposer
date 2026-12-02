package v1

import "time"

// AnalysisState is an implementation-neutral lifecycle state.
type AnalysisState string

const (
	StatePending    AnalysisState = "pending"    // accepted; resources not yet scheduled
	StateStarting   AnalysisState = "starting"   // placed; containers not yet running (e.g. image pull)
	StateRunning    AnalysisState = "running"    // containers running; Ready says whether it is serving
	StateSuspending AnalysisState = "suspending" // being checkpointed
	StateSuspended  AnalysisState = "suspended"  // checkpointed; consuming no compute
	StateResuming   AnalysisState = "resuming"   // being restored from a checkpoint
	StateStopping   AnalysisState = "stopping"   // being torn down
	StateCompleted  AnalysisState = "completed"  // exited normally
	StateFailed     AnalysisState = "failed"     // exited abnormally or could not start
)

// AnalysisStates lists every valid AnalysisState, in lifecycle order.
var AnalysisStates = []AnalysisState{
	StatePending, StateStarting, StateRunning, StateSuspending, StateSuspended,
	StateResuming, StateStopping, StateCompleted, StateFailed,
}

// IsSuspendedLike reports whether the analysis is suspended or moving into or
// out of suspension. The DE reports such analyses as Running.
func (s AnalysisState) IsSuspendedLike() bool {
	return s == StateSuspending || s == StateSuspended || s == StateResuming
}

// IsTerminal reports whether the analysis has finished and will not change state.
func (s AnalysisState) IsTerminal() bool {
	return s == StateCompleted || s == StateFailed
}

// Analysis describes one analysis known to an operator.
type Analysis struct {
	AnalysisID   AnalysisID    `json:"analysisID"`
	ExternalID   ExternalID    `json:"externalID"`
	UserID       string        `json:"userID"`
	Username     string        `json:"username"`
	AppID        string        `json:"appID"`
	AppName      string        `json:"appName"`
	AnalysisName string        `json:"analysisName"`
	Subdomain    string        `json:"subdomain"`
	CreatedAt    time.Time     `json:"createdAt"`
	State        AnalysisState `json:"state"`
	StateMessage string        `json:"stateMessage,omitempty"`
	// Ready reports whether a browser request would reach the running app.
	Ready bool `json:"ready"`
	// AccessURL is the URL users open; empty until known.
	AccessURL string `json:"accessURL,omitempty"`
	// SuspendedAt is when the analysis last entered StateSuspended; nil when
	// it is not suspended.
	SuspendedAt *time.Time `json:"suspendedAt,omitempty"`
	// Resources are the limits actually granted after the operator's clamp.
	Resources GrantedResources `json:"resources"`
}

// GrantedResources are the compute limits an operator granted an analysis.
type GrantedResources struct {
	CPUMillicores int64 `json:"cpuMillicores"`
	MemoryBytes   int64 `json:"memoryBytes"`
}

// AnalysisList is the response body of GET /v1/analyses.
type AnalysisList struct {
	Analyses []Analysis `json:"analyses"`
}

// Instance is one unit of compute backing an analysis (a pod on vice-operator,
// an actor on substrate-operator).
type Instance struct {
	Name    string `json:"name"`
	State   string `json:"state"`
	Ready   bool   `json:"ready"`
	Message string `json:"message,omitempty"`
}

// InstanceList is the response body of GET /v1/analyses/{analysis-id}/instances.
type InstanceList struct {
	Instances []Instance `json:"instances"`
}

// Component names accepted by the logs route's component parameter.
const (
	ComponentApp       = "app"
	ComponentProxy     = "proxy"
	ComponentTransfers = "transfers"
)

// LogsResponse is the response body of GET /v1/analyses/{analysis-id}/logs.
type LogsResponse struct {
	SinceTime string   `json:"since_time"`
	Lines     []string `json:"lines"`
}

// URLReadyResponse indicates whether an analysis is ready for user access and
// provides its frontend URL.
type URLReadyResponse struct {
	Ready     bool   `json:"ready"`
	AccessURL string `json:"access_url,omitempty"`
}

// Permissions lists the users allowed to reach an analysis. It is both the
// response of GET and the request body of PUT .../permissions.
type Permissions struct {
	AllowedUsers []string `json:"allowedUsers"`
}

// ActiveSession describes a single active user session in an analysis.
type ActiveSession struct {
	SessionID string `json:"session_id"`
	Username  string `json:"username"`
}

// ActiveSessionsResponse is the response body of GET .../sessions.
type ActiveSessionsResponse struct {
	Sessions []ActiveSession `json:"sessions"`
}

// LogoutUserRequest is the request body of POST .../logout-user.
type LogoutUserRequest struct {
	Username string `json:"username"`
}

// LogoutUserResponse is the response body of POST .../logout-user.
type LogoutUserResponse struct {
	SessionsInvalidated int `json:"sessions_invalidated"`
}

// ErrorResponse is the body of every non-2xx response.
type ErrorResponse struct {
	Message string `json:"message"`
}
