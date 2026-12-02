package operatorclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/cyverse-de/app-exposer/common"
	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"golang.org/x/oauth2"
)

var log = common.Log.WithFields(logrus.Fields{"package": "operatorclient"})

// ErrCapacityExhausted is returned when an operator responds with 409 Conflict,
// meaning it has no available slots for new analyses.
var ErrCapacityExhausted = errors.New("operator at capacity")

// HTTPStatusError is returned when an operator responds with a non-2xx,
// non-409 status. Carries the status code so callers (e.g. the scheduler)
// can decide whether the failure is transient and worth trying another
// operator. The body is captured for logging.
type HTTPStatusError struct {
	StatusCode int
	Body       string
}

// Error returns a formatted error string including the status and body.
func (e *HTTPStatusError) Error() string {
	return fmt.Sprintf("operator returned HTTP %d: %s", e.StatusCode, e.Body)
}

// Transient reports whether the status is in the 5xx range, which typically
// indicates an unhealthy operator rather than a request our caller built
// wrong. Scheduler policy uses this to decide whether to try the next
// operator or abort the whole launch.
func (e *HTTPStatusError) Transient() bool {
	return e.StatusCode >= 500 && e.StatusCode <= 599
}

// Client communicates with a single operator over HTTP. It speaks the v1 API
// when the operator serves /v1/info and the legacy unversioned API otherwise;
// callers don't need to know which.
type Client struct {
	id                uuid.UUID
	name              string
	baseURL           *url.URL
	http              *http.Client
	acceptingLaunches bool

	infoMu    sync.Mutex
	info      *opapi.Info // nil for a legacy operator
	infoKnown bool
}

// NewClient creates a new operator Client from an OperatorAdminSummary
// (the DB-backed shape that carries the operator's UUID). When ts is
// non-nil, an oauth2.Transport is inserted into the transport chain so
// that every request carries a Bearer token (automatically refreshed).
// When summary.TLSSkipVerify is true, TLS certificate verification is
// skipped — use only for development/testing with self-signed certs.
func NewClient(summary OperatorAdminSummary, ts oauth2.TokenSource) (*Client, error) {
	u, err := url.Parse(summary.URL)
	if err != nil {
		return nil, fmt.Errorf("parsing operator URL %q: %w", summary.URL, err)
	}

	transport := http.RoundTripper(http.DefaultTransport)
	if summary.TLSSkipVerify {
		// Clone DefaultTransport to preserve connection pooling, timeouts, and
		// proxy settings — only override the TLS verification.
		dt := http.DefaultTransport.(*http.Transport).Clone()
		dt.TLSClientConfig.InsecureSkipVerify = true //nolint:gosec // intentional for dev/testing
		transport = dt
		log.Warnf("operator %q: TLS certificate verification disabled (tls_skip_verify)", summary.Name)
	}

	// When a token source is provided, wrap the transport so every outgoing
	// request carries an Authorization: Bearer header. Token refresh is
	// handled automatically by oauth2.Transport.
	if ts != nil {
		transport = &oauth2.Transport{Source: ts, Base: transport}
	}

	return &Client{
		id:                summary.ID,
		name:              summary.Name,
		baseURL:           u,
		acceptingLaunches: summary.AcceptingLaunches,
		http: &http.Client{
			Transport: otelhttp.NewTransport(transport),
			Timeout:   30 * time.Second,
		},
	}, nil
}

