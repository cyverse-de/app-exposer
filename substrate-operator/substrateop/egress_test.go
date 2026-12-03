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
	"google.golang.org/protobuf/encoding/protojson"
)

func TestEgressOnlyWhenAllowed(t *testing.T) {
	tests := []struct {
		name  string
		allow bool
	}{
		{"blocked by default", false},
		{"allowed by the spec", true},
	}
	ate := atefake.New(testWorker())
	op := newTestOperator(t, ate)
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := testSpec(opapi.AnalysisID("egress-" + string(rune('a'+i))))
			spec.AllowHTTPEgress = tt.allow
			if code, body := request(t, op.e, http.MethodPost, "/analyses", spec); code != http.StatusCreated {
				t.Fatalf("launch status %d; body %s", code, body)
			}
			waitForState(t, ate, spec, ateapi.ActorState_ACTOR_STATE_RUNNING)
			policy := ate.EgressPolicy(naming.Atespace(spec.UserID), naming.Actor(string(spec.ExternalID)))
			if got := policy != nil; got != tt.allow {
				t.Errorf("egress policy created = %v, want %v", got, tt.allow)
			}
		})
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
