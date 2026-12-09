// Package edge is substrate-operator's edge proxy. It serves every analysis
// subdomain: Keycloak login and the allowed-users check, the loading page
// while an analysis starts or resumes, resuming a suspended analysis when its
// user comes back, and proxying to the actor through atenet-router while
// recording the traffic that idle suspend judges by.
package edge

import (
	"context"
	"errors"
	"html"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/cyverse-de/app-exposer/common"
	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
	"github.com/cyverse-de/app-exposer/operatorauth"
	"github.com/cyverse-de/app-exposer/substrate-operator/state"
	"github.com/cyverse-de/app-exposer/substrate-operator/store"
	"github.com/cyverse-de/app-exposer/vicepages"
	"github.com/labstack/echo/v4"
	"github.com/labstack/echo/v4/middleware"
)

var log = common.Log

const (
	// waitingRefreshSeconds paces the waiting page's reloads.
	waitingRefreshSeconds = 5
	// retryAfterSeconds is what non-browser requests are told while an
	// analysis isn't running.
	retryAfterSeconds = "5"
)

// DialFunc opens a connection to port on an actor; Router.Dial in production.
type DialFunc func(ctx context.Context, atespace, actor string, port int) (net.Conn, error)

// Config is the edge proxy's configuration.
type Config struct {
	// BaseDomain is the domain analysis subdomains hang off, e.g. "cyverse.run".
	BaseDomain string
	// LoadingTimeout is how long the loading page waits before reporting a
	// failure; 0 waits forever.
	LoadingTimeout time.Duration
}

// Deps are the edge proxy's collaborators.
type Deps struct {
	Cache    *state.Cache
	Activity *state.Activity
	// Records is read before resuming an analysis, so a resume hold placed on
	// another replica is seen before this replica's cache catches up.
	Records *store.ConfigMaps
	// Resume starts a background resume of a suspended analysis.
	Resume func(*store.Record)
	Dial   DialFunc
	// Login is nil when analyses are served without authentication.
	Login *Login
	// Relay serves the OAuth callback relay; nil when Login is nil.
	Relay *operatorauth.ViceUsersAuthConfig
	// CallbackHost is the host the relay is served on.
	CallbackHost string
}

// New returns the edge proxy's server.
func New(d Deps, cfg Config) *echo.Echo {
	h := &handler{deps: d, cfg: cfg, proxy: newProxy(d.Dial, d.Activity)}
	e := echo.New()
	e.HideBanner, e.HidePort = true, true
	e.HTTPErrorHandler = errorPage
	e.Use(middleware.Recover())
	if d.Relay != nil {
		e.Host(d.CallbackHost).GET(operatorauth.ViceUsersCallbackPath, operatorauth.HandleViceUsersCallback(d.Relay))
	}
	e.Any("/*", h.serve)
	return e
}

type handler struct {
	deps  Deps
	cfg   Config
	proxy http.Handler
}

func (h *handler) serve(c echo.Context) error {
	r := c.Request()
	host, _, err := net.SplitHostPort(r.Host)
	if err != nil {
		host = r.Host
	}
	subdomain, ok := strings.CutSuffix(host, "."+h.cfg.BaseDomain)
	if !ok || subdomain == "" || strings.Contains(subdomain, ".") {
		return echo.NewHTTPError(http.StatusNotFound, "no analysis is served at "+host)
	}
	e, ok := h.deps.Cache.Find(func(e state.Entry) bool { return e.Record.Subdomain == subdomain })
	if !ok {
		// A launch reaches every replica's cache within a poll, and its URL
		// can be opened before then; the waiting page reloads until it does.
		return waitingPage(c)
	}

	if l := h.deps.Login; l != nil {
		if l.isCallback(r) {
			return l.finish(c)
		}
		s, ok := l.session(r)
		if !ok {
			return l.start(c)
		}
		if !l.allowed(s, e.Record.AllowedUsers) {
			log.Infof("user %s was refused analysis %s, as they aren't in its allowed users", s.User, e.Record.AnalysisID)
			return echo.NewHTTPError(http.StatusForbidden, "you don't have access to this analysis")
		}
	}

	if e.Actor == nil {
		return h.notRunning(c, e)
	}
	if s, _ := state.AnalysisState(e.Actor); s != opapi.StateRunning {
		return h.notRunning(c, e)
	}
	h.deps.Activity.Touch(e.Record.AnalysisID)
	stripSessionCookie(r)
	h.proxy.ServeHTTP(c.Response(), withTarget(r, &e.Record))
	return nil
}

