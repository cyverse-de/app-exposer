package broker

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
	"github.com/cyverse-de/app-exposer/substrate-operator/brokerapi"
	"github.com/cyverse-de/app-exposer/substrate-operator/datastore"
	"github.com/cyverse-de/app-exposer/substrate-operator/state"
	"github.com/cyverse-de/app-exposer/substrate-operator/store"
	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/labstack/echo/v4"
)

const (
	issuer   = "https://idp.ate-system.svc"
	audience = "https://vice-data.cyverse.run"
	home     = "/iplant/home/ipcdev"
)

// memStore is an in-memory datastore.Store holding one user's files.
type memStore struct {
	mu    sync.Mutex
	files map[string]string
	avus  map[string][]opapi.MetadataAVU
}

func (m *memStore) List(_ context.Context, _ string, dir string) ([]datastore.Entry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	seen := map[datastore.Entry]bool{}
	for p := range m.files {
		rest, ok := strings.CutPrefix(p, dir+"/")
		if !ok {
			continue
		}
		first, _, nested := strings.Cut(rest, "/")
		seen[datastore.Entry{Path: dir + "/" + first, Dir: nested}] = true
	}
	var out []datastore.Entry
	for e := range seen {
		out = append(out, e)
	}
	return out, nil
}

func (m *memStore) Download(_ context.Context, _ string, p string) (io.ReadCloser, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.files[p]
	if !ok {
		return nil, &datastore.NotFoundError{Path: p}
	}
	return io.NopCloser(strings.NewReader(c)), nil
}

func (m *memStore) Upload(_ context.Context, _ string, p string, body io.Reader, avus []opapi.MetadataAVU) error {
	c, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.files[p], m.avus[p] = string(c), avus
	return nil
}

type fixture struct {
	srv   *httptest.Server
	key   *ecdsa.PrivateKey
	store *memStore
}

func newFixture(t *testing.T) *fixture {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s := &memStore{files: map[string]string{
		home + "/in.txt":           "input",
		home + "/data/a.csv":       "a",
		home + "/data/deep/b.csv":  "b",
		home + "/secret.txt":       "not an input",
		home + "/datasecret/c.txt": "not under the input folder",
	}, avus: map[string][]opapi.MetadataAVU{}}
	cache := state.NewCache()
	cache.Put(state.Entry{Record: store.Record{
		AnalysisID: "an-1", Username: "ipcdev", Atespace: "u-1", Actor: "a-ext1",
		Data: store.Data{
			Inputs:       []string{home + "/in.txt", home + "/data/"},
			OutputDir:    home + "/analyses/out",
			Excludes:     []string{"in.txt", "data"},
			FileMetadata: []opapi.MetadataAVU{{Attribute: "ipc-analysis-id", Value: "an-1"}},
		},
	}})
	keys := &oidc.StaticKeySet{PublicKeys: []crypto.PublicKey{&key.PublicKey}}
	e := echo.New()
	New(newAuth(keys, issuer, audience), cache, s).Register(e.Group(""))
	srv := httptest.NewServer(e)
	t.Cleanup(srv.Close)
	return &fixture{srv: srv, key: key, store: s}
}

func (f *fixture) token(t *testing.T, aud, sub, atespace, actor string) string {
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: f.key}, nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	tok, err := jwt.Signed(signer).Claims(jwt.Claims{
		Issuer: issuer, Subject: sub, Audience: jwt.Audience{aud},
		IssuedAt: jwt.NewNumericDate(now), Expiry: jwt.NewNumericDate(now.Add(time.Hour)),
	}).Claims(map[string]any{"actor.ate.dev": map[string]string{"atespace": atespace, "actorName": actor, "actorUID": "uid-1"}}).Serialize()
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func (f *fixture) do(t *testing.T, method, route string, q url.Values, token, body string) (int, string) {
	req, err := http.NewRequestWithContext(t.Context(), method, f.srv.URL+route+"?"+q.Encode(), strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestAuthentication(t *testing.T) {
	f := newFixture(t)
	tests := []struct {
		name  string
		token string
		want  int
	}{
		{"the analysis's actor", f.token(t, audience, "actor/u-1/a-ext1", "u-1", "a-ext1"), http.StatusOK},
		{"no token", "", http.StatusUnauthorized},
		{"another audience", f.token(t, "https://elsewhere", "actor/u-1/a-ext1", "u-1", "a-ext1"), http.StatusUnauthorized},
		{"a worker acting for the actor", f.token(t, audience, "worker-for-actor/u-1/a-ext1", "u-1", "a-ext1"), http.StatusForbidden},
		{"an actor with no analysis", f.token(t, audience, "actor/u-2/a-other", "u-2", "a-other"), http.StatusForbidden},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got, body := f.do(t, http.MethodGet, brokerapi.RouteManifest, nil, tt.token, ""); got != tt.want {
				t.Errorf("status = %d, want %d: %s", got, tt.want, body)
			}
		})
	}
}

