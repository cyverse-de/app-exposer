// Package operatorauth holds the API authentication shared by the operators:
// Keycloak bearer-token checks with an admin gate, and the session-cookie login
// flow that protects the Swagger UI.
package operatorauth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/cyverse-de/app-exposer/common"
	"github.com/labstack/echo/v4"
	"golang.org/x/oauth2"
)

const (
	sessionCookieName    = "vice-operator-session"
	stateCookieName      = "vice-operator-oauth-state"
	stateMaxAge          = 300              // 5 minutes for the CSRF state cookie.
	tokenExchangeTimeout = 10 * time.Second // Prevents a hung IdP from stalling the callback handler.
)

var log = common.Log

// tokenExchangeHTTPClient is used for OAuth token-endpoint calls. The default
// http.Client has no timeout, which allows an unresponsive identity provider
// to hang the callback goroutine indefinitely.
var tokenExchangeHTTPClient = &http.Client{Timeout: tokenExchangeTimeout}

// SwaggerAuthConfig holds the OAuth2/OIDC settings for the Swagger UI login flow.
// Endpoint is populated from OIDC discovery at startup so the auth/token URLs
// stay in sync with the issuer's metadata.
type SwaggerAuthConfig struct {
	Endpoint     oauth2.Endpoint // Auth + token URLs from OIDC discovery.
	ClientID     string          // OAuth2 client ID (authorization code flow).
	ClientSecret string          // OAuth2 client secret.
	CookieSecret []byte          // HMAC key for signing session cookies.
	// LoginPage renders the login page around the authorization URL.
	LoginPage func(authLink string) (string, error)
}

// Enabled returns true when enough configuration is present for the login
// flow. A nil config is disabled.
func (c *SwaggerAuthConfig) Enabled() bool {
	return c != nil && c.ClientID != "" && c.Endpoint.AuthURL != ""
}

// oauth2Config returns a fresh OAuth2 config bound to the given redirect URI.
// The redirect is computed per request because the operator may be reached
// over different host/scheme combinations, so it can't be baked in once.
func (c *SwaggerAuthConfig) oauth2Config(redirectURI string) *oauth2.Config {
	return &oauth2.Config{
		ClientID:     c.ClientID,
		ClientSecret: c.ClientSecret,
		Endpoint:     c.Endpoint,
		RedirectURL:  redirectURI,
		Scopes:       []string{oidc.ScopeOpenID},
	}
}

// generateCookieSecret creates a random 32-byte key for HMAC signing.
func generateCookieSecret() ([]byte, error) {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, fmt.Errorf("generating cookie secret: %w", err)
	}
	return key, nil
}

// signToken produces a signed cookie value: base64url(token).base64url(hmac).
func signToken(token string, key []byte) string {
	payload := base64.RawURLEncoding.EncodeToString([]byte(token))
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(payload))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return payload + "." + sig
}

// verifyAndExtractToken validates the HMAC signature and returns the raw token.
func verifyAndExtractToken(cookie string, key []byte) (string, error) {
	parts := strings.SplitN(cookie, ".", 2)
	if len(parts) != 2 {
		return "", errors.New("malformed session cookie")
	}
	payload, sig := parts[0], parts[1]

	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(payload))
	expected := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	if !hmac.Equal([]byte(sig), []byte(expected)) {
		return "", errors.New("invalid session cookie signature")
	}

	token, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return "", fmt.Errorf("decoding session cookie payload: %w", err)
	}
	return string(token), nil
}

// SessionMiddleware redirects unauthenticated users to the login page.
// Requests to /docs/login, /docs/callback, and /docs/logout bypass this check.
func SessionMiddleware(verifier *oidc.IDTokenVerifier, cfg *SwaggerAuthConfig) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			path := c.Request().URL.Path
			if path == "/docs/login" || path == "/docs/callback" || path == "/docs/logout" {
				return next(c)
			}

			cookie, err := c.Cookie(sessionCookieName)
			if err != nil || cookie.Value == "" {
				return c.Redirect(http.StatusFound, "/docs/login")
			}

			rawToken, err := verifyAndExtractToken(cookie.Value, cfg.CookieSecret)
			if err != nil {
				log.Debugf("invalid session cookie: %v", err)
				return c.Redirect(http.StatusFound, "/docs/login")
			}

			// Verify the token is still valid (signature + expiry).
			if _, err := verifier.Verify(c.Request().Context(), rawToken); err != nil {
				log.Debugf("session token verification failed: %v", err)
				clearSessionCookie(c)
				return c.Redirect(http.StatusFound, "/docs/login")
			}

			return next(c)
		}
	}
}

