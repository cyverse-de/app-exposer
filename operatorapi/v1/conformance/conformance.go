// Package conformance checks an operator implementation against the v1
// operator API contract. Each implementation calls Run from its own tests with
// a Harness wired to fake backends; every response is validated against
// operatorapi/v1/openapi.yaml as well as checked for contract behaviour
// (idempotent deletes, 404s, feature gating).
package conformance

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers"
	"github.com/getkin/kin-openapi/routers/legacy"

	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
)

// Harness describes the implementation under test.
type Harness struct {
	// Handler serves the v1 routes under opapi.PathPrefix, without auth.
	Handler http.Handler
	// NewSpec returns a launchable spec for a new analysis with the given ID.
	// It must not need features the implementation lacks.
	NewSpec func(id opapi.AnalysisID) opapi.AnalysisSpec
}

// client issues requests to the handler and validates every exchange against
// the OpenAPI document.
type client struct {
	t       *testing.T
	handler http.Handler
	router  routers.Router
}

// response is a completed exchange.
type response struct {
	status int
	body   []byte
}

// Run executes the conformance suite as subtests of t.
func Run(t *testing.T, h Harness) {
	t.Helper()
	c := newClient(t, h.Handler)

	var info opapi.Info
	c.do(http.MethodGet, opapi.RouteInfo, nil, http.StatusOK).decode(t, &info)
	if info.APIVersion != opapi.APIVersion {
		t.Fatalf("info.apiVersion = %q, want %q", info.APIVersion, opapi.APIVersion)
	}

	const id = opapi.AnalysisID("conformance-analysis-1")
	analysisPath := "/analyses/" + string(id)

	t.Run("capacity", func(t *testing.T) {
		c.withT(t).do(http.MethodGet, opapi.RouteCapacity, nil, http.StatusOK)
	})

	t.Run("launch rejects an invalid spec", func(t *testing.T) {
		spec := h.NewSpec("conformance-invalid")
		spec.JobName = ""
		c.withT(t).do(http.MethodPost, opapi.RouteAnalyses, spec, http.StatusBadRequest)
	})

	t.Run("launch", func(t *testing.T) {
		var a opapi.Analysis
		c.withT(t).do(http.MethodPost, opapi.RouteAnalyses, h.NewSpec(id), http.StatusCreated).decode(t, &a)
		if a.AnalysisID != id {
			t.Errorf("launched analysisID = %q, want %q", a.AnalysisID, id)
		}
	})

	t.Run("get", func(t *testing.T) {
		var a opapi.Analysis
		c.withT(t).do(http.MethodGet, analysisPath, nil, http.StatusOK).decode(t, &a)
		if a.AnalysisID != id {
			t.Errorf("analysisID = %q, want %q", a.AnalysisID, id)
		}
	})

	t.Run("get unknown analysis", func(t *testing.T) {
		c.withT(t).do(http.MethodGet, "/analyses/conformance-missing", nil, http.StatusNotFound)
	})

	listTests := []struct {
		name  string
		query url.Values
		want  int
	}{
		{"list by analysis-id", url.Values{opapi.FilterAnalysisID: {string(id)}}, 1},
		{"list with a non-matching filter", url.Values{opapi.FilterAnalysisID: {"conformance-missing"}}, 0},
		{"list with an empty filter", url.Values{opapi.FilterSubdomain: {""}}, 0},
	}
	for _, tt := range listTests {
		t.Run(tt.name, func(t *testing.T) {
			var list opapi.AnalysisList
			c.withT(t).do(http.MethodGet, opapi.RouteAnalyses+"?"+tt.query.Encode(), nil, http.StatusOK).decode(t, &list)
			if len(list.Analyses) != tt.want {
				t.Errorf("got %d analyses, want %d", len(list.Analyses), tt.want)
			}
		})
	}

	t.Run("instances", func(t *testing.T) {
		c.withT(t).do(http.MethodGet, analysisPath+opapi.RouteInstances, nil, http.StatusOK)
	})

	t.Run("logs reject an unknown component", func(t *testing.T) {
		c.withT(t).do(http.MethodGet, analysisPath+opapi.RouteLogs+"?component=bogus", nil, http.StatusBadRequest)
	})

	t.Run("suspend and resume follow features.suspend", func(t *testing.T) {
		if info.Features.Suspend {
			t.Skip("suspend is implemented; its state machine is covered by the implementation's own tests")
		}
		for _, route := range []string{opapi.RouteSuspend, opapi.RouteResume} {
			c.withT(t).do(http.MethodPost, analysisPath+route, nil, http.StatusNotImplemented)
		}
	})

	t.Run("resume-hold follows features.resumeHold", func(t *testing.T) {
		if info.Features.ResumeHold {
			t.Skip("resume holds are implemented; they are covered by the implementation's own tests")
		}
		c.withT(t).do(http.MethodPut, analysisPath+opapi.RouteResumeHold, nil, http.StatusNotImplemented)
	})

	t.Run("list rejects an unknown filter", func(t *testing.T) {
		c.withT(t).do(http.MethodGet, opapi.RouteAnalyses+"?usrname=alice", nil, http.StatusBadRequest)
	})

	t.Run("delete is idempotent", func(t *testing.T) {
		c.withT(t).do(http.MethodDelete, analysisPath, nil, http.StatusNoContent)
		c.withT(t).do(http.MethodDelete, analysisPath, nil, http.StatusNoContent)
		c.withT(t).do(http.MethodDelete, "/analyses/conformance-missing", nil, http.StatusNoContent)
	})
}

