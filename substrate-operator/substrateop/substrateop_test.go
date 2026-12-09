package substrateop

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
	"github.com/cyverse-de/app-exposer/substrate-operator/atefake"
	"github.com/cyverse-de/app-exposer/substrate-operator/naming"
	"github.com/cyverse-de/app-exposer/substrate-operator/state"
	"github.com/cyverse-de/app-exposer/substrate-operator/store"
	"github.com/labstack/echo/v4"
	ateapi "go.ate.dev/substrate/api/ateapi/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestGrantedResources(t *testing.T) {
	op := newTestOperator(t, atefake.New())
	tests := []struct {
		name string
		ask  opapi.ResourceSpec
		want opapi.GrantedResources
	}{
		{"defaults", opapi.ResourceSpec{}, opapi.GrantedResources{CPUMillicores: 1000, MemoryBytes: 2 << 30}},
		{"fractional cores", opapi.ResourceSpec{MaxCPUCores: 0.5, MaxMemoryBytes: 1 << 30}, opapi.GrantedResources{CPUMillicores: 500, MemoryBytes: 1 << 30}},
		{"clamped", opapi.ResourceSpec{MaxCPUCores: 64, MaxMemoryBytes: 1 << 40}, opapi.GrantedResources{CPUMillicores: 4000, MemoryBytes: 8 << 30}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := op.grantedResources(tt.ask); got != tt.want {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

// request sends a request to the operator's v1 routes and returns the status
// and body.
func request(t *testing.T, e *echo.Echo, method, path string, body any) (int, []byte) {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest(method, opapi.PathPrefix+path, &buf)
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	return rec.Code, rec.Body.Bytes()
}

// waitForState polls the fake until the actor reaches want, since resumes
// run in the background.
func waitForState(t *testing.T, ate *atefake.Control, spec opapi.AnalysisSpec, want ateapi.ActorState) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if a := ate.Actor(naming.Atespace(spec.UserID), naming.Actor(string(spec.ExternalID))); a != nil && a.GetStatus().GetState() == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("actor never reached %v", want)
}

func TestLifecycle(t *testing.T) {
	ate := atefake.New(testWorker())
	op := newTestOperator(t, ate)
	e := op.e
	spec := testSpec("lifecycle-1")
	path := "/analyses/" + string(spec.AnalysisID)
	atespace, actor := naming.Atespace(spec.UserID), naming.Actor(string(spec.ExternalID))

	steps := []struct {
		name       string
		method     string
		path       string
		body       any
		wantStatus int
		after      func(t *testing.T)
	}{
		{"launch", http.MethodPost, "/analyses", spec, http.StatusCreated, func(t *testing.T) {
			waitForState(t, ate, spec, ateapi.ActorState_ACTOR_STATE_RUNNING)
			tmpl := ate.Template(atespace, naming.Template(string(spec.ExternalID)))
			app := tmpl.GetContainers()[0]
			if got := app.GetImage(); got != "quay.io/jupyter/base-notebook@"+testDigest {
				t.Errorf("template image = %q", got)
			}
			if got := app.GetVolumeMounts()[0].GetMountPath(); got != "/home/jovyan" {
				t.Errorf("working directory mounted at %q, want the spec's", got)
			}
		}},
		{"relaunch is idempotent", http.MethodPost, "/analyses", spec, http.StatusCreated, nil},
		{"suspend", http.MethodPost, path + opapi.RouteSuspend, nil, http.StatusAccepted, func(t *testing.T) {
			waitForState(t, ate, spec, ateapi.ActorState_ACTOR_STATE_SUSPENDED)
		}},
		{"describe suspended", http.MethodGet, path, nil, http.StatusOK, nil},
		{"hold", http.MethodPut, path + opapi.RouteResumeHold, nil, http.StatusNoContent, func(t *testing.T) {
			assertResumeHold(t, op, spec.AnalysisID, store.ResumeHoldTimeLimit)
		}},
		{"hold again", http.MethodPut, path + opapi.RouteResumeHold, nil, http.StatusNoContent, nil},
		{"resume clears the hold", http.MethodPost, path + opapi.RouteResume, nil, http.StatusAccepted, func(t *testing.T) {
			assertResumeHold(t, op, spec.AnalysisID, "")
			waitForState(t, ate, spec, ateapi.ActorState_ACTOR_STATE_RUNNING)
		}},
		{"permissions", http.MethodPut, path + opapi.RoutePermissions, opapi.Permissions{AllowedUsers: []string{"alice@example.org", "bob@example.org"}}, http.StatusOK, nil},
		{"crash", "", "", nil, 0, func(*testing.T) { ate.SetState(atespace, actor, ateapi.ActorState_ACTOR_STATE_CRASHED) }},
		{"resume a crashed analysis", http.MethodPost, path + opapi.RouteResume, nil, http.StatusConflict, nil},
		{"suspend a crashed analysis", http.MethodPost, path + opapi.RouteSuspend, nil, http.StatusConflict, nil},
		{"delete", http.MethodDelete, path, nil, http.StatusNoContent, func(t *testing.T) {
			if ate.Actor(atespace, actor) != nil || ate.Template(atespace, naming.Template(string(spec.ExternalID))) != nil {
				t.Error("delete left the actor or its template behind")
			}
		}},
		{"suspend a deleted analysis", http.MethodPost, path + opapi.RouteSuspend, nil, http.StatusNotFound, nil},
		{"hold a deleted analysis", http.MethodPut, path + opapi.RouteResumeHold, nil, http.StatusNotFound, nil},
	}
	for _, s := range steps {
		t.Run(s.name, func(t *testing.T) {
			if s.method != "" {
				if code, body := request(t, e, s.method, s.path, s.body); code != s.wantStatus {
					t.Fatalf("status %d, want %d; body %s", code, s.wantStatus, body)
				}
			}
			if s.after != nil {
				s.after(t)
			}
		})
	}
}

func assertResumeHold(t *testing.T, op *testOperator, id opapi.AnalysisID, want string) {
	t.Helper()
	rec, err := op.store.Get(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if rec.ResumeHold != want {
		t.Errorf("resume hold = %q, want %q", rec.ResumeHold, want)
	}
}

func TestDescribeSuspended(t *testing.T) {
	ate := atefake.New(testWorker())
	e := newTestOperator(t, ate).e
	spec := testSpec("describe-1")
	request(t, e, http.MethodPost, "/analyses", spec)
	waitForState(t, ate, spec, ateapi.ActorState_ACTOR_STATE_RUNNING)
	request(t, e, http.MethodPost, "/analyses/"+string(spec.AnalysisID)+opapi.RouteSuspend, nil)

	_, body := request(t, e, http.MethodGet, "/analyses/"+string(spec.AnalysisID), nil)
	var a opapi.Analysis
	if err := json.Unmarshal(body, &a); err != nil {
		t.Fatal(err)
	}
	if a.State != opapi.StateSuspended || a.SuspendedAt == nil || a.Ready {
		t.Errorf("got state %s, suspendedAt %v, ready %v; want suspended, set, false", a.State, a.SuspendedAt, a.Ready)
	}
	if a.AccessURL != "https://"+a.Subdomain+".cyverse.run" {
		t.Errorf("accessURL = %q", a.AccessURL)
	}
}

func TestCapacity(t *testing.T) {
	full := testWorker()
	full.Status.Allocated = &ateapi.WorkerResources{CpuMillicores: 4000, MemoryBytes: 8 << 30}
	other := testWorker()
	other.Labels = map[string]string{"workload": "jupyter"}

	tests := []struct {
		name          string
		workers       []*ateapi.Worker
		wantMax       int
		wantAvailable int
	}{
		{"empty worker", []*ateapi.Worker{testWorker()}, 4, 4},
		{"full worker", []*ateapi.Worker{full}, 4, 0},
		{"other pools ignored", []*ateapi.Worker{testWorker(), other}, 4, 4},
		{"no workers", nil, 0, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newTestOperator(t, atefake.New(tt.workers...)).e
			_, body := request(t, e, http.MethodGet, opapi.RouteCapacity, nil)
			var c opapi.Capacity
			if err := json.Unmarshal(body, &c); err != nil {
				t.Fatal(err)
			}
			if c.MaxAnalyses != tt.wantMax || c.AvailableSlots != tt.wantAvailable {
				t.Errorf("max %d, available %d; want %d, %d", c.MaxAnalyses, c.AvailableSlots, tt.wantMax, tt.wantAvailable)
			}
			if code, _ := request(t, e, http.MethodPost, "/analyses", testSpec("cap-1")); (tt.wantAvailable == 0) != (code == http.StatusConflict) {
				t.Errorf("launch status %d with %d available slots", code, tt.wantAvailable)
			}
		})
	}
}

func TestUnsyncedReads(t *testing.T) {
	kube := fake.NewClientset()
	records := store.NewConfigMaps(kube, "substrate")
	op, err := New(Deps{
		ATE: atefake.New(testWorker()), Records: records, Kube: kube,
		Cache: state.NewCache(), Leader: &state.Leader{}, Activity: state.NewActivity(records, time.Hour),
	}, Config{
		FrontendBaseURL:    "https://cyverse.run",
		WorkerSelector:     workerLabels,
		DefaultResources:   opapi.GrantedResources{CPUMillicores: 1000, MemoryBytes: 2 << 30},
		MaxResources:       opapi.GrantedResources{CPUMillicores: 4000, MemoryBytes: 8 << 30},
		ResumeTimeout:      time.Minute,
		PendingResumeAfter: time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	e := echo.New()
	op.RegisterRoutes(e.Group(opapi.PathPrefix))
	tests := []struct {
		method, path string
		body         any
	}{
		{http.MethodGet, "/analyses", nil},
		{http.MethodGet, opapi.RouteCapacity, nil},
		{http.MethodPost, "/analyses", testSpec("unsynced-1")},
	}
	for _, tt := range tests {
		t.Run(tt.method+" "+tt.path, func(t *testing.T) {
			if code, _ := request(t, e, tt.method, tt.path, tt.body); code != http.StatusServiceUnavailable {
				t.Errorf("status %d before the first poll, want 503", code)
			}
		})
	}
}
