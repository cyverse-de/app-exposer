package edge

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/cyverse-de/app-exposer/operatorauth"
	"github.com/cyverse-de/go-mod/viceauth"
	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/labstack/echo/v4"
	ateapi "go.ate.dev/substrate/api/ateapi/v1"
	"golang.org/x/oauth2"
)

const testIssuer = "https://keycloak.example.org/realms/CyVerse"

// fakeKeycloak issues signed access tokens from a token endpoint.
type fakeKeycloak struct {
	key      *ecdsa.PrivateKey
	server   *httptest.Server
	username string
	ents     []string
	gotForm  url.Values
}

func newFakeKeycloak(t *testing.T) *fakeKeycloak {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	k := &fakeKeycloak{key: key, username: "alice"}
	k.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}
		k.gotForm = r.PostForm
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": k.token(t), "token_type": "Bearer", "expires_in": 300})
	}))
	t.Cleanup(k.server.Close)
	return k
}

func (k *fakeKeycloak) token(t *testing.T) string {
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: k.key}, nil)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := jwt.Signed(signer).Claims(jwt.Claims{
		Issuer:   testIssuer,
		Audience: jwt.Audience{"account"},
		Expiry:   jwt.NewNumericDate(time.Now().Add(5 * time.Minute)),
	}).Claims(map[string]any{"preferred_username": k.username, "entitlement": k.ents}).Serialize()
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func (k *fakeKeycloak) login(t *testing.T, callbackURL string) *Login {
	t.Helper()
	verifier := oidc.NewVerifier(testIssuer, &oidc.StaticKeySet{PublicKeys: []crypto.PublicKey{&k.key.PublicKey}}, &oidc.Config{SkipClientIDCheck: true, SupportedSigningAlgs: []string{oidc.ES256}})
	l, err := newLogin(oauth2.Endpoint{AuthURL: testIssuer + "/auth", TokenURL: k.server.URL}, verifier, LoginConfig{
		ClientID: "vice", ClientSecret: "secret", CallbackURL: callbackURL,
		StateSecret: []byte("state-key"), CookieSecret: testCookieSecret,
		SessionTTL: time.Hour, AdminEntitlements: []string{"de-admins"}, UserSuffix: "@iplantcollaborative.org",
	})
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// testCookieSecret is exactly as long as the edge requires.
var testCookieSecret = []byte(strings.Repeat("k", MinCookieSecretBytes))

func TestNewLoginChecksConfig(t *testing.T) {
	valid := func() LoginConfig {
		return LoginConfig{
			ClientID: "vice", ClientSecret: "secret", CallbackURL: "https://cb.example.org/auth/callback",
			StateSecret: []byte("state-key"), CookieSecret: testCookieSecret,
			SessionTTL: time.Hour, UserSuffix: "@iplantcollaborative.org",
		}
	}
	tests := []struct {
		name    string
		mutate  func(*LoginConfig)
		wantErr string
	}{
		{"valid", func(*LoginConfig) {}, ""},
		{"no cookie secret", func(c *LoginConfig) { c.CookieSecret = nil }, "edge login needs: cookie secret"},
		{"short cookie secret", func(c *LoginConfig) { c.CookieSecret = testCookieSecret[1:] },
			"the edge cookie secret is 31 bytes but must be at least 32; generate one with `openssl rand -base64 32`"},
		{"no session TTL", func(c *LoginConfig) { c.SessionTTL = 0 }, "the edge session TTL must be positive"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := valid()
			tt.mutate(&cfg)
			_, err := newLogin(oauth2.Endpoint{}, nil, cfg)
			switch {
			case tt.wantErr == "" && err != nil:
				t.Errorf("newLogin: %v", err)
			case tt.wantErr != "" && (err == nil || err.Error() != tt.wantErr):
				t.Errorf("newLogin error = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

// testLogin is a Login whose token endpoint is never reached.
func testLogin(t *testing.T, callbackURL string) *Login {
	return newFakeKeycloak(t).login(t, callbackURL)
}

// sessionFor is a valid session cookie for user.
func sessionFor(t *testing.T, l *Login, user string, admin bool) *http.Cookie {
	t.Helper()
	raw, err := json.Marshal(session{User: user, Admin: admin, Expires: time.Now().Add(time.Hour).Unix()})
	if err != nil {
		t.Fatal(err)
	}
	return &http.Cookie{Name: sessionCookie, Value: operatorauth.SignCookie(string(raw), l.cfg.CookieSecret)}
}

func TestLoginRoundTrip(t *testing.T) {
	const callback = "https://login.cyverse.run/auth/callback"
	tests := []struct {
		name        string
		username    string
		ents        []string
		stateCookie bool
		wantCode    int
		wantAccess  int
	}{
		{"allowed user", "alice", nil, true, http.StatusFound, http.StatusOK},
		{"admin by entitlement", "root", []string{"other", "de-admins"}, true, http.StatusFound, http.StatusOK},
		{"user not on the list", "mallory", nil, true, http.StatusFound, http.StatusForbidden},
		{"callback in a browser that didn't start the login", "alice", nil, false, http.StatusBadRequest, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kc := newFakeKeycloak(t)
			kc.username, kc.ents = tt.username, tt.ents
			login := kc.login(t, callback)
			te := newTestEdge(t, login)
			te.add("a", ateapi.ActorState_ACTOR_STATE_RUNNING, 0)

			// The browser asks for a page and is sent to Keycloak.
			rec := httptest.NewRecorder()
			te.server.ServeHTTP(rec, navigate("a.cyverse.run", "/lab?x=1"))
			loc, _ := url.Parse(rec.Header().Get("Location"))
			state := loc.Query().Get("state")

			// Keycloak sends it to the relay, which sends it back to the analysis.
			relay := echo.New()
			rr := httptest.NewRecorder()
			rc := relay.NewContext(httptest.NewRequest(http.MethodGet, callback+"?code=abc&state="+url.QueryEscape(state), nil), rr)
			if err := operatorauth.HandleViceUsersCallback(&operatorauth.ViceUsersAuthConfig{StateCodec: viceauth.NewCodec([]byte("state-key")), BaseDomain: "cyverse.run"})(rc); err != nil {
				t.Fatalf("relay: %v", err)
			}
			back := httptest.NewRequest(http.MethodGet, rr.Header().Get("Location"), nil)
			if tt.stateCookie {
				for _, c := range rec.Result().Cookies() {
					back.AddCookie(c)
				}
			}
			rec = httptest.NewRecorder()
			te.server.ServeHTTP(rec, back)
			if rec.Code != tt.wantCode {
				t.Fatalf("callback code = %d, want %d: %s", rec.Code, tt.wantCode, rec.Body.String())
			}
			if tt.wantCode != http.StatusFound {
				return
			}
			if got := rec.Header().Get("Location"); got != "/lab?x=1" {
				t.Errorf("after login, redirected to %q, want the original page", got)
			}
			if kc.gotForm.Get("redirect_uri") != callback || kc.gotForm.Get("code") != "abc" {
				t.Errorf("token request form = %v", kc.gotForm)
			}

			// With the session cookie, the page itself.
			page := fetch("a.cyverse.run", "/lab?x=1")
			for _, c := range rec.Result().Cookies() {
				if c.Name == sessionCookie {
					page.AddCookie(c)
				}
			}
			rec = httptest.NewRecorder()
			te.server.ServeHTTP(rec, page)
			if rec.Code != tt.wantAccess {
				t.Errorf("page code = %d, want %d", rec.Code, tt.wantAccess)
			}
		})
	}
}

func TestSession(t *testing.T) {
	l := testLogin(t, "https://login.cyverse.run/auth/callback")
	expired, _ := json.Marshal(session{User: "alice", Expires: time.Now().Add(-time.Second).Unix()})
	tests := []struct {
		name   string
		cookie *http.Cookie
		want   bool
	}{
		{"valid", sessionFor(t, l, "alice", false), true},
		{"expired", &http.Cookie{Name: sessionCookie, Value: operatorauth.SignCookie(string(expired), l.cfg.CookieSecret)}, false},
		{"signed with another key", &http.Cookie{Name: sessionCookie, Value: operatorauth.SignCookie(`{"u":"alice","e":9999999999}`, []byte("other"))}, false},
		{"missing", nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "http://a.cyverse.run/", nil)
			if tt.cookie != nil {
				r.AddCookie(tt.cookie)
			}
			if _, ok := l.session(r); ok != tt.want {
				t.Errorf("session ok = %v, want %v", ok, tt.want)
			}
		})
	}
}

func TestAllowed(t *testing.T) {
	l := testLogin(t, "https://login.cyverse.run/auth/callback")
	list := []string{"alice@iplantcollaborative.org", "bob", "dave@other.org"}
	tests := []struct {
		name string
		s    session
		want bool
	}{
		{"bare username matches a suffixed entry", session{User: "alice"}, true},
		{"bare entry", session{User: "bob"}, true},
		{"full username", session{User: "alice@iplantcollaborative.org"}, true},
		{"entry from another domain", session{User: "dave"}, false},
		{"not listed", session{User: "carol"}, false},
		{"admin", session{User: "carol", Admin: true}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := l.allowed(tt.s, list); got != tt.want {
				t.Errorf("allowed = %v, want %v", got, tt.want)
			}
		})
	}
}
