// Command substrate-operator serves the v1 operator API for analyses that run
// as Agent Substrate actors. See plans/substrate-operator.md.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/cyverse-de/app-exposer/common"
	"github.com/cyverse-de/app-exposer/jobstatus"
	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
	"github.com/cyverse-de/app-exposer/operatorauth"
	"github.com/cyverse-de/app-exposer/substrate-operator/ate"
	"github.com/cyverse-de/app-exposer/substrate-operator/cpustats"
	"github.com/cyverse-de/app-exposer/substrate-operator/images"
	"github.com/cyverse-de/app-exposer/substrate-operator/state"
	"github.com/cyverse-de/app-exposer/substrate-operator/store"
	"github.com/cyverse-de/app-exposer/substrate-operator/substrateop"
	"github.com/labstack/echo/v4"
	"github.com/labstack/echo/v4/middleware"
	"github.com/sirupsen/logrus"
	ateapi "go.ate.dev/substrate/api/ateapi/v1"
	"golang.org/x/sync/errgroup"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

var log = common.Log

// shutdownTimeout bounds how long in-flight API requests get on shutdown.
const shutdownTimeout = 10 * time.Second

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	var (
		port             int
		logLevel         string
		kubeconfig       string
		namespace        string
		ateCfg           ate.Config
		cfg              substrateop.Config
		workerSelector   string
		apiAuth          bool
		issuerURL        string
		clientID         string
		adminRole        string
		adminEntitlement string
		pollInterval     time.Duration
		listenerURL      string
		lease            jobstatus.LeaseConfig
		flushInterval    time.Duration
		cpuCfg           cpustats.Config
		edgeFlags        edgeFlags
		transferFlags    transferFlags
	)
	flag.IntVar(&port, "port", 60001, "Listen port for the operator API")
	flag.StringVar(&logLevel, "log-level", "info", "Log level")
	flag.StringVar(&kubeconfig, "kubeconfig", "", "Path to kubeconfig (empty for in-cluster)")
	flag.StringVar(&namespace, "namespace", "substrate-operator", "Namespace for the operator's analysis records")
	flag.StringVar(&ateCfg.Address, "ate-address", "dns:///api.ate-system.svc:443", "gRPC target for ateapi")
	flag.StringVar(&ateCfg.ServerName, "ate-server-name", "api.ate-system.svc", "Name on ateapi's serving certificate; also the token audience")
	flag.StringVar(&ateCfg.CAFile, "ate-ca-file", "/run/ateapi-ca/trust-bundle.pem", "ateapi serving CA bundle (projected clusterTrustBundle)")
	flag.StringVar(&ateCfg.TokenFile, "ate-token-file", "/run/ateapi-token/token", "ServiceAccount token for ateapi (projected serviceAccountToken)")
	flag.StringVar(&cfg.ClusterName, "cluster-name", "", "Cluster name reported in /v1/info")
	flag.StringVar(&cfg.UserSuffix, "user-suffix", "@iplantcollaborative.org", "Suffix completing usernames in allowed-users lists")
	flag.StringVar(&cfg.FrontendBaseURL, "frontend-base-url", "https://cyverse.run", "Base URL analysis subdomains are served under")
	flag.StringVar(&workerSelector, "worker-selector", "workload=vice", "Comma-separated key=value labels selecting the worker pools analyses run on")
	flag.Int64Var(&cfg.DefaultResources.CPUMillicores, "default-cpu-millicores", 1000, "CPU for analyses that don't ask")
	flag.Int64Var(&cfg.DefaultResources.MemoryBytes, "default-memory-bytes", 4<<30, "Memory for analyses that don't ask")
	flag.Int64Var(&cfg.MaxResources.CPUMillicores, "max-cpu-millicores", 4000, "Largest CPU grant; at most one worker's capacity")
	flag.Int64Var(&cfg.MaxResources.MemoryBytes, "max-memory-bytes", 16<<30, "Largest memory grant; at most one worker's capacity")
	flag.DurationVar(&cfg.TransferTimeout, "transfer-timeout", 4*time.Hour, "Bound on a transfer request: resuming the analysis, moving its files and, for save-and-exit, deleting it")
	flag.DurationVar(&cfg.ResumeTimeout, "resume-timeout", 15*time.Minute, "Bound on a background resume, including a first boot's image pull")
	flag.DurationVar(&cfg.PendingResumeAfter, "pending-resume-after", 2*time.Minute, "How long an analysis may wait for its first resume before the leader starts it again")
	flag.DurationVar(&pollInterval, "poll-interval", 5*time.Second, "How often to refresh analysis state from Substrate")
	flag.DurationVar(&cfg.DefaultIdleTimeout, "default-idle-timeout", time.Minute, "Suspend analyses whose spec sets no idle timeout after this long without user traffic; 0 never does")
	flag.Float64Var(&cfg.IdleCPUPercent, "idle-cpu-percent", 5, "Suspend an analysis without traffic only if its CPU use is at most this percentage of its CPU limit; 0 judges by traffic alone")
	flag.StringVar(&cpuCfg.Namespace, "atelet-namespace", "ate-system", "Namespace of the atelet pods whose metrics give analysis CPU use")
	flag.StringVar(&cpuCfg.Selector, "atelet-selector", "app=atelet", "Label selector for the atelet pods")
	flag.IntVar(&cpuCfg.Port, "atelet-metrics-port", 9090, "atelet's Prometheus metrics port")
	flag.DurationVar(&cpuCfg.Interval, "cpu-sample-interval", 30*time.Second, "How often the leader reads analysis CPU use from the atelets")
	flag.DurationVar(&cpuCfg.Window, "cpu-window", 2*time.Minute, "Shortest span CPU use is averaged over; it must cover two of atelet's samples, which come once a minute by default")
	flag.DurationVar(&flushInterval, "activity-flush-interval", state.DefaultActivityFlushInterval, "How often each replica shares its analysis traffic with the leader through the analysis records")
	flag.StringVar(&listenerURL, "status-listener-url", "", "Base URL of job-status-listener; empty disables status publishing, leaving app-exposer's reconciler as the only status source")
	flag.StringVar(&lease.Namespace, "status-lease-namespace", "", "Namespace for the leader-election Lease (defaults to --namespace)")
	flag.StringVar(&lease.Name, "status-lease-name", "substrate-operator-leader", "Name of the Lease that elects the replica that publishes status and restarts lost resumes")
	flag.BoolVar(&apiAuth, "api-auth", true, "Require OIDC bearer tokens on the API")
	flag.StringVar(&issuerURL, "api-auth-issuer-url", "", "OIDC issuer URL for API auth")
	flag.StringVar(&clientID, "api-auth-client-id", "", "Expected client ID (azp claim) for API auth")
	flag.StringVar(&adminRole, "admin-role", "vice-operator", "Realm role that grants API access")
	flag.StringVar(&adminEntitlement, "admin-entitlements", "", "Comma-separated entitlement values that grant API access")
	edgeFlags.register()
	transferFlags.register()
	flag.Parse()

	level, err := logrus.ParseLevel(logLevel)
	if err != nil {
		return fmt.Errorf("parsing --log-level: %w", err)
	}
	logrus.SetLevel(level)
	if cfg.WorkerSelector, err = parseSelector(workerSelector); err != nil {
		return err
	}
	if cfg.DefaultIdleTimeout > 0 && cfg.DefaultIdleTimeout < 2*flushInterval {
		log.Warnf("--default-idle-timeout %s is under twice --activity-flush-interval %s, so traffic on other replicas may arrive too late to keep analyses running", cfg.DefaultIdleTimeout, flushInterval)
	}

	k8s, err := kubeClient(kubeconfig)
	if err != nil {
		return err
	}
	conn, err := ate.Dial(ateCfg)
	if err != nil {
		return err
	}
	defer common.LogClose("ateapi connection", conn)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	control := ateapi.NewControlClient(conn)
	records := store.NewConfigMaps(k8s, namespace)
	cache, leader, activity := state.NewCache(), &state.Leader{}, state.NewActivity(records, flushInterval)
	transfers, dataBroker, err := transferFlags.setup(ctx, cache, ateCfg.CAFile)
	if err != nil {
		return err
	}
	cfg.Transfers = transfers
	router, err := edgeFlags.newRouter(ateCfg.CAFile)
	if err != nil {
		return err
	}
	deps := substrateop.Deps{ATE: control, Records: records, Kube: k8s, Resolve: images.Resolve, Dial: router.Dial, Cache: cache, Leader: leader, Activity: activity}
	if cfg.IdleCPUPercent > 0 {
		sampler, err := cpustats.NewSampler(k8s, cpuCfg)
		if err != nil {
			return err
		}
		go sampler.Run(ctx, func() bool { leading, _ := leader.Leading(); return leading })
		deps.CPU = sampler
	}
	op, err := substrateop.New(deps, cfg)
	if err != nil {
		return err
	}
	frontend, err := url.Parse(cfg.FrontendBaseURL)
	if err != nil {
		return err
	}

	if lease.Identity, err = os.Hostname(); err != nil {
		return fmt.Errorf("the leader-election Lease needs the pod's hostname as its identity: %w", err)
	}
	if lease.Namespace == "" {
		lease.Namespace = namespace
	}
	lease.Clientset = k8s
	observers := []state.Observer{activity.Observe, op.SuspendIdle, op.RedrivePending}
	if listenerURL != "" {
		// The Host field tells the status pipeline which operator sent an update.
		host := cfg.ClusterName
		if host == "" {
			host = lease.Identity
		}
		pub, err := jobstatus.NewPublisher(listenerURL, host)
		if err != nil {
			return err
		}
		observers = append(observers, state.NewStatusPublisher(pub, leader).Observe)
	} else {
		log.Info("--status-listener-url is empty; status publishing is disabled")
	}
	poller := state.NewPoller(control, records, cache, pollInterval, observers...)
	if err := firstPoll(ctx, poller, pollInterval); err != nil {
		return err
	}
	go poller.Run(ctx)

	leaderDone := make(chan struct{})
	go func() {
		defer close(leaderDone)
		if err := jobstatus.RunWhileLeader(ctx, lease, leader.Lead); err != nil && !errors.Is(err, context.Canceled) {
			log.Errorf("leader election stopped; this replica will no longer publish status: %v", err)
		}
	}()
	// Waiting lets leader election release the Lease, so another replica
	// takes over at once instead of after the Lease expires.
	defer func() {
		stop()
		select {
		case <-leaderDone:
		case <-time.After(shutdownTimeout):
			log.Warn("leader election didn't stop in time; the Lease will expire on its own")
		}
	}()

	provider, err := operatorauth.DiscoverProvider(ctx, issuerURL, apiAuth)
	if err != nil {
		return err
	}
	e := echo.New()
	e.HideBanner = true
	e.Use(middleware.Logger(), middleware.Recover())
	api := e.Group(opapi.PathPrefix)
	if verifier := operatorauth.BuildAPIVerifier(provider, issuerURL, clientID); verifier != nil {
		api.Use(operatorauth.BearerAuthMiddleware(verifier, clientID, nil, adminRole, operatorauth.ParseAdminEntitlements(adminEntitlement)))
	}
	op.RegisterRoutes(api)

	edgeServer, err := newEdge(ctx, &edgeFlags, edgeDeps{
		dial: router.Dial, cache: cache, activity: activity, resume: op.ResumeInBackground,
		baseDomain: frontend.Host, apiIssuer: issuerURL,
		broker: dataBroker, brokerHost: brokerHost(transfers),
	})
	if err != nil {
		return err
	}

	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error { return serve(gctx, "API", e, port) })
	if edgeServer != nil {
		g.Go(func() error { return serve(gctx, "edge", edgeServer, edgeFlags.port) })
	}
	return g.Wait()
}

