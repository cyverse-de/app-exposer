package substrateop

import (
	"net/http"
	"testing"
	"time"

	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
	"github.com/cyverse-de/app-exposer/substrate-operator/atefake"
	"github.com/cyverse-de/app-exposer/substrate-operator/naming"
	ateapi "go.ate.dev/substrate/api/ateapi/v1"
)

func TestNoFileTransfers(t *testing.T) {
	ate := atefake.New(testWorker())
	op := newTestOperator(t, ate)
	spec := testSpec("exit-1")
	path := "/analyses/" + string(spec.AnalysisID)
	withInputs := testSpec("inputs-1")
	withInputs.Inputs = []opapi.InputSpec{{IRODSPath: "/iplant/home/ipcdev/in.txt", Type: "fileinput"}}
	vice := testSpec("vice-1")
	vice.Kind = ""
	noDigest := testSpec("no-digest-1")
	noDigest.Container.Digest = ""
	sensitive := testSpec("sensitive-1")
	sensitive.SensitiveEnvironment = map[string]string{"API_KEY": "sekrit"}

	steps := []struct {
		name   string
		method string
		path   string
		body   any
		want   int
	}{
		{"a launch with inputs is refused", http.MethodPost, "/analyses", withInputs, http.StatusUnprocessableEntity},
		{"a vice analysis is refused", http.MethodPost, "/analyses", vice, http.StatusUnprocessableEntity},
		{"an agent without a digest is refused", http.MethodPost, "/analyses", noDigest, http.StatusBadRequest},
		{"sensitive environment variables are refused", http.MethodPost, "/analyses", sensitive, http.StatusUnprocessableEntity},
		{"a launch without inputs", http.MethodPost, "/analyses", spec, http.StatusCreated},
		{"download-input-files", http.MethodPost, path + opapi.RouteDownloadInputFiles, nil, http.StatusNotImplemented},
		{"save-output-files", http.MethodPost, path + opapi.RouteSaveOutputFiles, nil, http.StatusNotImplemented},
		{"save-and-exit deletes", http.MethodPost, path + opapi.RouteSaveAndExit, nil, http.StatusAccepted},
		{"save-and-exit again", http.MethodPost, path + opapi.RouteSaveAndExit, nil, http.StatusAccepted},
		{"save-and-exit of an unknown analysis", http.MethodPost, "/analyses/unknown" + opapi.RouteSaveAndExit, nil, http.StatusAccepted},
	}
	for _, s := range steps {
		t.Run(s.name, func(t *testing.T) {
			if code, body := request(t, op.e, s.method, s.path, s.body); code != s.want {
				t.Fatalf("status %d, want %d; body %s", code, s.want, body)
			}
			if s.want == http.StatusCreated {
				waitForState(t, ate, spec, ateapi.ActorState_ACTOR_STATE_RUNNING)
			}
		})
	}
	// The delete runs in the background.
	deadline := time.Now().Add(5 * time.Second)
	for ate.Actor(naming.Atespace(spec.UserID), naming.Actor(string(spec.ExternalID))) != nil {
		if time.Now().After(deadline) {
			t.Fatal("save-and-exit left the actor behind")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if code, _ := request(t, op.e, http.MethodGet, path, nil); code != http.StatusNotFound {
		t.Errorf("GET after save-and-exit: status %d, want 404", code)
	}
}