// HandleLogin serves the login page with a "Login with Keycloak" button.
func HandleLogin(cfg *SwaggerAuthConfig) echo.HandlerFunc {
	return func(c echo.Context) error {
		// Generate a random state parameter for CSRF protection.
		stateBytes := make([]byte, 16)
		if _, err := rand.Read(stateBytes); err != nil {
			return echo.NewHTTPError(http.StatusInternalServerError, "failed to generate state")
		}
		state := base64.RawURLEncoding.EncodeToString(stateBytes)

		// Store state in a short-lived cookie.
		c.SetCookie(&http.Cookie{
			Name:     stateCookieName,
			Value:    state,
			Path:     "/docs",
			MaxAge:   stateMaxAge,
			HttpOnly: true,
			Secure:   c.Scheme() == "https",
			SameSite: http.SameSiteLaxMode,
		})

		// Build the Keycloak authorization URL via the OAuth2 library so the
		// scope/state/redirect parameters and any future PKCE additions stay
		// in one place.
		authLink := cfg.oauth2Config(buildRedirectURI(c)).AuthCodeURL(state)

		if cfg.LoginPage == nil {
			log.Error("Swagger login enabled without a login page renderer; this is a startup wiring bug")
			return echo.NewHTTPError(http.StatusInternalServerError, "login page unavailable")
		}
		html, err := cfg.LoginPage(authLink)
		if err != nil {
			log.Errorf("rendering login page: %v", err)
			return echo.NewHTTPError(http.StatusInternalServerError, "failed to render login page")
		}
		return c.HTML(http.StatusOK, html)
	}
}

// HandleCallback exchanges the authorization code for tokens and sets a session cookie.
func HandleCallback(cfg *SwaggerAuthConfig, verifier *oidc.IDTokenVerifier) echo.HandlerFunc {
	return func(c echo.Context) error {
		// Validate CSRF state.
		stateCookie, err := c.Cookie(stateCookieName)
		if err != nil || stateCookie.Value == "" {
			return echo.NewHTTPError(http.StatusBadRequest, "missing OAuth state cookie")
		}
		if c.QueryParam("state") != stateCookie.Value {
			return echo.NewHTTPError(http.StatusBadRequest, "OAuth state mismatch")
		}
		// Clear the state cookie.
		c.SetCookie(&http.Cookie{
			Name:     stateCookieName,
			Value:    "",
			Path:     "/docs",
			MaxAge:   -1,
			HttpOnly: true,
		})

		// Check for OAuth error response.
		if errParam := c.QueryParam("error"); errParam != "" {
			desc := c.QueryParam("error_description")
			return echo.NewHTTPError(http.StatusUnauthorized, fmt.Sprintf("OAuth error: %s — %s", errParam, desc))
		}

		code := c.QueryParam("code")
		if code == "" {
			return echo.NewHTTPError(http.StatusBadRequest, "missing authorization code")
		}

		// Exchange the code for tokens. The oauth2 library handles the POST
		// to the token endpoint, JSON parsing, and per-request cancellation.
		// Inject a timeout-bounded HTTP client so a slow IdP can't stall the
		// callback handler indefinitely.
		ctx := context.WithValue(c.Request().Context(), oauth2.HTTPClient, tokenExchangeHTTPClient)
		tok, err := cfg.oauth2Config(buildRedirectURI(c)).Exchange(ctx, code)
		if err != nil {
			log.Errorf("token exchange failed: %v", err)
			return echo.NewHTTPError(http.StatusInternalServerError, "token exchange failed")
		}

		// Verify the access token's signature/expiry before storing it. The
		// token endpoint just returns whatever the IdP says; we trust it only
		// after go-oidc validates the JWT against the discovered JWKS.
		idToken, err := verifier.Verify(ctx, tok.AccessToken)
		if err != nil {
			log.Errorf("token verification failed after exchange: %v", err)
			return echo.NewHTTPError(http.StatusInternalServerError, "received invalid token from identity provider")
		}

		// Tie the cookie's lifetime to the verified JWT exp claim. Using
		// idToken.Expiry rather than tok.Expiry guards against IdPs that
		// omit expires_in from the token response — that would leave
		// tok.Expiry as the time.Time zero value and produce a no-Max-Age
		// session cookie that outlives the underlying token.
		maxAge := max(int(time.Until(idToken.Expiry).Seconds()), 0)

		// Set the signed session cookie.
		signed := signToken(tok.AccessToken, cfg.CookieSecret)
		c.SetCookie(&http.Cookie{
			Name:     sessionCookieName,
			Value:    signed,
			Path:     "/",
			MaxAge:   maxAge,
			HttpOnly: true,
			Secure:   c.Scheme() == "https",
			SameSite: http.SameSiteLaxMode,
		})

		return c.Redirect(http.StatusFound, "/docs/index.html")
	}
}

// HandleLogout clears the session cookie and redirects to the login page.
func HandleLogout() echo.HandlerFunc {
	return func(c echo.Context) error {
		clearSessionCookie(c)
		return c.Redirect(http.StatusFound, "/docs/login")
	}
}

// clearSessionCookie removes the session cookie.
func clearSessionCookie(c echo.Context) {
	c.SetCookie(&http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
	})
}

// buildRedirectURI constructs the OAuth callback URL from the current request.
func buildRedirectURI(c echo.Context) string {
	scheme := c.Scheme()
	return fmt.Sprintf("%s://%s/docs/callback", scheme, c.Request().Host)
}

// extractTokenFromCookie reads and verifies the session cookie, returning the
// raw access token. Used by the bearer auth middleware to accept cookie-based auth.
func extractTokenFromCookie(c echo.Context, key []byte) (string, error) {
	cookie, err := c.Cookie(sessionCookieName)
	if err != nil {
		return "", fmt.Errorf("no session cookie: %w", err)
	}
	return verifyAndExtractToken(cookie.Value, key)
}
