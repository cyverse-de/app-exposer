package main

import (
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/cyverse-de/app-exposer/filetransfer"
	"github.com/cyverse-de/app-exposer/substrate-operator/brokerapi"
)

// fakeBroker serves a manifest and inputs, and records uploads.
type fakeBroker struct {
	manifest brokerapi.Manifest
	files    map[string]string

	mu      sync.Mutex
	uploads map[string]string
}

func (b *fakeBroker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != placeholderAuth {
		http.Error(w, "no placeholder for the gateway to replace", http.StatusUnauthorized)
		return
	}
	p := r.URL.Query().Get(brokerapi.PathParam)
	switch r.URL.Path {
	case brokerapi.RouteManifest:
		_ = json.NewEncoder(w).Encode(b.manifest)
	case brokerapi.RouteInputs:
		c, ok := b.files[p]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, c)
	case brokerapi.RouteOutputs:
		c, _ := io.ReadAll(r.Body)
		b.mu.Lock()
		b.uploads[p] = string(c)
		b.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}
}

// runTransfer drives a sidecar through the operators' protocol client.
func runTransfer(t *testing.T, sidecar *httptest.Server, route string) error {
	base, _ := url.Parse(sidecar.URL)
	c := filetransfer.Client{HTTP: sidecar.Client(), Sleep: func(ctx context.Context, _ time.Duration) bool {
		time.Sleep(10 * time.Millisecond)
		return ctx.Err() == nil
	}}
	return c.Run(t.Context(), base, route, "test")
}

func newSidecar(t *testing.T, b *fakeBroker) (*httptest.Server, string) {
	brk := httptest.NewServer(b)
	t.Cleanup(brk.Close)
	base, _ := url.Parse(brk.URL)
	dir := t.TempDir()
	tr := &transfers{broker: base, dir: dir, uid: -1, client: brk.Client(), runs: newRuns()}
	srv := httptest.NewServer(tr.routes())
	t.Cleanup(srv.Close)
	return srv, dir
}

func TestDownloadThenUpload(t *testing.T) {
	b := &fakeBroker{
		manifest: brokerapi.Manifest{
			Inputs:   []brokerapi.Input{{Path: "/home/in.txt", Dest: "in.txt"}, {Path: "/home/data/deep/b.csv", Dest: "data/deep/b.csv"}},
			Excludes: []string{"in.txt", "data/"},
		},
		files:   map[string]string{"/home/in.txt": "input", "/home/data/deep/b.csv": "b"},
		uploads: map[string]string{},
	}
	srv, dir := newSidecar(t, b)

	if err := runTransfer(t, srv, filetransfer.RouteDownload); err != nil {
		t.Fatal(err)
	}
	for rel, want := range map[string]string{"in.txt": "input", "data/deep/b.csv": "b"} {
		if got, err := os.ReadFile(filepath.Join(dir, rel)); err != nil || string(got) != want {
			t.Errorf("%s = %q, %v; want %q", rel, got, err, want)
		}
	}

	for rel, c := range map[string]string{"results/plot.png": "png", "notes.md": "notes", ".vice-transfer-123": "partial"} {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := runTransfer(t, srv, filetransfer.RouteUpload); err != nil {
		t.Fatal(err)
	}
	if got := slices.Sorted(maps.Keys(b.uploads)); !slices.Equal(got, []string{"notes.md", "results/plot.png"}) {
		t.Errorf("uploaded %v, want the outputs without inputs, excludes or temp files", got)
	}
}

func TestFailedDownload(t *testing.T) {
	b := &fakeBroker{manifest: brokerapi.Manifest{Inputs: []brokerapi.Input{{Path: "/home/gone", Dest: "gone"}}}, uploads: map[string]string{}}
	srv, dir := newSidecar(t, b)
	if err := runTransfer(t, srv, filetransfer.RouteDownload); err == nil {
		t.Error("a missing input reported success")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("a failed download left %v behind", entries)
	}
}

func TestPaths(t *testing.T) {
	tr := &transfers{dir: "/work"}
	for _, tt := range []struct {
		rel     string
		wantErr bool
	}{{"a/b.txt", false}, {"../etc/passwd", true}, {"/etc/passwd", true}, {"a/../../x", true}} {
		if _, err := tr.local(tt.rel); (err != nil) != tt.wantErr {
			t.Errorf("local(%q) err = %v, wantErr %v", tt.rel, err, tt.wantErr)
		}
	}
	for _, tt := range []struct {
		rel  string
		want bool
	}{{"logs", true}, {"logs/x.log", true}, {"logsx", false}, {"data/a.csv", true}, {"notes.md", false}} {
		if got := excluded([]string{"logs", "/data/"}, tt.rel); got != tt.want {
			t.Errorf("excluded(%q) = %v, want %v", tt.rel, got, tt.want)
		}
	}
}