// notRunning answers for an analysis that can't take traffic yet. A browser
// navigating to it, or the loading page polling for it, resumes it if it's
// suspended; anything else gets a 503, so a forgotten tab's background
// requests can't undo an idle suspend.
func (h *handler) notRunning(c echo.Context, e state.Entry) error {
	r := c.Request()
	polling := r.URL.Path == vicepages.LoadingStatusPath
	analysisState, message := opapi.StateStopping, "the analysis is being deleted"
	if e.Actor != nil {
		analysisState, message = state.AnalysisState(e.Actor)
	}
	if analysisState == opapi.StateSuspended && (polling || isNavigation(r)) {
		if hold := h.resumeHold(r.Context(), &e.Record); hold != "" {
			return held(c, &e.Record, hold, polling)
		}
		log.Infof("resuming analysis %s for a request from its user", e.Record.AnalysisID)
		h.deps.Resume(&e.Record)
		analysisState = opapi.StateResuming
	}

	switch {
	case polling:
		return c.JSON(http.StatusOK, loadingStatus(analysisState, message))
	case analysisState == opapi.StateFailed:
		return echo.NewHTTPError(http.StatusServiceUnavailable, "the analysis stopped: "+message)
	case analysisState == opapi.StateStopping:
		return echo.NewHTTPError(http.StatusNotFound, message)
	case !isNavigation(r):
		c.Response().Header().Set("Retry-After", retryAfterSeconds)
		return echo.NewHTTPError(http.StatusServiceUnavailable, "the analysis is "+string(analysisState))
	}
	page, err := vicepages.LoadingPageHTML(vicepages.LoadingPage{
		AppName:    e.Record.AppName,
		AnalysisID: string(e.Record.AnalysisID),
		TimeoutMs:  h.cfg.LoadingTimeout.Milliseconds(),
		Resuming:   analysisState.IsSuspendedLike(),
	})
	if err != nil {
		log.Errorf("rendering the loading page for analysis %s: %v", e.Record.AnalysisID, err)
		return echo.NewHTTPError(http.StatusInternalServerError, "rendering the loading page failed")
	}
	c.Response().Header().Set("Cache-Control", "no-store")
	return c.HTML(http.StatusOK, page)
}

// resumeHold returns the analysis's current resume hold. It reads the record
// rather than trusting the cache, which can lag a hold placed on another
// replica by a poll. If the read fails it falls back to the cache, since the
// DE suspends a held analysis again if it's resumed.
func (h *handler) resumeHold(ctx context.Context, cached *store.Record) string {
	rec, err := h.deps.Records.Get(ctx, cached.AnalysisID)
	if err != nil {
		var nf *store.NotFoundError
		if !errors.As(err, &nf) {
			log.Warnf("reading the record for analysis %s before resuming it failed, so its cached resume hold %q applies; this usually means the k8s API is unavailable: %v",
				cached.AnalysisID, cached.ResumeHold, err)
		}
		return cached.ResumeHold
	}
	return rec.ResumeHold
}

// held answers for a suspended analysis that user traffic mustn't resume.
func held(c echo.Context, rec *store.Record, hold string, polling bool) error {
	message := rec.AppName + " is suspended and can't be resumed from here."
	title := "Analysis suspended"
	if hold == store.ResumeHoldTimeLimit {
		message = rec.AppName + " has reached its time limit. Extend its time limit in the Discovery Environment to resume it."
		title = "Time limit reached"
	}
	if polling {
		return c.JSON(http.StatusOK, vicepages.LoadingStatusResponse{Stage: vicepages.StageError, Error: "resume hold: " + hold, Message: message})
	}
	page, err := vicepages.TitledErrorPageHTML(http.StatusConflict, title, message)
	if err != nil {
		log.Errorf("rendering the held page for analysis %s: %v", rec.AnalysisID, err)
		return echo.NewHTTPError(http.StatusConflict, message)
	}
	c.Response().Header().Set("Cache-Control", "no-store")
	return c.HTML(http.StatusConflict, page)
}

// loadingStatus maps an analysis state onto the loading page's stages.
func loadingStatus(s opapi.AnalysisState, message string) vicepages.LoadingStatusResponse {
	resp := vicepages.LoadingStatusResponse{Stage: vicepages.StageDeploying}
	switch s {
	case opapi.StateStarting, opapi.StateResuming:
		resp.Stage = vicepages.StageStarting
	case opapi.StateRunning:
		resp.Stage, resp.Ready = vicepages.StageReady, true
	case opapi.StateFailed, opapi.StateStopping, opapi.StateCompleted:
		resp.Stage, resp.Error = vicepages.StageError, message
	}
	return resp
}

// isNavigation reports whether a browser is loading the request as a page,
// as opposed to a script on an already open page fetching it.
func isNavigation(r *http.Request) bool {
	if r.Method != http.MethodGet {
		return false
	}
	if mode := r.Header.Get("Sec-Fetch-Mode"); mode != "" {
		return mode == "navigate"
	}
	return strings.Contains(r.Header.Get("Accept"), "text/html")
}

func waitingPage(c echo.Context) error {
	page, err := vicepages.WaitingPageHTML(waitingRefreshSeconds)
	if err != nil {
		log.Errorf("rendering the waiting page: %v", err)
		return echo.NewHTTPError(http.StatusInternalServerError, "rendering the waiting page failed")
	}
	c.Response().Header().Set("Cache-Control", "no-store")
	return c.HTML(http.StatusOK, page)
}

// errorPage renders errors as the branded error page.
func errorPage(err error, c echo.Context) {
	if c.Response().Committed {
		return
	}
	code, message := vicepages.ErrorCodeMessage(err)
	var he *echo.HTTPError
	if !errors.As(err, &he) {
		log.Errorf("edge request for %s%s failed: %v", c.Request().Host, c.Request().URL.Path, err)
		message = "something went wrong; see operator logs"
	}
	page, rerr := vicepages.ErrorPageHTML(code, message)
	if rerr != nil {
		log.Errorf("rendering the error page: %v", rerr)
		page = html.EscapeString(message)
	}
	if werr := c.HTML(code, page); werr != nil {
		log.Debugf("writing an error page to %s: %v", c.Request().RemoteAddr, werr)
	}
}
