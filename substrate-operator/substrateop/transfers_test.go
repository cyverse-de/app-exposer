package substrateop

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/cyverse-de/app-exposer/filetransfer"
	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
	"github.com/cyverse-de/app-exposer/substrate-operator/atefake"
	"github.com/cyverse-de/app-exposer/substrate-operator/edge"
	"github.com/cyverse-de/app-exposer/substrate-operator/naming"
	ateapi "go.ate.dev/substrate/api/ateapi/v1"
)

// fakeSidecar finishes every transfer at once, as status says.
type fakeSidecar struct {
	status string
	mu     sync.Mutex
	calls  []string
}

func (s *fakeSidecar) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.calls = append(s.calls, r.Method+" "+r.URL.Path)
	s.mu.Unlock()
	_ = json.NewEncoder(w).Encode(filetransfer.Record{UUID: "x1", Status: s.status})
}

func (s *fakeSidecar) started() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, c := range s.calls {
		if c[:4] == "POST" {
			out = append(out, c)
		}
	}
	return out
}

// withTransfers points the operator's transfers at sidecar, whatever actor
// a request names.
func withTransfers(t *testing.T, op *testOperator, sidecar http.Handler) {
	srv := httptest.NewServer(sidecar)
	t.Cleanup(srv.Close)
	dial := func(ctx context.Context, _, _ string, _ int) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", srv.Listener.Addr().String())
	}
	broker, _ := url.Parse("https://vice-data.cyverse.run")
	op.cfg.Transfers = &TransfersConfig{BrokerURL: broker, Image: "transfers@sha256:0"}
	op.cfg.TransferTimeout = time.Minute
	op.sidecar = &filetransfer.Client{
		HTTP:  &http.Client{Transport: edge.ActorTransport(dial), Timeout: time.Minute},
		Sleep: func(ctx context.Context, _ time.Duration) bool { return ctx.Err() == nil },
	}
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestTransfers(t *testing.T) {
	tests := []struct {
		name        string
		route       string
		suspended   bool
		status      string
		wantStarted string
		wantDeleted bool
	}{
		{"download inputs", opapi.RouteDownloadInputFiles, false, filetransfer.StatusCompleted, "POST /download", false},
		{"save outputs of a suspended analysis resumes it", opapi.RouteSaveOutputFiles, true, filetransfer.StatusCompleted, "POST /upload", false},
		{"save and exit deletes after the upload", opapi.RouteSaveAndExit, false, filetransfer.StatusCompleted, "POST /upload", true},
		{"a failed upload keeps the analysis", opapi.RouteSaveAndExit, false, filetransfer.StatusFailed, "POST /upload", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ate := atefake.New(testWorker())
			op := newTestOperator(t, ate)
			sidecar := &fakeSidecar{status: tt.status}
			withTransfers(t, op, sidecar)
			spec := testSpec("xfer-1")
			path := "/analyses/" + string(spec.AnalysisID)
			atespace, actor := naming.Atespace(spec.UserID), naming.Actor(string(spec.ExternalID))
			if code, body := request(t, op.e, http.MethodPost, "/analyses", spec); code != http.StatusCreated {
				t.Fatalf("launch: %d %s", code, body)
			}
			waitForState(t, ate, spec, ateapi.ActorState_ACTOR_STATE_RUNNING)
			if len(ate.Template(atespace, naming.Template(string(spec.ExternalID))).GetContainers()) != 2 {
				t.Error("the template has no transfers container")
			}
			if tt.suspended {
				ate.SetState(atespace, actor, ateapi.ActorState_ACTOR_STATE_SUSPENDED)
				if err := op.poller.Poll(t.Context()); err != nil {
					t.Fatal(err)
				}
			}

			if code, body := request(t, op.e, http.MethodPost, path+tt.route, nil); code != http.StatusAccepted {
				t.Fatalf("status %d: %s", code, body)
			}
			eventually(t, "the transfer", func() bool { return len(sidecar.started()) == 1 })
			if got := sidecar.started()[0]; got != tt.wantStarted {
				t.Errorf("started %q, want %q", got, tt.wantStarted)
			}
			if tt.suspended && ate.Actor(atespace, actor).GetStatus().GetState() != ateapi.ActorState_ACTOR_STATE_RUNNING {
				t.Error("the analysis wasn't resumed for its transfer")
			}
			if tt.wantDeleted {
				eventually(t, "the delete", func() bool { return ate.Actor(atespace, actor) == nil })
			} else {
				time.Sleep(50 * time.Millisecond)
				if ate.Actor(atespace, actor) == nil {
					t.Error("the analysis was deleted")
				}
			}
		})
	}
}

func TestTransferUnknownAnalysis(t *testing.T) {
	op := newTestOperator(t, atefake.New(testWorker()))
	withTransfers(t, op, &fakeSidecar{status: filetransfer.StatusCompleted})
	if code, _ := request(t, op.e, http.MethodPost, "/analyses/missing"+opapi.RouteSaveAndExit, nil); code != http.StatusNotFound {
		t.Errorf("status %d, want 404", code)
	}
}
