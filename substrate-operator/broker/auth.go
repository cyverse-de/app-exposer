package broker

import (
	"context"
	"net/http"
	"strings"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/cyverse-de/app-exposer/substrate-operator/state"
	"github.com/labstack/echo/v4"
)

// Auth verifies Substrate actor JWTs.
type Auth struct {
	verifier *oidc.IDTokenVerifier
}

// NewAuth verifies tokens from issuer, bound to audience, with the issuer's
// published keys. jwksURL overrides the key set URL its discovery document
// names; ctx carries the HTTP client for both, see oidc.ClientContext.
func NewAuth(ctx context.Context, issuer, audience, jwksURL string) (*Auth, error) {
	if jwksURL == "" {
		p, err := oidc.NewProvider(ctx, issuer)
		if err != nil {
			return nil, err
		}
		var doc struct {
			JWKSURL string `json:"jwks_uri"`
		}
		if err := p.Claims(&doc); err != nil {
			return nil, err
		}
		jwksURL = doc.JWKSURL
	}
	keys := oidc.NewRemoteKeySet(ctx, jwksURL)
	return newAuth(keys, issuer, audience), nil
}

func newAuth(keys oidc.KeySet, issuer, audience string) *Auth {
	return &Auth{verifier: oidc.NewVerifier(issuer, keys, &oidc.Config{
		ClientID:             audience,
		SupportedSigningAlgs: []string{oidc.ES256, oidc.RS256},
	})}
}

type actorClaims struct {
	Actor struct {
		Atespace string `json:"atespace"`
		Name     string `json:"actorName"`
	} `json:"actor.ate.dev"`
}

// authenticate finds the analysis whose actor sent the request. A token
// minted for a worker acting for an actor has a "worker-for-actor/" subject
// and is refused. The actor's UID isn't checked: actor names come from the
// analysis's external ID, so even a token for an earlier actor of the same
// name speaks for the same analysis.
func (b *Broker) authenticate(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		raw, ok := strings.CutPrefix(c.Request().Header.Get("Authorization"), "Bearer ")
		if !ok {
			return echo.NewHTTPError(http.StatusUnauthorized, "an actor JWT is required")
		}
		tok, err := b.auth.verifier.Verify(c.Request().Context(), raw)
		if err != nil {
			log.Warnf("data broker refused an actor JWT; the egress policy may name the wrong audience, or the key set may be unreachable: %v", err)
			return echo.NewHTTPError(http.StatusUnauthorized, "invalid actor JWT")
		}
		var claims actorClaims
		if err := tok.Claims(&claims); err != nil || !strings.HasPrefix(tok.Subject, "actor/") || claims.Actor.Name == "" {
			return echo.NewHTTPError(http.StatusForbidden, "the token doesn't speak for an actor")
		}
		e, ok := b.cache.Find(func(e state.Entry) bool {
			return e.Record.Atespace == claims.Actor.Atespace && e.Record.Actor == claims.Actor.Name
		})
		if !ok {
			return echo.NewHTTPError(http.StatusForbidden, "the actor belongs to no analysis")
		}
		c.Set(recordKey, &e.Record)
		return next(c)
	}
}
