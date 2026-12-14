package v1

import "github.com/cyverse-de/app-exposer/common"

// Route paths relative to PathPrefix, in Echo syntax. Servers register these
// and clients build URLs from them, so both sides share one spelling.
const (
	AnalysisIDParam = "analysis-id"

	RouteInfo     = "/info"
	RouteCapacity = "/capacity"
	RouteAnalyses = "/analyses"
	RouteAnalysis = "/analyses/:" + AnalysisIDParam

	// Sub-routes relative to RouteAnalysis.
	RouteSaveAndExit        = "/save-and-exit"
	RouteDownloadInputFiles = "/download-input-files"
	RouteSaveOutputFiles    = "/save-output-files"
	RouteSuspend            = "/suspend"
	RouteResume             = "/resume"
	RouteResumeHold         = "/resume-hold"
	RouteURLReady           = "/url-ready"
	RoutePermissions        = "/permissions"
	RouteSessions           = "/sessions"
	RouteLogoutUser         = "/logout-user"
	RouteLogs               = "/logs"
	RouteInstances          = "/instances"

	RouteImageCache        = "/image-cache"
	RouteImageCacheRefresh = "/image-cache/refresh"
	RouteImageCacheEntry   = "/image-cache/:id"
)

// Query parameters accepted by GET /v1/analyses. Each filters on equality; an
// analysis must match every filter supplied.
const (
	FilterAnalysisID = "analysis-id"
	FilterExternalID = "external-id"
	FilterUsername   = "username"
	FilterUserID     = "user-id"
	FilterAppID      = "app-id"
	FilterSubdomain  = "subdomain"
)

// ListFilters lists every query parameter GET /v1/analyses accepts.
var ListFilters = []string{
	FilterAnalysisID, FilterExternalID, FilterUsername, FilterUserID, FilterAppID, FilterSubdomain,
}

// Query parameters accepted by GET .../logs.
const (
	LogsComponent  = "component"
	LogsTailLines  = "tail-lines"
	LogsSince      = "since"
	LogsSinceTime  = "since-time"
	LogsPrevious   = "previous"
	LogsTimestamps = "timestamps"
)

// Matches reports whether a satisfies every filter in filters, keyed by the
// Filter* names. Unknown keys never match, so a typo cannot widen a query.
// Usernames compare in their k8s label form, the form vice-operator selects
// on, so callers can pass either the username or its label value.
func (a *Analysis) Matches(filters map[string]string) bool {
	for k, want := range filters {
		var got string
		switch k {
		case FilterAnalysisID:
			got = string(a.AnalysisID)
		case FilterExternalID:
			got = string(a.ExternalID)
		case FilterUsername:
			got, want = common.LabelValueString(a.Username), common.LabelValueString(want)
		case FilterUserID:
			got = a.UserID
		case FilterAppID:
			got = a.AppID
		case FilterSubdomain:
			got = a.Subdomain
		default:
			return false
		}
		if got != want {
			return false
		}
	}
	return true
}
