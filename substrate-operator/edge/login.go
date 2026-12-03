package edge

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/cyverse-de/app-exposer/operatorauth"
	"github.com/cyverse-de/go-mod/viceauth"
	"github.com/labstack/echo/v4"
	"golang.org/x/oauth2"
)

const (
	sessionCookie = "vice-session"
	stateCookie   = "vice-login-state"
	// stateMaxAge bounds a login round trip through Keycloak, in seconds.
	stateMaxAge = 300
	// tokenExchangeTimeout keeps a hung Keycloak from holding the request.
	tokenExchangeTimeout = 10 * time.Second
)

// LoginConfig configures the Keycloak login that guards analyses.
type LoginConfig struct {
	// ClientID and ClientSecret are the OAuth client analyses log in with,
	// the one vice-proxy uses.
	ClientID     string
	ClientSecret string
	// CallbackURL is the redirect_uri registered in Keycloak. It must be served
	// by operatorauth.HandleViceUsersCallback with the same StateSecret.
	CallbackURL string
	// StateSecret signs the OAuth state that carries the analysis URL through
	// the callback relay.
	StateSecret []byte
	// CookieSecret signs session cookies; every replica needs the same one.
	CookieSecret []byte
	// SessionTTL is how long a login lasts.
	SessionTTL time.Duration
	// AdminEntitlements grant access to every analysis.
	AdminEntitlements []string
}

// Login runs the OAuth code flow for analysis hosts and checks the session
// cookies it issues. Each analysis host gets its own host-only cookie.
type Login struct {
	cfg      LoginConfig
	oauth    *oauth2.Config
	verifier *oidc.IDTokenVerifier
	state    *viceauth.Codec
	client   *http.Client
}

// NewLogin returns a Login against a discovered provider.
func NewLogin(provider *oidc.Provider, cfg LoginConfig) (*Login, error) {
	// Access tokens carry Keycloak's "account" audience, not the client's.
	return newLogin(provider.Endpoint(), provider.Verifier(&oidc.Config{SkipClientIDCheck: true}), cfg)
}

func newLogin(endpoint oauth2.Endpoint, verifier *oidc.IDTokenVerifier, cfg LoginConfig) (*Login, error) {
	var missing []string
	for name, empty := range map[string]bool{
		"client ID":     cfg.ClientID == "",
		"client secret": cfg.ClientSecret == "",
		"callback URL":  cfg.CallbackURL == "",
		"state secret":  len(cfg.StateSecret) == 0,
		"cookie secret": len(cfg.CookieSecret) == 0,
	} {
		if empty {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		slices.Sort(missing)
		return nil, fmt.Errorf("edge login needs: %s", strings.Join(missing, ", "))
	}
	if cfg.SessionTTL <= 0 {
		return nil, errors.New("the edge session TTL must be positive")
	}
	return &Login{
		cfg: cfg,
		oauth: &oauth2.Config{
			ClientID:     cfg.ClientID,
			ClientSecret: cfg.ClientSecret,
			Endpoint:     endpoint,
			RedirectURL:  cfg.CallbackURL,
			Scopes:       []string{oidc.ScopeOpenID},
		},
		verifier: verifier,
		state:    viceauth.NewCodec(cfg.StateSecret),
		client:   &http.Client{Timeout: tokenExchangeTimeout},
	}, nil
}

// session is what a session cookie vouches for.
type session struct {
	User    string `json:"u"`
	Admin   bool   `json:"a"`
	Expires int64  `json:"e"`
}

// session returns the request's valid session, if it has one.
func (l *Login) session(r *http.Request) (session, bool) {
	ck, err := r.Cookie(sessionCookie)
	if err != nil {
		return session{}, false
	}
	raw, err := operatorauth.VerifyCookie(ck.Value, l.cfg.CookieSecret)
	if err != nil {
		return session{}, false
	}
	var s session
	if err := json.Unmarshal([]byte(raw), &s); err != nil || s.User == "" || time.Now().Unix() >= s.Expires {
		return session{}, false
	}
	return s, true
}

// isCallback reports whether the request is the relay returning from Keycloak.
func isCallback(r *http.Request) bool {
	q := r.URL.Query()
	return q.Has("state") && (q.Has("code") || q.Has("error"))
}

// start sends the browser to Keycloak, remembering the URL it asked for. Only
// a navigation can follow the redirect, so other requests get a 401.
func (l *Login) start(c echo.Context) error {
	r := c.Request()
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return echo.NewHTTPError(http.StatusUnauthorized, "log in to the analysis first")
	}
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return fmt.Errorf("generating the login state: %w", err)
	}
	stateID := hex.EncodeToString(nonce)
	// TLS ends at the Gateway, so the browser's URL is always https.
	state, err := l.state.Encode(viceauth.StateClaims{StateID: stateID, Origin: "https://" + r.Host + r.URL.RequestURI()})
	if err != nil {
		return fmt.Errorf("encoding the login state: %w", err)
	}
	c.SetCookie(&http.Cookie{Name: stateCookie, Value: stateID, Path: "/", MaxAge: stateMaxAge, HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode})
	return c.Redirect(http.StatusFound, l.oauth.AuthCodeURL(state))
}

