package operatorauth

import (
	"net/http"
	"slices"
	"strings"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/labstack/echo/v4"
)

// stripBearer extracts the token from an `Authorization: Bearer <token>`
// header value. RFC 7235 specifies that auth schemes are case-insensitive,
// so "Bearer", "bearer", "BEARER" all match. Returns ("", false) when the
// header is empty or doesn't start with the Bearer scheme.
func stripBearer(auth string) (string, bool) {
	const prefix = "Bearer "
	if len(auth) < len(prefix) {
		return "", false
	}
	if !strings.EqualFold(auth[:len(prefix)], prefix) {
		return "", false
	}
	return auth[len(prefix):], true
}

// BearerAuthMiddleware returns Echo middleware that validates JWT Bearer tokens
// from Keycloak. It accepts tokens from two sources:
//  1. Authorization: Bearer <token> header (machine-to-machine).
//  2. Session cookie set by the Swagger UI login flow.
//
// Keycloak client credentials tokens use the "azp" (authorized party) claim for
// the client ID rather than "aud", so the standard audience check is skipped and
// azp is verified manually against the expected API client ID and (optionally)
// the Swagger UI client ID.
//
// After azp validation, the token must additionally carry adminRole in
// realm_access.roles[] or at least one value in adminEntitlements in its
// entitlement claim. This restricts the API to service accounts that hold the
// role and to admin users whose group memberships surface as entitlements.
func BearerAuthMiddleware(verifier *oidc.IDTokenVerifier, expectedClientID string, swaggerCfg *SwaggerAuthConfig, adminRole string, adminEntitlements []string) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			var rawToken string

			// Prefer the Authorization header; fall back to the session cookie.
			if token, ok := stripBearer(c.Request().Header.Get("Authorization")); ok {
				rawToken = token
			} else if swaggerCfg.Enabled() {
				extracted, err := extractTokenFromCookie(c, swaggerCfg.CookieSecret)
				if err != nil {
					return echo.NewHTTPError(http.StatusUnauthorized, "missing or malformed Authorization header")
				}
				rawToken = extracted
			} else {
				return echo.NewHTTPError(http.StatusUnauthorized, "missing or malformed Authorization header")
			}

			token, err := verifier.Verify(c.Request().Context(), rawToken)
			if err != nil {
				return echo.NewHTTPError(http.StatusUnauthorized, "invalid token: "+err.Error())
			}

			// Pull every claim we need in a single Claims() call. Re-parsing
			// the token a second time for the role/entitlement check would
			// double the JSON-decode cost on every request.
			var claims struct {
				AZP         string `json:"azp"`
				RealmAccess struct {
					Roles []string `json:"roles"`
				} `json:"realm_access"`
				Entitlement []string `json:"entitlement"`
			}
			if err := token.Claims(&claims); err != nil {
				return echo.NewHTTPError(http.StatusUnauthorized, "failed to parse token claims: "+err.Error())
			}

			// Accept the API client ID or the Swagger UI client ID.
			if claims.AZP != expectedClientID && (!swaggerCfg.Enabled() || claims.AZP != swaggerCfg.ClientID) {
				return echo.NewHTTPError(http.StatusForbidden, "unauthorized client")
			}

			// Admin gate: realm role OR entitlement intersection. The role
			// path is how service accounts get in; the entitlement path is
			// how human admins get in via group membership.
			if !allowedByAdminGate(claims.RealmAccess.Roles, claims.Entitlement, adminRole, adminEntitlements) {
				return echo.NewHTTPError(http.StatusForbidden, "insufficient privileges")
			}

			return next(c)
		}
	}
}

// allowedByAdminGate reports whether a token with the given realm roles and
// entitlement values should be admitted by the API's admin gate. A token
// passes if it carries adminRole in roles, or if any of its entitlements
// appears in adminEntitlements.
func allowedByAdminGate(roles, entitlements []string, adminRole string, adminEntitlements []string) bool {
	return slices.Contains(roles, adminRole) || anyMatch(entitlements, adminEntitlements)
}

// anyMatch reports whether any element of a is also present in b. Used for
// the entitlement-intersection check; both inputs are typically very small
// (≤10 entries) so a nested loop beats building a set.
func anyMatch(a, b []string) bool {
	for _, v := range a {
		if slices.Contains(b, v) {
			return true
		}
	}
	return false
}

// ParseAdminEntitlements splits a comma-separated entitlement list, trims
// whitespace, and drops empty entries. An empty input yields an empty slice
// (which means "no entitlement-claim values are accepted as admin").
func ParseAdminEntitlements(raw string) []string {
	var out []string
	for part := range strings.SplitSeq(raw, ",") {
		part = strings.TrimSpace(part)
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}
