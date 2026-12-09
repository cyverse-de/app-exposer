package vicepages

import (
	"html/template"
	"strings"
)

// Stage names one of the discrete phases an analysis passes through between
// submit and ready. The loading page's stage rail mirrors these values.
type Stage string

const (
	StageDeploying   Stage = "deploying"
	StageStarting    Stage = "starting"
	StageAlmostReady Stage = "almost-ready"
	StageReady       Stage = "ready"
	StageError       Stage = "error"
)

// LoadingStatusPath is where the loading page polls for LoadingStatusResponse,
// relative to the analysis's own host.
const LoadingStatusPath = "/loading/status"

// LoadingStatusResponse is the JSON the loading page polls for.
type LoadingStatusResponse struct {
	Ready bool             `json:"ready"`
	Stage Stage            `json:"stage"`
	Error string           `json:"error"`
	Pods  []LoadingPodInfo `json:"pods"`
	// Message replaces the page's generic failure text when the error is one
	// the user can act on.
	Message string `json:"message,omitempty"`
}

// LoadingPodInfo holds pod status for the loading page's details panel.
type LoadingPodInfo struct {
	Name              string                   `json:"name"`
	Phase             string                   `json:"phase"`
	Ready             bool                     `json:"ready"`
	RestartCount      int32                    `json:"restartCount"`
	ContainerStatuses []LoadingContainerStatus `json:"containerStatuses"`
}

// LoadingContainerStatus holds per-container status for the loading page.
type LoadingContainerStatus struct {
	Name         string `json:"name"`
	State        string `json:"state"`
	Reason       string `json:"reason"`
	Ready        bool   `json:"ready"`
	RestartCount int32  `json:"restartCount"`
}

// LoadingPage is the loading page's template data.
type LoadingPage struct {
	AppName    string
	AnalysisID string
	// TimeoutMs is how long the page polls before giving up; 0 polls forever.
	TimeoutMs int64
	// Resuming says the analysis is coming back from a suspend rather than
	// starting for the first time.
	Resuming bool
}

// LoadingPageHTML renders the loading page, which polls LoadingStatusPath and
// reloads once the analysis is ready.
func LoadingPageHTML(data LoadingPage) (string, error) {
	return render(loadingTemplate, data)
}

// waitingPage is the waiting page's template data.
type waitingPage struct {
	RefreshSeconds int
}

// WaitingPageHTML renders the page shown for a subdomain with no analysis
// yet; it reloads itself every refreshSeconds.
func WaitingPageHTML(refreshSeconds int) (string, error) {
	return render(waitingTemplate, waitingPage{RefreshSeconds: refreshSeconds})
}

// LandingPageHTML renders the operator's landing page.
func LandingPageHTML() (string, error) {
	return render(landingTemplate, nil)
}

// render executes t into a string, so callers can send a 500 on failure
// instead of a partial body behind a 200.
func render(t *template.Template, data any) (string, error) {
	var buf strings.Builder
	if err := t.Execute(&buf, data); err != nil {
		return "", err
	}
	return buf.String(), nil
}
