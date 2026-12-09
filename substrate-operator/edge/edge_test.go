package edge

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
	"github.com/cyverse-de/app-exposer/substrate-operator/state"
	"github.com/cyverse-de/app-exposer/substrate-operator/store"
	"github.com/cyverse-de/app-exposer/vicepages"
	ateapi "go.ate.dev/substrate/api/ateapi/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// testEdge is an edge proxy over a cache of analyses whose actors all dial
// one backend.
type testEdge struct {
	server   http.Handler
	cache    *state.Cache
	records  *store.ConfigMaps
	activity *state.Activity
	backend  *httptest.Server

	mu       sync.Mutex
	resumed  []string
	upstream []*http.Request
}

func newTestEdge(t *testing.T, login *Login) *testEdge {
	t.Helper()
	te := &testEdge{cache: state.NewCache(), records: store.NewConfigMaps(fake.NewClientset(), "substrate")}
	te.activity = state.NewActivity(te.records, time.Hour)
	te.backend = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		te.mu.Lock()
		te.upstream = append(te.upstream, r)
		te.mu.Unlock()
		_, _ = io.WriteString(w, "from the app")
	}))
	t.Cleanup(te.backend.Close)
	dial := func(ctx context.Context, atespace, actor string, port int) (net.Conn, error) {
		if atespace != "space" || !strings.HasPrefix(actor, "actor-") || port != 8888 {
			t.Errorf("dialed %s/%s port %d", atespace, actor, port)
		}
		var d net.Dialer
		return d.DialContext(ctx, "tcp", te.backend.Listener.Addr().String())
	}
	resume := func(r *store.Record) {
		te.mu.Lock()
		defer te.mu.Unlock()
		te.resumed = append(te.resumed, string(r.AnalysisID))
	}
	te.server = New(Deps{Cache: te.cache, Activity: te.activity, Records: te.records, Resume: resume, Dial: dial, Login: login}, Config{BaseDomain: "cyverse.run"})
	return te
}

// add caches an analysis served at <id>.cyverse.run; a zero state means no actor.
func (te *testEdge) add(id string, s ateapi.ActorState, snapshots int) {
	e := state.Entry{Record: store.Record{
		AnalysisID: opapi.AnalysisID("id-" + id), Subdomain: id, Atespace: "space", Actor: "actor-" + id,
		AppPort: 8888, AppName: "JupyterLab", AllowedUsers: []string{"alice@iplantcollaborative.org"},
	}}
	if s != ateapi.ActorState_ACTOR_STATE_UNSPECIFIED {
		e.Actor = &ateapi.Actor{Status: &ateapi.ActorStatus{State: s, Snapshots: make([]*ateapi.Snapshot, snapshots)}}
	}
	te.cache.Put(e)
}

func navigate(host, path string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "http://"+host+path, nil)
	r.Header.Set("Sec-Fetch-Mode", "navigate")
	r.Header.Set("Accept", "text/html")
	return r
}

func fetch(host, path string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "http://"+host+path, nil)
	r.Header.Set("Sec-Fetch-Mode", "cors")
	return r
}

func TestEdge(t *testing.T) {
	const (
		running   = ateapi.ActorState_ACTOR_STATE_RUNNING
		suspended = ateapi.ActorState_ACTOR_STATE_SUSPENDED
		crashed   = ateapi.ActorState_ACTOR_STATE_CRASHED
		noActor   = ateapi.ActorState_ACTOR_STATE_UNSPECIFIED
	)
	tests := []struct {
		name        string
		state       ateapi.ActorState
		snapshots   int
		req         *http.Request
		wantCode    int
		wantBody    string
		wantStage   vicepages.Stage
		wantResumed bool
		wantProxied bool
	}{
		{"running analysis is proxied", running, 0, fetch("a.cyverse.run", "/api/kernels"), http.StatusOK, "from the app", "", false, true},
		{"host outside the base domain", running, 0, navigate("a.example.org", "/"), http.StatusNotFound, "", "", false, false},
		{"nested subdomain", running, 0, navigate("x.a.cyverse.run", "/"), http.StatusNotFound, "", "", false, false},
		{"unknown subdomain waits", running, 0, navigate("other.cyverse.run", "/"), http.StatusOK, "refresh", "", false, false},
		{"suspended analysis resumes on navigation", suspended, 1, navigate("a.cyverse.run", "/lab"), http.StatusOK, "Resuming <span", "", true, false},
		{"first boot shows the launch page", suspended, 0, navigate("a.cyverse.run", "/lab"), http.StatusOK, "Launching <span", "", false, false},
		{"suspended analysis ignores a script's fetch", suspended, 1, fetch("a.cyverse.run", "/api/kernels"), http.StatusServiceUnavailable, "", "", false, false},
		{"loading page poll resumes a suspended analysis", suspended, 1, fetch("a.cyverse.run", vicepages.LoadingStatusPath), http.StatusOK, "", vicepages.StageStarting, true, false},
		{"loading page poll during a first boot", suspended, 0, fetch("a.cyverse.run", vicepages.LoadingStatusPath), http.StatusOK, "", vicepages.StageDeploying, false, false},
		{"crashed analysis", crashed, 1, navigate("a.cyverse.run", "/"), http.StatusServiceUnavailable, "stopped", "", false, false},
		{"analysis being deleted", noActor, 0, navigate("a.cyverse.run", "/"), http.StatusNotFound, "deleted", "", false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			te := newTestEdge(t, nil)
			te.add("a", tt.state, tt.snapshots)
			rec := httptest.NewRecorder()
			te.server.ServeHTTP(rec, tt.req)

			if rec.Code != tt.wantCode {
				t.Fatalf("code = %d, want %d; body %q", rec.Code, tt.wantCode, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), tt.wantBody) {
				t.Errorf("body doesn't contain %q: %q", tt.wantBody, rec.Body.String())
			}
			if tt.wantStage != "" {
				var status vicepages.LoadingStatusResponse
				if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil || status.Stage != tt.wantStage {
					t.Errorf("status = %+v, %v; want stage %s", status, err, tt.wantStage)
				}
			}
			if resumed := len(te.resumed) > 0; resumed != tt.wantResumed {
				t.Errorf("resumed = %v, want %v", resumed, tt.wantResumed)
			}
			if proxied := len(te.upstream) > 0; proxied != tt.wantProxied {
				t.Errorf("proxied = %v, want %v", proxied, tt.wantProxied)
			}
			e, _ := te.cache.Get("id-a")
			if active := !te.activity.Last(e).IsZero(); active != tt.wantProxied {
				t.Errorf("activity recorded = %v, want %v", active, tt.wantProxied)
			}
		})
	}
}

