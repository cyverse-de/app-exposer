// Package filetransfer is the VICE file-transfer sidecar protocol: POST
// /download or /upload starts a transfer and returns its record, and GET
// /download/{uuid} or /upload/{uuid} reports on it. vice-file-transfers and
// vice-transfers serve it; the operators drive it.
package filetransfer

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/cyverse-de/app-exposer/common"
)

var log = common.Log

// Port is where the sidecar listens.
const Port = 60001

// Routes that start transfers.
const (
	RouteDownload = "/download"
	RouteUpload   = "/upload"
)

// Transfer kinds and statuses.
const (
	KindDownload = "download"
	KindUpload   = "upload"

	StatusRequested   = "requested"
	StatusDownloading = "downloading"
	StatusUploading   = "uploading"
	StatusFailed      = "failed"
	StatusCompleted   = "completed"
)

// Record is a transfer as the sidecar reports it.
type Record struct {
	UUID           string    `json:"uuid"`
	StartTime      time.Time `json:"start_time"`
	CompletionTime time.Time `json:"completion_time"`
	Status         string    `json:"status"`
	Kind           string    `json:"kind"`
}

// Done reports whether the transfer has finished, either way.
func (r Record) Done() bool {
	return r.Status == StatusCompleted || r.Status == StatusFailed
}

// Polling grows from initialPollInterval to maxPollInterval in
// pollIntervalStep increments, trading a little tail latency for fewer
// requests during long transfers.
const (
	initialPollInterval = 5 * time.Second
	maxPollInterval     = 15 * time.Second
	pollIntervalStep    = 5 * time.Second
)

// Client drives a sidecar.
type Client struct {
	// HTTP sends each request; it must have a timeout.
	HTTP *http.Client
	// Sleep waits between polls, returning false once ctx is done;
	// common.SleepCtx in production.
	Sleep func(ctx context.Context, d time.Duration) bool
}

// Run starts a transfer on the sidecar at base and waits for it to finish.
// The caller's ctx bounds the whole transfer; name labels log messages.
func (c *Client) Run(ctx context.Context, base *url.URL, route, name string) error {
	start := base.JoinPath(route)
	rec, err := c.call(ctx, http.MethodPost, start.String())
	if err != nil {
		return fmt.Errorf("requesting transfer: %w", err)
	}
	log.Infof("file transfer started for %s (uuid %s)", name, rec.UUID)

	interval, began := initialPollInterval, time.Now()
	lastLogged := began
	for !rec.Done() {
		if !c.Sleep(ctx, interval) {
			return fmt.Errorf("file transfer canceled for %s after %s: %w", name, time.Since(began).Truncate(time.Second), ctx.Err())
		}
		interval = min(interval+pollIntervalStep, maxPollInterval)
		if time.Since(lastLogged) >= time.Minute {
			log.Infof("file transfer in progress for %s (uuid %s, %s elapsed)", name, rec.UUID, time.Since(began).Truncate(time.Second))
			lastLogged = time.Now()
		}
		if rec, err = c.call(ctx, http.MethodGet, start.JoinPath(rec.UUID).String()); err != nil {
			return fmt.Errorf("polling transfer status: %w", err)
		}
	}
	if rec.Status == StatusFailed {
		log.Errorf("file transfer failed for %s (uuid %s); the sidecar's logs say why", name, rec.UUID)
		return fmt.Errorf("file transfer failed for %s", name)
	}
	log.Infof("file transfer complete for %s (uuid %s)", name, rec.UUID)
	return nil
}

func (c *Client) call(ctx context.Context, method, u string) (Record, error) {
	req, err := http.NewRequestWithContext(ctx, method, u, nil)
	if err != nil {
		return Record{}, err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return Record{}, err
	}
	defer common.CloseBody(resp)
	if resp.StatusCode/100 != 2 {
		return Record{}, fmt.Errorf("%s %s returned %d", method, u, resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return Record{}, fmt.Errorf("reading the response: %w", err)
	}
	var rec Record
	if err := json.Unmarshal(body, &rec); err != nil {
		return Record{}, fmt.Errorf("unmarshalling the response: %w", err)
	}
	return rec, nil
}
