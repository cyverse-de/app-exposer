package substrateop

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/cyverse-de/app-exposer/substrate-operator/store"
	"google.golang.org/protobuf/encoding/protojson"
)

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