func TestEdgeResumeHold(t *testing.T) {
	const hold = store.ResumeHoldTimeLimit
	tests := []struct {
		name        string
		cachedHold  string
		storedHold  string
		stored      bool
		req         *http.Request
		wantCode    int
		wantBody    string
		wantResumed bool
	}{
		{"held analysis isn't resumed by navigation", hold, hold, true, navigate("a.cyverse.run", "/lab"), http.StatusConflict, "Time limit reached", false},
		{"held analysis isn't resumed by the loading page's poll", hold, hold, true, fetch("a.cyverse.run", vicepages.LoadingStatusPath), http.StatusOK, "has reached its time limit", false},
		// Another replica placed the hold after this one's last poll.
		{"a hold the cache hasn't seen yet applies", "", hold, true, navigate("a.cyverse.run", "/lab"), http.StatusConflict, "Time limit reached", false},
		// The DE resumed the analysis through another replica, clearing the hold.
		{"a cleared hold the cache still has doesn't apply", hold, "", true, navigate("a.cyverse.run", "/lab"), http.StatusOK, "Resuming <span", true},
		{"the cached hold applies when the record can't be found", hold, "", false, navigate("a.cyverse.run", "/lab"), http.StatusConflict, "Time limit reached", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			te := newTestEdge(t, nil)
			te.add("a", ateapi.ActorState_ACTOR_STATE_SUSPENDED, 1)
			e, _ := te.cache.Get("id-a")
			e.Record.ResumeHold = tt.cachedHold
			te.cache.Put(e)
			if tt.stored {
				rec := e.Record
				rec.ResumeHold = tt.storedHold
				if err := te.records.Put(t.Context(), &rec); err != nil {
					t.Fatal(err)
				}
			}

			rec := httptest.NewRecorder()
			te.server.ServeHTTP(rec, tt.req)

			if rec.Code != tt.wantCode {
				t.Fatalf("code = %d, want %d; body %q", rec.Code, tt.wantCode, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), tt.wantBody) {
				t.Errorf("body doesn't contain %q: %q", tt.wantBody, rec.Body.String())
			}
			if resumed := len(te.resumed) > 0; resumed != tt.wantResumed {
				t.Errorf("resumed = %v, want %v", resumed, tt.wantResumed)
			}
		})
	}
}

func TestEdgeProxiedRequest(t *testing.T) {
	login := testLogin(t, "https://login.cyverse.run/auth/callback")
	te := newTestEdge(t, login)
	te.add("a", ateapi.ActorState_ACTOR_STATE_RUNNING, 0)

	r := fetch("a.cyverse.run", "/api/kernels?x=1")
	// Values Go's cookie parser would drop or quote must reach the app as sent.
	appCookies := `_xsrf=app-cookie; prefs={"theme":"dark"}; sp=a b`
	r.Header.Set("Cookie", sessionFor(t, login, "alice", false).String()+"; "+appCookies+"; "+stateCookie+"=s1")
	rec := httptest.NewRecorder()
	te.server.ServeHTTP(rec, r)
	if rec.Code != http.StatusOK || len(te.upstream) != 1 {
		t.Fatalf("code = %d, upstream requests = %d", rec.Code, len(te.upstream))
	}
	up := te.upstream[0]
	if up.Host != "a.cyverse.run" || up.URL.RequestURI() != "/api/kernels?x=1" {
		t.Errorf("upstream got Host %q, URI %q", up.Host, up.URL.RequestURI())
	}
	if up.Header.Get("X-Forwarded-Proto") != "https" {
		t.Errorf("X-Forwarded-Proto = %q", up.Header.Get("X-Forwarded-Proto"))
	}
	if _, err := up.Cookie(sessionCookie); err == nil {
		t.Error("the session cookie reached the app")
	}
	if got := up.Header.Get("Cookie"); got != appCookies {
		t.Errorf("the app got cookies %q, want %q", got, appCookies)
	}
}