// doJSON sends body (when non-nil) as JSON and decodes a 2xx response into out
// (when non-nil). Auth is handled by the transport chain (oauth2.Transport
// when configured). Every non-2xx response becomes *HTTPStatusError.
func (c *Client) doJSON(ctx context.Context, method string, u *url.URL, body, out any) error {
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("marshalling %s %s request: %w", method, u.Path, err)
		}
		reader = bytes.NewReader(b)
	}

	req, err := http.NewRequestWithContext(ctx, method, u.String(), reader)
	if err != nil {
		return err
	}
	if reader != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	log.Debugf("operator %s: %s %s", c.name, method, u)
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("operator %s: %s %s: %w", c.name, method, u.Path, err)
	}
	defer common.CloseBody(resp)

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		respBody, _ := io.ReadAll(resp.Body) //nolint:errcheck // best-effort error body read
		return &HTTPStatusError{StatusCode: resp.StatusCode, Body: string(respBody)}
	}
	if out == nil {
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("decoding operator %s %s %s response: %w", c.name, method, u.Path, err)
	}
	return nil
}

// Name returns the operator's configured name.
func (c *Client) Name() string {
	return c.name
}

// ID returns the operator's UUID. Stable across renames — callers that
// need to identify the same operator across config refreshes should index
// by id rather than name.
func (c *Client) ID() uuid.UUID {
	return c.id
}

// AcceptingLaunches reports whether this operator should receive new launches.
// When false the operator is draining: the scheduler skips it for new work but
// it remains in the pool so its running analyses stay listable and reconciled.
func (c *Client) AcceptingLaunches() bool {
	return c.acceptingLaunches
}

// analysisURL builds a URL for an analysis-scoped endpoint under the
// operator's API prefix. An empty subpath addresses the analysis itself.
func (c *Client) analysisURL(ctx context.Context, analysisID AnalysisID, subpath string) (*url.URL, error) {
	prefix, err := c.apiPrefix(ctx)
	if err != nil {
		return nil, err
	}
	return c.baseURL.JoinPath(prefix, opapi.RouteAnalyses, string(analysisID), subpath), nil
}

// Capacity queries the operator for its current cluster capacity.
func (c *Client) Capacity(ctx context.Context) (*CapacityResponse, error) {
	prefix, err := c.apiPrefix(ctx)
	if err != nil {
		return nil, err
	}
	var cap CapacityResponse
	if err := c.doJSON(ctx, http.MethodGet, c.baseURL.JoinPath(prefix, opapi.RouteCapacity), nil, &cap); err != nil {
		log.Errorf("operator %s: capacity query failed: %v", c.name, err)
		return nil, fmt.Errorf("querying capacity: %w", err)
	}
	log.Infof("operator %s: capacity (running=%d, max=%d, available=%d)",
		c.name, cap.RunningAnalyses, cap.MaxAnalyses, cap.AvailableSlots)
	return &cap, nil
}

// LaunchSpec sends a VICESpec to the operator: POST /v1/analyses on a v1
// operator, POST /analyses/spec on a legacy one. Returns ErrCapacityExhausted
// on 409 Conflict. The scheduler only calls this for operators that support
// the spec's version; see Scheduler.LaunchAnalysisSpec.
func (c *Client) LaunchSpec(ctx context.Context, spec *VICESpec) error {
	v1, err := c.isV1(ctx)
	if err != nil {
		return err
	}
	u := c.baseURL.JoinPath("analyses", "spec")
	if v1 {
		u = c.baseURL.JoinPath(opapi.PathPrefix, opapi.RouteAnalyses)
	}
	return c.postLaunch(ctx, u, spec, spec.AnalysisID)
}

// postLaunch POSTs a launch body, mapping 409 Conflict to ErrCapacityExhausted.
func (c *Client) postLaunch(ctx context.Context, u *url.URL, body any, analysisID AnalysisID) error {
	log.Infof("operator %s: POST %s (analysis %s)", c.name, u, analysisID)
	err := c.doJSON(ctx, http.MethodPost, u, body, nil)
	var se *HTTPStatusError
	if errors.As(err, &se) && se.StatusCode == http.StatusConflict {
		log.Infof("operator %s: launch returned 409 Conflict for analysis %s", c.name, analysisID)
		return ErrCapacityExhausted
	}
	if err != nil {
		log.Errorf("operator %s: launch failed for analysis %s: %v", c.name, analysisID, err)
		return err
	}
	return nil
}
