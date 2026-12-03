// Command substrate-operator serves the v1 operator API for analyses that run
// as Agent Substrate actors. See plans/substrate-operator.md.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/url"
	"os"
	"os/signal"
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
)

var log = common.Log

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
		edgeCfg          edgeFlags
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
	edgeCfg.register()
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
	deps := substrateop.Deps{ATE: control, Records: records, Kube: k8s, Resolve: images.Resolve, Cache: cache, Leader: leader, Activity: activity}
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

	edgeServer, err := newEdge(ctx, &edgeCfg, edgeDeps{
		cache: cache, activity: activity, resume: op.ResumeInBackground,
		baseDomain: frontend.Host, userSuffix: cfg.UserSuffix, ateCAFile: ateCfg.CAFile, apiIssuer: issuerURL,
	})
	if err != nil {
		return err
	}

	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error { return serve(gctx, "API", e, port) })
	if edgeServer != nil {
		g.Go(func() error { return serve(gctx, "edge", edgeServer, edgeCfg.port) })
	}
	return g.Wait()
}