func newClient(t *testing.T, handler http.Handler) *client {
	t.Helper()
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(opapi.OpenAPI)
	if err != nil {
		t.Fatalf("loading openapi.yaml: %v", err)
	}
	if err := doc.Validate(context.Background()); err != nil {
		t.Fatalf("openapi.yaml is invalid: %v", err)
	}
	router, err := legacy.NewRouter(doc)
	if err != nil {
		t.Fatalf("building OpenAPI router: %v", err)
	}
	return &client{t: t, handler: handler, router: router}
}

func (c *client) withT(t *testing.T) *client {
	return &client{t: t, handler: c.handler, router: c.router}
}

// do sends a request to path (relative to /v1), asserts the status, and
// validates the request and response against the OpenAPI document.
func (c *client) do(method, path string, body any, wantStatus int) response {
	c.t.Helper()
	var reqBody []byte
	if body != nil {
		var err error
		if reqBody, err = json.Marshal(body); err != nil {
			c.t.Fatalf("encoding request body: %v", err)
		}
	}
	req := httptest.NewRequest(method, opapi.PathPrefix+path, bytes.NewReader(reqBody))
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	c.handler.ServeHTTP(rec, req)
	res := response{status: rec.Code, body: rec.Body.Bytes()}

	if res.status != wantStatus {
		c.t.Fatalf("%s %s: status %d, want %d; body: %s", method, path, res.status, wantStatus, res.body)
	}
	c.validate(method, path, reqBody, rec.Result().Header, res)
	return res
}

// validate checks the exchange against the OpenAPI document. Requests are
// validated only when the test expects success, since several tests send
// deliberately invalid requests.
func (c *client) validate(method, path string, reqBody []byte, header http.Header, res response) {
	c.t.Helper()
	req := httptest.NewRequest(method, opapi.PathPrefix+path, bytes.NewReader(reqBody))
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	route, pathParams, err := c.router.FindRoute(req)
	if err != nil {
		c.t.Fatalf("%s %s is not in openapi.yaml: %v", method, path, err)
	}
	reqInput := &openapi3filter.RequestValidationInput{
		Request:    req,
		PathParams: pathParams,
		Route:      route,
		Options:    &openapi3filter.Options{AuthenticationFunc: openapi3filter.NoopAuthenticationFunc},
	}
	if res.status < 300 {
		if err := openapi3filter.ValidateRequest(context.Background(), reqInput); err != nil {
			c.t.Errorf("%s %s: request does not match openapi.yaml: %v", method, path, err)
		}
	}
	resInput := &openapi3filter.ResponseValidationInput{
		RequestValidationInput: reqInput,
		Status:                 res.status,
		Header:                 header,
		Body:                   io.NopCloser(bytes.NewReader(res.body)),
		Options:                &openapi3filter.Options{IncludeResponseStatus: true},
	}
	if err := openapi3filter.ValidateResponse(context.Background(), resInput); err != nil {
		c.t.Errorf("%s %s: response does not match openapi.yaml: %v", method, path, err)
	}
}

func (r response) decode(t *testing.T, v any) {
	t.Helper()
	if err := json.Unmarshal(r.body, v); err != nil {
		t.Fatalf("decoding response %s: %v", r.body, err)
	}
}
