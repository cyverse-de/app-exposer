package substrateop

import (
	"net/http"
	"strings"
	"testing"

	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
	"github.com/cyverse-de/app-exposer/substrate-operator/atefake"
	"github.com/cyverse-de/app-exposer/substrate-operator/naming"
	ateapi "go.ate.dev/substrate/api/ateapi/v1"
)

// TestRetriedLaunchKeepsItsImage covers a launch retried after its first
// attempt created the template: templates are immutable, so only a retry
// with the same image may go ahead.
func TestRetriedLaunchKeepsItsImage(t *testing.T) {
	tests := []struct {
		name       string
		firstImage string
		wantStatus int
	}{
		{"same image", "quay.io/jupyter/base-notebook@" + testDigest, http.StatusCreated},
		{"different image", "quay.io/jupyter/base-notebook@sha256:" + strings.Repeat("1", 64), http.StatusConflict},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ate := atefake.New(testWorker())
			op := newTestOperator(t, ate)
			spec := testSpec(opapi.AnalysisID("retry-" + string(rune('a'+i))))
			rec, err := op.launchRecord(t.Context(), &spec)
			if err != nil {
				t.Fatal(err)
			}
			tmpl := op.actorTemplate(&spec, rec)
			tmpl.GetContainers()[0].Image = tt.firstImage
			if err := ignoreExists(ate.CreateAtespace(t.Context(), &ateapi.CreateAtespaceRequest{Atespace: &ateapi.Atespace{Metadata: &ateapi.ResourceMetadata{Name: rec.Atespace}}})); err != nil {
				t.Fatal(err)
			}
			if _, err := ate.CreateActorTemplate(t.Context(), &ateapi.CreateActorTemplateRequest{ActorTemplate: tmpl}); err != nil {
				t.Fatal(err)
			}

			code, body := request(t, op.e, http.MethodPost, "/analyses", spec)
			if code != tt.wantStatus {
				t.Fatalf("launch status %d, want %d; body %s", code, tt.wantStatus, body)
			}
			if got := ate.Template(rec.Atespace, naming.Template(string(spec.ExternalID))).GetContainers()[0].GetImage(); got != tt.firstImage {
				t.Errorf("template image = %q, want the first attempt's", got)
			}
		})
	}
}