// serve runs e on port until ctx is done, then gives in-flight requests
// shutdownTimeout to finish.
func serve(ctx context.Context, name string, e *echo.Echo, port int) error {
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		if err := e.Shutdown(shutdownCtx); err != nil {
			log.Errorf("shutting down the %s listener: %v", name, err)
		}
	}()
	// Long-lived connections such as WebSockets rule out read and write
	// timeouts, but a client still has to send its headers promptly.
	e.Server.ReadHeaderTimeout = 30 * time.Second
	if err := e.Start(fmt.Sprintf(":%d", port)); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("%s listener: %w", name, err)
	}
	return nil
}

// firstPoll blocks until a poll succeeds, so the API never serves an empty
// cache and a misconfiguration shows up in the logs before traffic arrives.
func firstPoll(ctx context.Context, p *state.Poller, retryInterval time.Duration) error {
	for {
		err := p.Poll(ctx)
		if err == nil {
			return nil
		}
		log.Errorf("the first poll of analysis state failed; the API starts once one succeeds: %v", err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(retryInterval):
		}
	}
}

func kubeClient(kubeconfig string) (kubernetes.Interface, error) {
	var (
		rc  *rest.Config
		err error
	)
	if kubeconfig == "" {
		rc, err = rest.InClusterConfig()
	} else {
		rc, err = clientcmd.BuildConfigFromFlags("", kubeconfig)
	}
	if err != nil {
		return nil, fmt.Errorf("loading Kubernetes config: %w", err)
	}
	return kubernetes.NewForConfig(rc)
}

// parseSelector parses "k=v,k2=v2".
func parseSelector(s string) (map[string]string, error) {
	sel := map[string]string{}
	for pair := range strings.SplitSeq(s, ",") {
		if pair == "" {
			continue
		}
		k, v, ok := strings.Cut(pair, "=")
		if !ok || k == "" {
			return nil, fmt.Errorf("--worker-selector entry %q is not key=value", pair)
		}
		sel[k] = v
	}
	if len(sel) == 0 {
		return nil, fmt.Errorf("--worker-selector must name at least one label, or analyses could land on any pool")
	}
	return sel, nil
}