// finish redeems the code the relay brought back, issues a session cookie
// for this host, and sends the browser to the URL it first asked for.
func (l *Login) finish(c echo.Context) error {
	r := c.Request()
	q := r.URL.Query()
	if e := q.Get("error"); e != "" {
		log.Warnf("Keycloak refused a login for %s: %s: %s", r.Host, e, q.Get("error_description"))
		return echo.NewHTTPError(http.StatusUnauthorized, "login failed: "+e)
	}
	claims, err := l.state.Decode(q.Get("state"))
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "invalid login state")
	}
	ck, err := r.Cookie(stateCookie)
	if err != nil || ck.Value != claims.StateID {
		return echo.NewHTTPError(http.StatusBadRequest, "the login didn't start in this browser, or took too long; reload the page to try again")
	}
	c.SetCookie(&http.Cookie{Name: stateCookie, Path: "/", MaxAge: -1, HttpOnly: true, Secure: true})

	ctx := context.WithValue(r.Context(), oauth2.HTTPClient, l.client)
	tok, err := l.oauth.Exchange(ctx, q.Get("code"))
	if err != nil {
		log.Errorf("exchanging a login code for %s failed; Keycloak may be down, or the edge's client secret or callback URL doesn't match its client: %v", r.Host, err)
		return echo.NewHTTPError(http.StatusBadGateway, "login failed; see operator logs")
	}
	access, err := l.verifier.Verify(ctx, tok.AccessToken)
	if err != nil {
		log.Errorf("Keycloak issued an access token that failed verification for %s; the edge's issuer URL may not match Keycloak's: %v", r.Host, err)
		return echo.NewHTTPError(http.StatusBadGateway, "login failed; see operator logs")
	}
	var tc struct {
		Username    string   `json:"preferred_username"`
		Entitlement []string `json:"entitlement"`
	}
	if err := access.Claims(&tc); err != nil || tc.Username == "" {
		log.Errorf("an access token for %s has no usable preferred_username claim; check the client's mappers: %v", r.Host, err)
		return echo.NewHTTPError(http.StatusBadGateway, "login failed; see operator logs")
	}

	s := session{
		User:    tc.Username,
		Admin:   slices.ContainsFunc(tc.Entitlement, func(e string) bool { return slices.Contains(l.cfg.AdminEntitlements, e) }),
		Expires: time.Now().Add(l.cfg.SessionTTL).Unix(),
	}
	raw, err := json.Marshal(s)
	if err != nil {
		return err
	}
	c.SetCookie(&http.Cookie{
		Name:     sessionCookie,
		Value:    operatorauth.SignCookie(string(raw), l.cfg.CookieSecret),
		Path:     "/",
		MaxAge:   int(l.cfg.SessionTTL.Seconds()),
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteLaxMode,
	})

	back := *r.URL
	q.Del("code")
	q.Del("state")
	q.Del("session_state")
	q.Del("iss")
	back.RawQuery = q.Encode()
	return c.Redirect(http.StatusFound, back.RequestURI())
}

// allowed reports whether a session may use an analysis. Allowed-users entries
// carry the user suffix, e.g. "alice@iplantcollaborative.org", while Keycloak
// usernames don't.
func allowed(s session, allowedUsers []string) bool {
	return s.Admin || slices.ContainsFunc(allowedUsers, func(u string) bool {
		name, _, _ := strings.Cut(u, "@")
		return u == s.User || name == s.User
	})
}

// stripSessionCookie removes the edge's cookies from a request bound for the
// app, so code in the analysis never sees a visitor's session.
func stripSessionCookie(r *http.Request) {
	cookies := r.Cookies()
	r.Header.Del("Cookie")
	for _, ck := range cookies {
		if ck.Name != sessionCookie && ck.Name != stateCookie {
			r.AddCookie(ck)
		}
	}
}