func TestEdgeAccess(t *testing.T) {
	login := testLogin(t, "https://login.cyverse.run/auth/callback")
	const page = "/lab?reset"
	// An app finishing its own OAuth flow on its analysis host.
	const appCallback = "/oauth/callback?code=gh-code&state=gh-state"
	tests := []struct {
		name     string
		cookie   *http.Cookie
		method   string
		path     string
		navigate bool
		wantCode int
	}{
		{"no session redirects to Keycloak", nil, http.MethodGet, page, true, http.StatusFound},
		{"no session on a background request", nil, http.MethodGet, page, false, http.StatusUnauthorized},
		{"no session on a POST", nil, http.MethodPost, page, false, http.StatusUnauthorized},
		{"allowed user", sessionFor(t, login, "alice", false), http.MethodGet, page, true, http.StatusOK},
		{"other user", sessionFor(t, login, "mallory", false), http.MethodGet, page, true, http.StatusForbidden},
		{"admin", sessionFor(t, login, "root", true), http.MethodGet, page, true, http.StatusOK},
		{"forged session", &http.Cookie{Name: sessionCookie, Value: "eyJ1IjoiYWxpY2UifQ.forged"}, http.MethodGet, page, true, http.StatusFound},
		{"the app's own OAuth callback reaches it", sessionFor(t, login, "alice", false), http.MethodGet, appCallback, true, http.StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			te := newTestEdge(t, login)
			te.add("a", ateapi.ActorState_ACTOR_STATE_RUNNING, 0)
			r := httptest.NewRequest(tt.method, "http://a.cyverse.run"+tt.path, nil)
			if tt.navigate {
				r.Header.Set("Sec-Fetch-Mode", "navigate")
			}
			if tt.cookie != nil {
				r.AddCookie(tt.cookie)
			}
			rec := httptest.NewRecorder()
			te.server.ServeHTTP(rec, r)
			if rec.Code != tt.wantCode {
				t.Fatalf("code = %d, want %d", rec.Code, tt.wantCode)
			}
			if rec.Code != http.StatusFound {
				return
			}
			loc, err := url.Parse(rec.Header().Get("Location"))
			if err != nil || loc.Query().Get("redirect_uri") != "https://login.cyverse.run/auth/callback" {
				t.Fatalf("redirect to %v, want Keycloak with the edge callback", loc)
			}
			claims, err := login.state.Decode(loc.Query().Get("state"))
			if err != nil || claims.Origin != "https://a.cyverse.run/lab?reset" {
				t.Errorf("state = %+v, %v; want the requested URL as origin", claims, err)
			}
		})
	}
}

func TestIsNavigation(t *testing.T) {
	tests := []struct {
		name   string
		method string
		header map[string]string
		want   bool
	}{
		{"fetch metadata navigation", http.MethodGet, map[string]string{"Sec-Fetch-Mode": "navigate"}, true},
		{"fetch metadata script", http.MethodGet, map[string]string{"Sec-Fetch-Mode": "cors", "Accept": "text/html"}, false},
		{"old browser page load", http.MethodGet, map[string]string{"Accept": "text/html,application/xhtml+xml"}, true},
		{"API client", http.MethodGet, map[string]string{"Accept": "application/json"}, false},
		{"form post", http.MethodPost, map[string]string{"Sec-Fetch-Mode": "navigate"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest(tt.method, "http://a.cyverse.run/", nil)
			for k, v := range tt.header {
				r.Header.Set(k, v)
			}
			if got := isNavigation(r); got != tt.want {
				t.Errorf("isNavigation = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestEdgeWebSocketActivity(t *testing.T) {
	te := newTestEdge(t, nil)
	te.add("a", ateapi.ActorState_ACTOR_STATE_RUNNING, 0)
	// The backend upgrades, then echoes.
	te.backend.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, buf, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = buf.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
		_ = buf.Flush()
		_, _ = io.Copy(conn, buf)
	})
	edge := httptest.NewServer(te.server)
	defer edge.Close()

	conn, err := net.Dial("tcp", edge.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := io.WriteString(conn, "GET /api/kernels/1/channels HTTP/1.1\r\nHost: a.cyverse.run\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade response %v, %v", resp, err)
	}

	e, _ := te.cache.Get("id-a")
	upgraded := te.activity.Last(e)
	time.Sleep(10 * time.Millisecond)
	if _, err := io.WriteString(conn, "frame\n"); err != nil {
		t.Fatal(err)
	}
	if line, err := br.ReadString('\n'); err != nil || line != "frame\n" {
		t.Fatalf("echo = %q, %v", line, err)
	}
	if last := te.activity.Last(e); !last.After(upgraded) {
		t.Errorf("WebSocket traffic didn't count as activity: last %v, upgrade %v", last, upgraded)
	}
}
