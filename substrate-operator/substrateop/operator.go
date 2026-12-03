// Package substrateop implements the v1 operator API (operatorapi/v1) on Agent
// Substrate: each analysis runs as an actor built from its own template, in an
// atespace per user.
package substrateop

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/cyverse-de/app-exposer/common"
	"github.com/cyverse-de/app-exposer/filetransfer"
	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
	"github.com/cyverse-de/app-exposer/substrate-operator/cpustats"
	"github.com/cyverse-de/app-exposer/substrate-operator/edge"
	"github.com/cyverse-de/app-exposer/substrate-operator/images"
	"github.com/cyverse-de/app-exposer/substrate-operator/state"
	"github.com/cyverse-de/app-exposer/substrate-operator/store"
	"github.com/labstack/echo/v4"
	ateapi "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/client-go/kubernetes"
)

var log = common.Log

// Config is the operator's cluster-specific configuration.
type Config struct {
	ClusterName string
	// UserSuffix completes a submitter's username for the allowed-users list,
	// e.g. "@iplantcollaborative.org".
	UserSuffix string
	// FrontendBaseURL is the URL analysis subdomains hang off, e.g.
	// "https://cyverse.run"; an analysis is served at https://<subdomain>.cyverse.run.
	FrontendBaseURL string
	// WorkerSelector picks the worker pools analyses run on.
	WorkerSelector map[string]string
	// DefaultResources apply when a spec doesn't ask; MaxResources clamp what
	// it asks for, and should not exceed one worker's capacity.
	DefaultResources opapi.GrantedResources
	MaxResources     opapi.GrantedResources
	// ResumeTimeout bounds a background resume, including the first boot's
	// image pull.
	ResumeTimeout time.Duration
	// PendingResumeAfter is how long an analysis may wait for its first
	// resume before the leader starts it again.
	PendingResumeAfter time.Duration
	// DefaultIdleTimeout suspends analyses whose spec sets no idle timeout;
	// 0 leaves them running.
	DefaultIdleTimeout time.Duration
	// IdleCPUPercent also requires an idle analysis's CPU use to be at most
	// this percentage of its CPU limit before it's suspended; 0 judges by
	// traffic alone.
	IdleCPUPercent float64
	// Transfers enables file transfers; nil leaves analyses without them.
	Transfers *TransfersConfig
	// TransferTimeout bounds a transfer request, including resuming the
	// analysis for it and, for save-and-exit, deleting it afterwards.
	TransferTimeout time.Duration
}

// ImageResolver pins an image reference to a digest and reads its config;
// images.Resolve in production.
type ImageResolver func(ctx context.Context, ref string) (images.Image, error)

// Deps are the Operator's collaborators.
type Deps struct {
	ATE     ateapi.ControlClient
	Records *store.ConfigMaps
	// Kube reads worker pod logs.
	Kube    kubernetes.Interface
	Resolve ImageResolver
	// Dial reaches an actor's ports through atenet-router; required with
	// file transfers.
	Dial     edge.DialFunc
	Cache    *state.Cache
	Leader   *state.Leader
	Activity *state.Activity
	// CPU measures analyses' CPU use; needed when IdleCPUPercent is set.
	CPU cpustats.Usage
}

// Operator serves the v1 API over a Substrate control client and a record
// store.
type Operator struct {
	ate        ateapi.ControlClient
	store      *store.ConfigMaps
	kube       kubernetes.Interface
	resolve    ImageResolver
	cache      *state.Cache
	leader     *state.Leader
	activity   *state.Activity
	cpu        cpustats.Usage
	cfg        Config
	baseDomain string

	// resuming holds the analyses with a background resume in flight, so a
	// repeated request doesn't start a second one.
	resuming sync.Map
	// suspending does the same for idle suspends.
	suspending sync.Map
	// saving does the same for save-and-exit.
	saving sync.Map
	// sidecar drives analyses' transfers containers; nil without transfers.
	sidecar *filetransfer.Client
	// redrivenAt is when the leader last restarted each pending analysis.
	// Only the poller's goroutine touches it.
	redrivenAt map[opapi.AnalysisID]time.Time
}

