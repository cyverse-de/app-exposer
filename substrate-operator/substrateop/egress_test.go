package substrateop

import (
	"bytes"
	"encoding/json"
	"net/url"
	"testing"

	"github.com/cyverse-de/app-exposer/substrate-operator/store"
	"google.golang.org/protobuf/encoding/protojson"
)

func TestEgressPolicy(t *testing.T) {
	open := `{"http":{"hostnames":["*"],"ports":{"numbers":[80]}}},` +
		`{"tlsPassthrough":{"hostnames":["*"],"ports":{"numbers":[443]}}}`
	jwt := func(aud string) string {
		return `"effects":{"replaceHeaders":[{"header":"Authorization","prefix":"Bearer ","actorJwt":{"audiences":["` + aud + `"],"expirationSeconds":"3600"}}]}`
	}
	tests := []struct {
		name      string
		brokerURL string
		want      string
	}{
		{"no transfers", "", `{"metadata":{"atespace":"u-1","name":"default"},"rules":[` + open + `]}`},
		{"https broker", "https://vice-data.cyverse.run/v1",
			`{"metadata":{"atespace":"u-1","name":"default"},"rules":[` + open +
				`,{"https":{"hostnames":["vice-data.cyverse.run"],"ports":{"numbers":[443]},` + jwt("https://vice-data.cyverse.run") + `}}]}`},
		{"cleartext broker on its own port", "http://broker.ns.svc.cluster.local:8080",
			`{"metadata":{"atespace":"u-1","name":"default"},"rules":[` + open +
				`,{"http":{"hostnames":["broker.ns.svc.cluster.local"],"ports":{"numbers":[8080]},` + jwt("http://broker.ns.svc.cluster.local:8080") + `}}]}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := &Operator{}
			if tt.brokerURL != "" {
				u, err := url.Parse(tt.brokerURL)
				if err != nil {
					t.Fatal(err)
				}
				o.cfg.Transfers = &TransfersConfig{BrokerURL: u}
			}
			raw, err := protojson.Marshal(o.egressPolicy(&store.Record{Atespace: "u-1"}))
			if err != nil {
				t.Fatal(err)
			}
			// protojson varies its whitespace deliberately.
			var got bytes.Buffer
			if err := json.Compact(&got, raw); err != nil {
				t.Fatal(err)
			}
			if got.String() != tt.want {
				t.Errorf("policy =\n%s\nwant\n%s", got.String(), tt.want)
			}
		})
	}
}
