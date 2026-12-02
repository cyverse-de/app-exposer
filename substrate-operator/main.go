// Command substrate-operator serves the v1 operator API for analyses that run
// as Agent Substrate actors. See plans/substrate-operator.md.
package main

import (
	"context"
	"flag"
	"fmt"
	"strings"
	"time"

	"github.com/cyverse-de/app-exposer/common"
	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
	"github.com/cyverse-de/app-exposer/operatorauth"
	"github.com/cyverse-de/app-exposer/substrate-operator/ate"
	"github.com/cyverse-de/app-exposer/substrate-operator/images"
	"github.com/cyverse-de/app-exposer/substrate-operator/store"
	"github.com/cyverse-de/app-exposer/substrate-operator/substrateop"
	"github.com/labstack/echo/v4"
	"github.com/labstack/echo/v4/middleware"
	"github.com/sirupsen/logrus"
	ateapi "go.ate.dev/substrate/api/ateapi/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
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
	flag.BoolVar(&apiAuth, "api-auth", true, "Require OIDC bearer tokens on the API")
	flag.StringVar(&issuerURL, "api-auth-issuer-url", "", "OIDC issuer URL for API auth")
	flag.StringVar(&clientID, "api-auth-client-id", "", "Expected client ID (azp claim) for API auth")
	flag.StringVar(&adminRole, "admin-role", "vice-operator", "Realm role that grants API access")
	flag.StringVar(&adminEntitlement, "admin-entitlements", "", "Comma-separated entitlement values that grant API access")
	flag.Parse()

	level, err := logrus.ParseLevel(logLevel)
	if err != nil {
		return fmt.Errorf("parsing --log-level: %w", err)
	}
	logrus.SetLevel(level)
	if cfg.WorkerSelector, err = parseSelector(workerSelector); err != nil {
		return err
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

	op, err := substrateop.New(ateapi.NewControlClient(conn), store.NewConfigMaps(k8s, namespace), images.Pin, cfg)
	if err != nil {
		return err
	}

	provider, err := operatorauth.DiscoverProvider(context.Background(), issuerURL, apiAuth)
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
	return e.Start(fmt.Sprintf(":%d", port))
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