// New returns an Operator.
func New(d Deps, cfg Config) (*Operator, error) {
	if d.ATE == nil || d.Records == nil || d.Kube == nil || d.Resolve == nil || d.Cache == nil || d.Leader == nil || d.Activity == nil {
		return nil, errors.New("every operator dependency is required")
	}
	u, err := url.Parse(cfg.FrontendBaseURL)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("frontend base URL %q must be an absolute URL", cfg.FrontendBaseURL)
	}
	if cfg.DefaultResources.CPUMillicores <= 0 || cfg.DefaultResources.MemoryBytes <= 0 {
		return nil, fmt.Errorf("default CPU and memory must be positive")
	}
	if cfg.MaxResources.CPUMillicores < cfg.DefaultResources.CPUMillicores || cfg.MaxResources.MemoryBytes < cfg.DefaultResources.MemoryBytes {
		return nil, fmt.Errorf("maximum resources must be at least the defaults")
	}
	if cfg.ResumeTimeout <= 0 || cfg.PendingResumeAfter <= 0 {
		return nil, fmt.Errorf("resume timeout and pending-resume delay must be positive")
	}
	if cfg.DefaultIdleTimeout < 0 {
		return nil, fmt.Errorf("the default idle timeout can't be negative")
	}
	if cfg.IdleCPUPercent < 0 || cfg.IdleCPUPercent > 100 {
		return nil, fmt.Errorf("the idle CPU percentage must be between 0 and 100")
	}
	if cfg.IdleCPUPercent > 0 && d.CPU == nil {
		return nil, errors.New("an idle CPU percentage needs a CPU usage source")
	}
	var sidecar *filetransfer.Client
	if cfg.Transfers != nil {
		if d.Dial == nil || cfg.TransferTimeout <= 0 {
			return nil, errors.New("file transfers need a dialer and a positive transfer timeout")
		}
		sidecar = &filetransfer.Client{
			HTTP:  &http.Client{Transport: edge.ActorTransport(d.Dial), Timeout: sidecarRequestTimeout},
			Sleep: common.SleepCtx,
		}
	}
	return &Operator{
		ate:        d.ATE,
		store:      d.Records,
		kube:       d.Kube,
		resolve:    d.Resolve,
		cache:      d.Cache,
		leader:     d.Leader,
		activity:   d.Activity,
		cpu:        d.CPU,
		sidecar:    sidecar,
		cfg:        cfg,
		baseDomain: u.Host,
		redrivenAt: map[opapi.AnalysisID]time.Time{},
	}, nil
}

// features is what /v1/info advertises and launch enforces.
func (o *Operator) features() opapi.Features {
	return opapi.Features{
		Suspend:       true,
		FileTransfers: o.cfg.Transfers != nil,
	}
}

// RegisterRoutes registers the v1 API on g, which carries the auth middleware.
func (o *Operator) RegisterRoutes(g *echo.Group) {
	g.GET(opapi.RouteInfo, o.HandleInfo)
	g.GET(opapi.RouteCapacity, o.HandleCapacity)
	g.POST(opapi.RouteAnalyses, o.HandleLaunch)
	g.GET(opapi.RouteAnalyses, o.HandleList)

	a := g.Group(opapi.RouteAnalysis)
	a.GET("", o.HandleGet)
	a.DELETE("", o.HandleDelete)
	a.POST(opapi.RouteSuspend, o.HandleSuspend)
	a.POST(opapi.RouteResume, o.HandleResume)
	a.GET(opapi.RouteURLReady, o.HandleURLReady)
	a.GET(opapi.RoutePermissions, o.HandleGetPermissions)
	a.PUT(opapi.RoutePermissions, o.HandlePutPermissions)
	a.GET(opapi.RouteInstances, o.HandleInstances)
	a.GET(opapi.RouteLogs, o.HandleLogs)

	a.POST(opapi.RouteSaveAndExit, o.HandleSaveAndExit)
	a.POST(opapi.RouteDownloadInputFiles, o.HandleDownloadInputFiles)
	a.POST(opapi.RouteSaveOutputFiles, o.HandleSaveOutputFiles)

	a.POST(opapi.RouteLogoutUser, notImplemented)
	a.GET(opapi.RouteSessions, notImplemented)
}

func notImplemented(echo.Context) error {
	return echo.NewHTTPError(http.StatusNotImplemented, "not implemented by substrate-operator yet")
}

// requireSynced fails with 503 until the first poll has filled the cache, so
// a restarted replica never answers with an empty listing.
func (o *Operator) requireSynced() error {
	if !o.cache.Synced() {
		return echo.NewHTTPError(http.StatusServiceUnavailable, "the operator is still loading analysis state; retry shortly")
	}
	return nil
}

// accessURL is where users reach the analysis with the given subdomain.
func (o *Operator) accessURL(subdomain string) string {
	return fmt.Sprintf("https://%s.%s", subdomain, o.baseDomain)
}

// ateError turns a Substrate error into an HTTP error. Codes that describe
// the caller's request pass through; everything else is logged and becomes a
// generic 500 so Substrate internals don't leak to clients.
func ateError(err error, action string) error {
	switch status.Code(err) {
	case codes.NotFound:
		return echo.NewHTTPError(http.StatusNotFound, "analysis not found")
	case codes.AlreadyExists, codes.FailedPrecondition:
		return echo.NewHTTPError(http.StatusConflict, "the analysis is not in a state that allows "+action)
	case codes.ResourceExhausted:
		return echo.NewHTTPError(http.StatusConflict, "no Substrate worker has room for the analysis")
	case codes.InvalidArgument:
		return echo.NewHTTPError(http.StatusBadRequest, status.Convert(err).Message())
	}
	log.Errorf("%s failed; Substrate returned %v, which usually means ateapi is unreachable or rejected the operator's credentials: %v",
		action, status.Code(err), err)
	return echo.NewHTTPError(http.StatusInternalServerError, action+" failed; see operator logs")
}

// background runs fn detached from the request, bounded by timeout.
func (o *Operator) background(what string, timeout time.Duration, fn func(context.Context) error) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		if err := fn(ctx); err != nil {
			log.Errorf("%s failed: %v", what, err)
		}
	}()
}