func TestManifest(t *testing.T) {
	f := newFixture(t)
	status, body := f.do(t, http.MethodGet, brokerapi.RouteManifest, nil, f.token(t, audience, "actor/u-1/a-ext1", "u-1", "a-ext1"), "")
	if status != http.StatusOK {
		t.Fatalf("status = %d: %s", status, body)
	}
	var m brokerapi.Manifest
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, in := range m.Inputs {
		got[in.Dest] = in.Path
	}
	want := map[string]string{"in.txt": home + "/in.txt", "data/a.csv": home + "/data/a.csv", "data/deep/b.csv": home + "/data/deep/b.csv"}
	if len(got) != len(want) {
		t.Errorf("inputs = %v, want %v", got, want)
	}
	for dest, p := range want {
		if got[dest] != p {
			t.Errorf("input %s = %q, want %q", dest, got[dest], p)
		}
	}
	if len(m.Excludes) != 2 {
		t.Errorf("excludes = %v", m.Excludes)
	}
}

func TestInputsAndOutputs(t *testing.T) {
	f := newFixture(t)
	tok := f.token(t, audience, "actor/u-1/a-ext1", "u-1", "a-ext1")
	tests := []struct {
		name     string
		method   string
		route    string
		path     string
		want     int
		wantBody string
	}{
		{"an input file", http.MethodGet, brokerapi.RouteInputs, home + "/in.txt", http.StatusOK, "input"},
		{"a file under an input folder", http.MethodGet, brokerapi.RouteInputs, home + "/data/deep/b.csv", http.StatusOK, "b"},
		{"a file that isn't an input", http.MethodGet, brokerapi.RouteInputs, home + "/secret.txt", http.StatusForbidden, ""},
		{"a sibling sharing the folder's prefix", http.MethodGet, brokerapi.RouteInputs, home + "/datasecret/c.txt", http.StatusForbidden, ""},
		{"escaping an input folder", http.MethodGet, brokerapi.RouteInputs, home + "/data/../secret.txt", http.StatusForbidden, ""},
		{"a missing file under an input folder", http.MethodGet, brokerapi.RouteInputs, home + "/data/gone.csv", http.StatusNotFound, ""},
		{"an output", http.MethodPut, brokerapi.RouteOutputs, "results/plot.png", http.StatusNoContent, ""},
		{"an absolute output path", http.MethodPut, brokerapi.RouteOutputs, "/etc/passwd", http.StatusBadRequest, ""},
		{"an output escaping the folder", http.MethodPut, brokerapi.RouteOutputs, "results/../../x", http.StatusBadRequest, ""},
		{"no output path", http.MethodPut, brokerapi.RouteOutputs, "", http.StatusBadRequest, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, body := f.do(t, tt.method, tt.route, url.Values{brokerapi.PathParam: {tt.path}}, tok, "out")
			if got != tt.want || (tt.wantBody != "" && body != tt.wantBody) {
				t.Errorf("got %d %q, want %d %q", got, body, tt.want, tt.wantBody)
			}
		})
	}
	dest := path.Join(home, "analyses/out/results/plot.png")
	if f.store.files[dest] != "out" || len(f.store.avus[dest]) != 1 {
		t.Errorf("the output wasn't stored at %s with its metadata", dest)
	}
}
