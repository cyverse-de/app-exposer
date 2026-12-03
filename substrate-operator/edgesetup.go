package main

import (
	"context"
	"flag"
	"fmt"
	"net/url"
	"os"
	"time"

	"github.com/cyverse-de/app-exposer/operatorauth"
	"github.com/cyverse-de/app-exposer/substrate-operator/broker"
	"github.com/cyverse-de/app-exposer/substrate-operator/edge"
	"github.com/cyverse-de/app-exposer/substrate-operator/state"
	"github.com/cyverse-de/app-exposer/substrate-operator/store"
	"github.com/cyverse-de/go-mod/viceauth"
	"github.com/labstack/echo/v4"
)

// edgeFlags configure the edge proxy.
type edgeFlags struct {
	port              int
	router            edge.RouterConfig
	cfg               edge.Config
	auth              bool
	issuerURL         string
	login             edge.LoginConfig
	adminEntitlements string
	clientSecret      string
	stateSecret       string
	cookieSecret      string
}

func (f *edgeFlags) register() {
	flag.IntVar(&f.port, "edge-port", 60002, "Listen port for the edge proxy, which serves every analysis subdomain; 0 disables it")
	flag.StringVar(&f.router.Address, "router-address", "atenet-router.ate-system.svc:8444", "atenet-router's CONNECT-TLS listener")
	flag.StringVar(&f.router.ServerName, "router-server-name", "atenet-router.ate-system.svc", "Name on atenet-router's serving certificate")
	flag.StringVar(&f.router.CAFile, "router-ca-file", "", "atenet-router serving CA bundle (defaults to --ate-ca-file; both come from the servicedns trust bundle)")
	flag.StringVar(&f.router.CredFile, "router-cred-file", "/run/podidentity/credential-bundle.pem", "This pod's podidentity certificate and key (projected podCertificate)")
	flag.DurationVar(&f.cfg.LoadingTimeout, "loading-timeout", 15*time.Minute, "How long the loading page waits for an analysis before reporting a failure")
	flag.BoolVar(&f.auth, "edge-auth", true, "Require a Keycloak login and an allowed user for analysis traffic")
	flag.StringVar(&f.issuerURL, "edge-issuer-url", "", "OIDC issuer URL for analysis logins (defaults to --api-auth-issuer-url)")
	flag.StringVar(&f.login.ClientID, "edge-client-id", "", "OAuth client ID for analysis logins, the one vice-proxy uses")
	flag.StringVar(&f.clientSecret, "edge-client-secret", "", "OAuth client secret for analysis logins; prefer the EDGE_CLIENT_SECRET env var")
	flag.StringVar(&f.login.CallbackURL, "edge-callback-url", "", "Redirect URI registered for the edge client, e.g. https://login.cyverse.run/auth/callback; the edge serves the callback relay there")
	flag.StringVar(&f.stateSecret, "edge-state-secret", "", "HMAC key for the OAuth state; prefer the EDGE_STATE_SECRET env var")
	flag.StringVar(&f.cookieSecret, "edge-cookie-secret", "", "HMAC key for session cookies, the same on every replica; prefer the EDGE_COOKIE_SECRET env var")
	flag.DurationVar(&f.login.SessionTTL, "edge-session-ttl", 12*time.Hour, "How long an analysis login lasts")
	flag.StringVar(&f.adminEntitlements, "edge-admin-entitlements", "", "Comma-separated entitlement values that grant access to every analysis")
}

// envOr returns the named env var, or fallback when it's unset, so secrets
// needn't appear on the command line.
func envOr(name, fallback string) string {
	if v, ok := os.LookupEnv(name); ok {
		return v
	}
	return fallback
}

// newRouter returns the atenet-router client the edge and file transfers
// reach actors through.
func (f *edgeFlags) newRouter(ateCAFile string) (*edge.Router, error) {
	if f.router.CAFile == "" {
		f.router.CAFile = ateCAFile
	}
	return edge.NewRouter(f.router)
}

// edgeDeps are what the edge shares with the rest of the operator.
type edgeDeps struct {
	dial       edge.DialFunc
	cache      *state.Cache
	activity   *state.Activity
	resume     func(*store.Record)
	baseDomain string
	apiIssuer  string
	broker     *broker.Broker
	brokerHost string
}

// newEdge builds the edge proxy's server, or returns nil if it's disabled.
func newEdge(ctx context.Context, f *edgeFlags, d edgeDeps) (*echo.Echo, error) {
	if f.port == 0 {
		log.Warn("--edge-port is 0; the edge proxy is disabled, so analyses and the data broker are unreachable")
		return nil, nil
	}
	f.cfg.BaseDomain = d.baseDomain
	deps := edge.Deps{Cache: d.cache, Activity: d.activity, Resume: d.resume, Dial: d.dial, Broker: d.broker, BrokerHost: d.brokerHost}
	if !f.auth {
		log.Warn("edge auth disabled (--edge-auth=false); anyone can reach every analysis")
		return edge.New(deps, f.cfg), nil
	}

	if f.issuerURL == "" {
		f.issuerURL = d.apiIssuer
	}
	provider, err := operatorauth.DiscoverProvider(ctx, f.issuerURL, true)
	if err != nil {
		return nil, err
	}
	f.login.ClientSecret = envOr("EDGE_CLIENT_SECRET", f.clientSecret)
	f.login.StateSecret = []byte(envOr("EDGE_STATE_SECRET", f.stateSecret))
	f.login.CookieSecret = []byte(envOr("EDGE_COOKIE_SECRET", f.cookieSecret))
	f.login.AdminEntitlements = operatorauth.ParseAdminEntitlements(f.adminEntitlements)
	if deps.Login, err = edge.NewLogin(provider, f.login); err != nil {
		return nil, err
	}
	callback, err := url.Parse(f.login.CallbackURL)
	if err != nil || callback.Host == "" || callback.Path != operatorauth.ViceUsersCallbackPath {
		return nil, fmt.Errorf("--edge-callback-url %q must be an absolute URL with path %s", f.login.CallbackURL, operatorauth.ViceUsersCallbackPath)
	}
	deps.CallbackHost = callback.Host
	deps.Relay = &operatorauth.ViceUsersAuthConfig{StateCodec: viceauth.NewCodec(f.login.StateSecret), BaseDomain: d.baseDomain}
	return edge.New(deps, f.cfg), nil
}
