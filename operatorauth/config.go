package operatorauth

import (
	"context"
	"fmt"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
)

// DiscoverProvider performs OIDC discovery against the configured issuer.
// Discovery has a bounded 30s timeout so a slow or down IdP can't hang startup
// forever. Returns (nil, nil) when API auth is disabled — the caller treats
// that as "unauthenticated mode" and skips both the API verifier and the
// Swagger UI login flow.
func DiscoverProvider(ctx context.Context, issuerURL string, enabled bool) (*oidc.Provider, error) {
	if !enabled {
		log.Warn("API auth disabled (--api-auth=false); all requests are unauthenticated")
		return nil, nil
	}
	discCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	provider, err := oidc.NewProvider(discCtx, issuerURL)
	if err != nil {
		return nil, fmt.Errorf("discovering OIDC provider at %q: %w", issuerURL, err)
	}
	return provider, nil
}

// BuildAPIVerifier extracts an ID-token verifier from an already-discovered
// OIDC provider. Returns nil when provider is nil (API auth disabled).
func BuildAPIVerifier(provider *oidc.Provider, issuerURL, clientID string) *oidc.IDTokenVerifier {
	if provider == nil {
		return nil
	}
	// Keycloak client-credentials tokens use azp instead of aud, so disable
	// the built-in audience check; BearerAuthMiddleware enforces azp/scope.
	log.Infof("OIDC API auth enabled (issuer=%s, expected_client_id=%s)", issuerURL, clientID)
	return provider.Verifier(&oidc.Config{SkipClientIDCheck: true})
}

// BuildSwaggerAuthConfig assembles the Swagger UI auth config. When
// swaggerClientID is empty, returns a config with no cookie secret —
// effectively disabling the Swagger login flow. When the cookie secret
// flag is unset, an ephemeral key is generated and the operator warns
// that sessions won't survive restarts.
//
// The OAuth2 Endpoint is taken from the discovered provider so the
// auth/token URLs always match the issuer's metadata.
func BuildSwaggerAuthConfig(provider *oidc.Provider, swaggerClientID, swaggerClientSecret, swaggerCookieSecret string, loginPage func(string) (string, error)) (*SwaggerAuthConfig, error) {
	cfg := &SwaggerAuthConfig{
		ClientID:     swaggerClientID,
		ClientSecret: swaggerClientSecret,
		LoginPage:    loginPage,
	}
	if swaggerClientID == "" {
		return cfg, nil
	}
	if provider == nil {
		// API auth is disabled, so OIDC discovery didn't run; the Swagger
		// login flow has no endpoints to use and will be effectively disabled.
		log.Warn("Swagger client ID is set but API auth is disabled (--api-auth=false); Swagger UI login will not be available")
		return cfg, nil
	}
	cfg.Endpoint = provider.Endpoint()
	if swaggerCookieSecret != "" {
		cfg.CookieSecret = []byte(swaggerCookieSecret)
	} else {
		generated, err := generateCookieSecret()
		if err != nil {
			return nil, fmt.Errorf("generating cookie secret: %w", err)
		}
		cfg.CookieSecret = generated
		log.Warn("no --swagger-cookie-secret provided; generated an ephemeral key (sessions will not survive restarts)")
	}
	log.Infof("Swagger UI login enabled (client_id=%s)", swaggerClientID)
	return cfg, nil
}
