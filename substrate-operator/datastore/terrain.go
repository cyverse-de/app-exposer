package datastore

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"time"

	"github.com/cyverse-de/app-exposer/common"
	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
)

const (
	// apiTimeout bounds terrain calls that move no file contents.
	apiTimeout = time.Minute
	// listPageSize is how many entries each folder listing page asks for.
	listPageSize = 1000
	deJWTHeader  = "X-Iplant-De-Jwt"
)

// Terrain is a Store backed by terrain's secured routes.
type Terrain struct {
	base     *url.URL
	signer   *Signer
	api      *http.Client
	transfer *http.Client
}

// NewTerrain returns a Store for the terrain at base, e.g.
// "http://terrain". transferTimeout bounds one file's download or upload.
func NewTerrain(base *url.URL, signer *Signer, transferTimeout time.Duration) *Terrain {
	return &Terrain{
		base:     base,
		signer:   signer,
		api:      &http.Client{Timeout: apiTimeout},
		transfer: &http.Client{Timeout: transferTimeout},
	}
}

// do sends a request as user and returns the response when it's a 2xx.
func (t *Terrain) do(ctx context.Context, client *http.Client, user, method, route string, query url.Values, body io.Reader, contentType string) (*http.Response, error) {
	u := t.base.JoinPath("secured", route)
	u.RawQuery = query.Encode()
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return nil, err
	}
	token, err := t.signer.Sign(user)
	if err != nil {
		return nil, fmt.Errorf("signing a DE JWT for %s: %w", user, err)
	}
	req.Header.Set(deJWTHeader, token)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("terrain %s %s: %w", method, route, err)
	}
	if resp.StatusCode/100 == 2 {
		return resp, nil
	}
	defer common.CloseBody(resp)
	detail := common.ErrorDetail(resp)
	if resp.StatusCode == http.StatusNotFound {
		return nil, &NotFoundError{Path: query.Get("path")}
	}
	return nil, fmt.Errorf("terrain %s %s answered %s, which for 401 or 403 usually means terrain doesn't accept the operator's signing key: %s", method, route, resp.Status, detail)
}

func (t *Terrain) postJSON(ctx context.Context, user, route string, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	resp, err := t.do(ctx, t.api, user, http.MethodPost, route, nil, bytes.NewReader(body), "application/json")
	if err != nil {
		return err
	}
	defer common.CloseBody(resp)
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

type listing struct {
	Folders []struct {
		Path string `json:"path"`
	} `json:"folders"`
	Files []struct {
		Path string `json:"path"`
	} `json:"files"`
	Total int `json:"total"`
}

// List implements Store.
func (t *Terrain) List(ctx context.Context, user, dir string) ([]Entry, error) {
	var entries []Entry
	for offset := 0; ; offset += listPageSize {
		q := url.Values{"path": {dir}, "limit": {strconv.Itoa(listPageSize)}, "offset": {strconv.Itoa(offset)}}
		resp, err := t.do(ctx, t.api, user, http.MethodGet, "filesystem/paged-directory", q, nil, "")
		if err != nil {
			return nil, err
		}
		var page listing
		err = json.NewDecoder(resp.Body).Decode(&page)
		common.CloseBody(resp)
		if err != nil {
			return nil, fmt.Errorf("decoding the listing of %s: %w", dir, err)
		}
		for _, f := range page.Folders {
			entries = append(entries, Entry{Path: f.Path, Dir: true})
		}
		for _, f := range page.Files {
			entries = append(entries, Entry{Path: f.Path})
		}
		if len(page.Folders)+len(page.Files) < listPageSize || len(entries) >= page.Total {
			return entries, nil
		}
	}
}

// Download implements Store.
func (t *Terrain) Download(ctx context.Context, user, p string) (io.ReadCloser, error) {
	resp, err := t.do(ctx, t.transfer, user, http.MethodGet, "fileio/download", url.Values{"path": {p}}, nil, "")
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

// Upload implements Store. terrain's upload refuses an existing file and
// its folder create refuses an existing folder, so it checks both first.
func (t *Terrain) Upload(ctx context.Context, user, p string, body io.Reader, avus []opapi.MetadataAVU) error {
	dir := path.Dir(p)
	var exists struct {
		Paths map[string]bool `json:"paths"`
	}
	if err := t.postJSON(ctx, user, "filesystem/exists", map[string][]string{"paths": {dir, p}}, &exists); err != nil {
		return err
	}
	if !exists.Paths[dir] {
		if err := t.postJSON(ctx, user, "filesystem/directories", map[string][]string{"paths": {dir}}, nil); err != nil {
			return fmt.Errorf("creating %s: %w", dir, err)
		}
	}

	route, dest := "fileio/upload", dir
	if exists.Paths[p] {
		route, dest = "fileio/overwrite", p
	}
	id, err := t.send(ctx, user, route, dest, path.Base(p), body)
	if err != nil {
		return err
	}
	if len(avus) == 0 {
		return nil
	}
	irods := make([]map[string]string, 0, len(avus))
	for _, a := range avus {
		irods = append(irods, map[string]string{"attr": a.Attribute, "value": a.Value, "unit": a.Unit})
	}
	if err := t.postJSON(ctx, user, "filesystem/"+url.PathEscape(id)+"/metadata/add", map[string]any{"irods-avus": irods}, nil); err != nil {
		return fmt.Errorf("adding metadata to %s: %w", p, err)
	}
	return nil
}

// send streams body to terrain as a multipart upload and returns the new
// file's ID.
func (t *Terrain) send(ctx context.Context, user, route, dest, name string, body io.Reader) (string, error) {
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	go func() {
		part, err := mw.CreateFormFile("file", name)
		if err == nil {
			_, err = io.Copy(part, body)
		}
		if err == nil {
			err = mw.Close()
		}
		pw.CloseWithError(err)
	}()
	resp, err := t.do(ctx, t.transfer, user, http.MethodPost, route, url.Values{"dest": {dest}}, pr, mw.FormDataContentType())
	// Unblocks the writer if terrain stopped reading early.
	pr.CloseWithError(io.ErrClosedPipe)
	if err != nil {
		return "", err
	}
	defer common.CloseBody(resp)
	var stat struct {
		File struct {
			ID string `json:"id"`
		} `json:"file"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&stat); err != nil {
		return "", fmt.Errorf("decoding terrain's answer to uploading %s: %w", path.Join(dest, name), err)
	}
	return stat.File.ID, nil
}
