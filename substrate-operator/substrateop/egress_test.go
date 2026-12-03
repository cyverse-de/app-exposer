package substrateop

import (
	"bytes"
	"encoding/json"
	"net/http"
	"testing"

	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
	"github.com/cyverse-de/app-exposer/substrate-operator/atefake"
	"github.com/cyverse-de/app-exposer/substrate-operator/naming"
	"github.com/cyverse-de/app-exposer/substrate-operator/store"
	ateapi "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
)

func TestEgressOnlyWhenAllowed(t *testing.T) {
	tests := []struct {
		name      string
		allow     bool
		policyErr error
	}{
		{"blocked by default", false, nil},
		{"allowed by the spec", true, nil},
		{"a failed policy undoes the launch", true, status.Error(codes.Unavailable, "ateapi is down")},
	}
	ate := atefake.New(testWorker())
	op := newTestOperator(t, ate)
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ate.FailEgressPolicies(tt.policyErr)
			spec := testSpec(opapi.AnalysisID("egress-" + string(rune('a'+i))))
			spec.AllowHTTPEgress = tt.allow
			code, body := request(t, op.e, http.MethodPost, "/analyses", spec)
			atespace, actor := naming.Atespace(spec.UserID), naming.Actor(string(spec.ExternalID))
			if tt.policyErr != nil {
				if code < http.StatusInternalServerError {
					t.Fatalf("launch status %d, want a 5xx; body %s", code, body)
				}
				if ate.Actor(atespace, actor) != nil || ate.Template(atespace, naming.Template(string(spec.ExternalID))) != nil {
					t.Error("the failed launch left its actor or template behind")
				}
				if code, _ := request(t, op.e, http.MethodGet, "/analyses/"+string(spec.AnalysisID), nil); code != http.StatusNotFound {
					t.Errorf("the failed launch left its record: GET status %d", code)
				}
				return
			}
			if code != http.StatusCreated {
				t.Fatalf("launch status %d; body %s", code, body)
			}
			waitForState(t, ate, spec, ateapi.ActorState_ACTOR_STATE_RUNNING)
			if got := ate.EgressPolicy(atespace, actor) != nil; got != tt.allow {
				t.Errorf("egress policy created = %v, want %v", got, tt.allow)
			}
		})
	}
}

// TestFailedPolicyKeepsAnEarlierActor covers a retried launch whose policy
// fails after an earlier attempt already started the analysis.
func TestFailedPolicyKeepsAnEarlierActor(t *testing.T) {
	ate := atefake.New(testWorker())
	op := newTestOperator(t, ate)
	spec := testSpec("egress-retry")
	if code, body := request(t, op.e, http.MethodPost, "/analyses", spec); code != http.StatusCreated {
		t.Fatalf("first launch status %d; body %s", code, body)
	}
	waitForState(t, ate, spec, ateapi.ActorState_ACTOR_STATE_RUNNING)

	ate.FailEgressPolicies(status.Error(codes.Unavailable, "ateapi is down"))
	t.Cleanup(func() { ate.FailEgressPolicies(nil) })
	spec.AllowHTTPEgress = true
	if code, body := request(t, op.e, http.MethodPost, "/analyses", spec); code < http.StatusInternalServerError {
		t.Fatalf("retried launch status %d, want a 5xx; body %s", code, body)
	}
	if ate.Actor(naming.Atespace(spec.UserID), naming.Actor(string(spec.ExternalID))) == nil {
		t.Error("the failed retry deleted the actor the first launch created")
	}
}

func TestEgressPolicy(t *testing.T) {
	raw, err := protojson.Marshal(egressPolicy(&store.Record{Atespace: "u-1"}))
	if err != nil {
		t.Fatal(err)
	}
	// protojson varies its whitespace deliberately.
	var got bytes.Buffer
	if err := json.Compact(&got, raw); err != nil {
		t.Fatal(err)
	}
	want := `{"metadata":{"atespace":"u-1","name":"default"},"rules":[` +
		`{"http":{"hostnames":["*"],"ports":{"numbers":[80]}}},` +
		`{"tlsPassthrough":{"hostnames":["*"],"ports":{"numbers":[443]}}}]}`
	if got.String() != want {
		t.Errorf("policy =\n%s\nwant\n%s", got.String(), want)
	}
}
