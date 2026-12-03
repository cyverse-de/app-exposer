package substrateop

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
	"github.com/cyverse-de/app-exposer/substrate-operator/atefake"
	"github.com/cyverse-de/app-exposer/substrate-operator/naming"
	ateapi "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/protobuf/proto"
)

// TestRetriedLaunchKeepsItsTemplate covers a launch retried after its first
// attempt created the template: templates are immutable, so only a retry
// that would build the same template may go ahead.
func TestRetriedLaunchKeepsItsTemplate(t *testing.T) {
	tests := []struct {
		name       string
		firstTry   func(*ateapi.ActorTemplate)
		wantStatus int
	}{
		{"same template", func(*ateapi.ActorTemplate) {}, http.StatusCreated},
		{"different image", func(tmpl *ateapi.ActorTemplate) {
			tmpl.GetContainers()[0].Image = "quay.io/jupyter/base-notebook@sha256:" + strings.Repeat("1", 64)
		}, http.StatusBadRequest},
		{"different arguments", func(tmpl *ateapi.ActorTemplate) {
			tmpl.GetContainers()[0].Args = []string{"--other"}
		}, http.StatusBadRequest},
		{"different memory", func(tmpl *ateapi.ActorTemplate) {
			tmpl.GetResources().GetLimits().MemoryBytes *= 2
		}, http.StatusBadRequest},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ate := atefake.New(testWorker())
			op := newTestOperator(t, ate)
			spec := testSpec(opapi.AnalysisID(fmt.Sprintf("retry-%d", i)))
			rec, err := op.launchRecord(t.Context(), &spec)
			if err != nil {
				t.Fatal(err)
			}
			first := op.actorTemplate(&spec, rec)
			tt.firstTry(first)
			if err := ignoreExists(ate.CreateAtespace(t.Context(), &ateapi.CreateAtespaceRequest{Atespace: &ateapi.Atespace{Metadata: &ateapi.ResourceMetadata{Name: rec.Atespace}}})); err != nil {
				t.Fatal(err)
			}
			if _, err := ate.CreateActorTemplate(t.Context(), &ateapi.CreateActorTemplateRequest{ActorTemplate: first}); err != nil {
				t.Fatal(err)
			}

			code, body := request(t, op.e, http.MethodPost, "/analyses", spec)
			if code != tt.wantStatus {
				t.Fatalf("launch status %d, want %d; body %s", code, tt.wantStatus, body)
			}
			if got := ate.Template(rec.Atespace, naming.Template(string(spec.ExternalID))); !proto.Equal(got, first) {
				t.Error("the retry changed the first attempt's template")
			}
		})
	}
}
