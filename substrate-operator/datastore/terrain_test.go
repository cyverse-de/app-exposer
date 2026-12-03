package datastore

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

// fakeTerrain models the secured routes the Store uses over an in-memory
// tree, accepting only DE JWTs from key for user "ipcdev".
type fakeTerrain struct {
	t   *testing.T
	key *rsa.PublicKey

	mu    sync.Mutex
	dirs  map[string]bool
	files map[string]string
	avus  map[string][]map[string]string
}

func (f *fakeTerrain) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	tok, err := jwt.ParseSigned(r.Header.Get(deJWTHeader), []jose.SignatureAlgorithm{jose.RS256})
	var claims jwt.Claims
	if err == nil {
		err = tok.Claims(f.key, &claims)
	}
	if err == nil {
		err = claims.Validate(jwt.Expected{Subject: "ipcdev", Time: time.Now()})
	}
	if err != nil {
		http.Error(w, "bad DE JWT: "+err.Error(), http.StatusUnauthorized)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	q := r.URL.Query()
	switch route := strings.TrimPrefix(r.URL.Path, "/terrain/secured/"); {
	case route == "filesystem/paged-directory":
		f.list(w, q)
	case route == "fileio/download":
		if c, ok := f.files[q.Get("path")]; ok {
			_, _ = io.WriteString(w, c)
			return
		}
		http.NotFound(w, r)
	case route == "filesystem/exists":
		var in struct{ Paths []string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		out := map[string]bool{}
		for _, p := range in.Paths {
			_, file := f.files[p]
			out[p] = file || f.dirs[p]
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"paths": out})
	case route == "filesystem/directories":
		var in struct{ Paths []string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		for _, p := range in.Paths {
			if f.dirs[p] {
				http.Error(w, "exists", http.StatusBadRequest)
				return
			}
			for d := p; d != "/"; d = path.Dir(d) {
				f.dirs[d] = true
			}
		}
	case route == "fileio/upload" || route == "fileio/overwrite":
		file, hdr, err := r.FormFile("file")
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		dest := q.Get("dest")
		if route == "fileio/upload" {
			if !f.dirs[dest] {
				http.Error(w, "no folder "+dest, http.StatusBadRequest)
				return
			}
			dest = path.Join(dest, hdr.Filename)
			if _, ok := f.files[dest]; ok {
				http.Error(w, "exists", http.StatusBadRequest)
				return
			}
		}
		c, _ := io.ReadAll(file)
		f.files[dest] = string(c)
		_ = json.NewEncoder(w).Encode(map[string]any{"file": map[string]string{"id": "id:" + dest, "path": dest}})
	case strings.HasSuffix(route, "/metadata/add"):
		id, _ := url.PathUnescape(strings.TrimSuffix(strings.TrimPrefix(route, "filesystem/"), "/metadata/add"))
		var in struct {
			AVUs []map[string]string `json:"irods-avus"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		f.avus[strings.TrimPrefix(id, "id:")] = in.AVUs
	default:
		f.t.Errorf("unexpected terrain call %s %s", r.Method, r.URL)
		http.NotFound(w, r)
	}
}

func (f *fakeTerrain) list(w http.ResponseWriter, q url.Values) {
	dir := q.Get("path")
	var folders, files []map[string]string
	for d := range f.dirs {
		if path.Dir(d) == dir && d != dir {
			folders = append(folders, map[string]string{"path": d})
		}
	}
	for p := range f.files {
		if path.Dir(p) == dir {
			files = append(files, map[string]string{"path": p})
		}
	}
	all := append(folders, files...)
	offset, _ := strconv.Atoi(q.Get("offset"))
	limit, _ := strconv.Atoi(q.Get("limit"))
	page := all[min(offset, len(all)):min(offset+limit, len(all))]
	out := map[string]any{"folders": []map[string]string{}, "files": []map[string]string{}, "total": len(all)}
	for _, e := range page {
		if f.dirs[e["path"]] {
			out["folders"] = append(out["folders"].([]map[string]string), e)
		} else {
			out["files"] = append(out["files"].([]map[string]string), e)
		}
	}
	_ = json.NewEncoder(w).Encode(out)
}

func newTestTerrain(t *testing.T) (*Terrain, *fakeTerrain) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := newSigner(key)
	if err != nil {
		t.Fatal(err)
	}
	fake := &fakeTerrain{t: t, key: &key.PublicKey, dirs: map[string]bool{"/iplant/home/ipcdev": true}, files: map[string]string{}, avus: map[string][]map[string]string{}}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	base, _ := url.Parse(srv.URL + "/terrain")
	return NewTerrain(base, signer, time.Minute), fake
}

func TestTerrainList(t *testing.T) {
	tr, fake := newTestTerrain(t)
	dir := "/iplant/home/ipcdev/many"
	fake.dirs[dir], fake.dirs[dir+"/sub"] = true, true
	n := listPageSize + 5
	for i := range n {
		fake.files[fmt.Sprintf("%s/f%04d", dir, i)] = "x"
	}
	entries, err := tr.List(t.Context(), "ipcdev", dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != n+1 || !slices.Contains(entries, Entry{Path: dir + "/sub", Dir: true}) {
		t.Errorf("listed %d entries, want %d files and the sub folder across pages", len(entries), n)
	}
}

func TestTerrainTransfers(t *testing.T) {
	tr, fake := newTestTerrain(t)
	home := "/iplant/home/ipcdev"
	avus := []opapi.MetadataAVU{{Attribute: "ipc-analysis-id", Value: "a-1", Unit: "UUID"}}
	tests := []struct {
		name string
		path string
		body string
	}{
		{"new file in a new folder", home + "/analyses/out/nested/result.txt", "first"},
		{"second file in the same folder", home + "/analyses/out/nested/other.txt", "other"},
		{"existing file is overwritten", home + "/analyses/out/nested/result.txt", "second"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tr.Upload(t.Context(), "ipcdev", tt.path, strings.NewReader(tt.body), avus); err != nil {
				t.Fatal(err)
			}
			rc, err := tr.Download(t.Context(), "ipcdev", tt.path)
			if err != nil {
				t.Fatal(err)
			}
			got, _ := io.ReadAll(rc)
			_ = rc.Close()
			if string(got) != tt.body {
				t.Errorf("downloaded %q, want %q", got, tt.body)
			}
			if a := fake.avus[tt.path]; len(a) != 1 || a[0]["attr"] != "ipc-analysis-id" {
				t.Errorf("metadata = %v", a)
			}
		})
	}

	_, err := tr.Download(t.Context(), "ipcdev", home+"/missing")
	var nf *NotFoundError
	if !errors.As(err, &nf) {
		t.Errorf("downloading a missing file: %v, want NotFoundError", err)
	}
	if err := tr.Upload(t.Context(), "someone-else", home+"/x", strings.NewReader("x"), nil); err == nil {
		t.Error("terrain accepted a token for a user it doesn't know; the fake checks the subject")
	}
}
