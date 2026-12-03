package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/cyverse-de/app-exposer/common"
	"github.com/cyverse-de/app-exposer/filetransfer"
	"github.com/cyverse-de/app-exposer/substrate-operator/brokerapi"
)

// placeholderAuth is replaced with the actor's JWT by the egress gateway.
const placeholderAuth = "Bearer replaced-by-the-egress-gateway"

type transfers struct {
	broker *url.URL
	dir    string
	uid    int
	client *http.Client
	runs   *runs
}

// routes serves the file-transfer sidecar protocol.
func (t *transfers) routes() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+filetransfer.RouteDownload, t.handleStart(filetransfer.KindDownload))
	mux.HandleFunc("POST "+filetransfer.RouteUpload, t.handleStart(filetransfer.KindUpload))
	mux.HandleFunc("GET "+filetransfer.RouteDownload+"/{id}", t.handleStatus)
	mux.HandleFunc("GET "+filetransfer.RouteUpload+"/{id}", t.handleStatus)
	return mux
}

func (t *transfers) handleStart(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, t.start(kind))
	}
}

func (t *transfers) handleStatus(w http.ResponseWriter, r *http.Request) {
	rec, ok := t.runs.get(r.PathValue("id"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	writeJSON(w, rec)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Debugf("writing a transfer record: %v", err)
	}
}

// start runs a transfer of kind in the background, unless one is running,
// and returns its record.
func (t *transfers) start(kind string) filetransfer.Record {
	work, status := t.download, filetransfer.StatusDownloading
	if kind == filetransfer.KindUpload {
		work, status = t.upload, filetransfer.StatusUploading
	}
	rec, started := t.runs.begin(kind, status)
	if !started {
		return rec
	}
	go func() {
		err := work(context.Background())
		if err != nil {
			log.Errorf("%s %s failed; the data broker or the Data Store may be unreachable, or the file too large for --transfer-timeout: %v", kind, rec.UUID, err)
		} else {
			log.Infof("%s %s completed", kind, rec.UUID)
		}
		t.runs.finish(rec.UUID, err)
	}()
	return rec
}

func (t *transfers) request(ctx context.Context, method, route string, q url.Values, body io.Reader) (*http.Response, error) {
	u := t.broker.JoinPath(route)
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", placeholderAuth)
	resp, err := t.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", method, route, err)
	}
	if resp.StatusCode/100 != 2 {
		defer common.CloseBody(resp)
		return nil, fmt.Errorf("%s %s %s answered %s: %s", method, route, q.Get(brokerapi.PathParam), resp.Status, common.ErrorDetail(resp))
	}
	return resp, nil
}

func (t *transfers) manifest(ctx context.Context) (brokerapi.Manifest, error) {
	var m brokerapi.Manifest
	resp, err := t.request(ctx, http.MethodGet, brokerapi.RouteManifest, nil, nil)
	if err != nil {
		return m, err
	}
	defer common.CloseBody(resp)
	return m, json.NewDecoder(resp.Body).Decode(&m)
}

// download stages every input, replacing files already there.
func (t *transfers) download(ctx context.Context) error {
	m, err := t.manifest(ctx)
	if err != nil {
		return err
	}
	for _, in := range m.Inputs {
		dest, err := t.local(in.Dest)
		if err != nil {
			return err
		}
		if err := t.fetch(ctx, in.Path, dest); err != nil {
			return err
		}
	}
	log.Infof("staged %d input files in %s", len(m.Inputs), t.dir)
	return nil
}

// local maps a manifest's relative destination into the working directory.
func (t *transfers) local(rel string) (string, error) {
	if !filepath.IsLocal(rel) {
		return "", fmt.Errorf("the broker named %q, outside the working directory", rel)
	}
	return filepath.Join(t.dir, rel), nil
}

// fetch downloads one file through a temporary file, so a failed download
// leaves no partial file behind.
func (t *transfers) fetch(ctx context.Context, from, dest string) error {
	if err := t.mkdirAll(filepath.Dir(dest)); err != nil {
		return err
	}
	resp, err := t.request(ctx, http.MethodGet, brokerapi.RouteInputs, url.Values{brokerapi.PathParam: {from}}, nil)
	if err != nil {
		return err
	}
	defer common.CloseBody(resp)
	tmp, err := os.CreateTemp(filepath.Dir(dest), ".vice-transfer-*")
	if err != nil {
		return err
	}
	defer func() {
		if err := os.Remove(tmp.Name()); err != nil && !os.IsNotExist(err) {
			log.Warnf("removing %s: %v", tmp.Name(), err)
		}
	}()
	_, err = io.Copy(tmp, resp.Body)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("downloading %s: %w", from, err)
	}
	if err := t.chown(tmp.Name()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), dest)
}

// mkdirAll creates dir and its missing parents, given to the app's user.
func (t *transfers) mkdirAll(dir string) error {
	var missing []string
	for d := dir; d != t.dir && strings.HasPrefix(d, t.dir); d = filepath.Dir(d) {
		if _, err := os.Stat(d); err == nil {
			break
		}
		missing = append(missing, d)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for _, d := range missing {
		if err := t.chown(d); err != nil {
			return err
		}
	}
	return nil
}

func (t *transfers) chown(p string) error {
	if t.uid < 0 {
		return nil
	}
	if err := os.Lchown(p, t.uid, -1); err != nil {
		return fmt.Errorf("giving %s to uid %d; the container may lack CAP_CHOWN: %w", p, t.uid, err)
	}
	return nil
}

// upload sends every regular file in the working directory except the
// excluded ones, keeping their relative paths.
func (t *transfers) upload(ctx context.Context) error {
	m, err := t.manifest(ctx)
	if err != nil {
		return err
	}
	n := 0
	err = filepath.WalkDir(t.dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(t.dir, p)
		if err != nil || rel == "." {
			return err
		}
		rel = filepath.ToSlash(rel)
		if excluded(m.Excludes, rel) || strings.HasPrefix(path.Base(rel), ".vice-transfer-") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		n++
		return t.send(ctx, p, rel)
	})
	if err != nil {
		return err
	}
	log.Infof("uploaded %d files from %s", n, t.dir)
	return nil
}

func (t *transfers) send(ctx context.Context, p, rel string) error {
	f, err := os.Open(p)
	if err != nil {
		return err
	}
	defer func() {
		if err := f.Close(); err != nil {
			log.Debugf("closing %s: %v", p, err)
		}
	}()
	resp, err := t.request(ctx, http.MethodPut, brokerapi.RouteOutputs, url.Values{brokerapi.PathParam: {rel}}, f)
	if err != nil {
		return err
	}
	common.CloseBody(resp)
	return nil
}

// excluded reports whether rel is an excluded path or lies under one.
func excluded(excludes []string, rel string) bool {
	for _, ex := range excludes {
		ex = strings.Trim(path.Clean(ex), "/")
		if rel == ex || strings.HasPrefix(rel, ex+"/") {
			return true
		}
	}
	return false
}
