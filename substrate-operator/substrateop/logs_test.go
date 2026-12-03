package substrateop

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
	"github.com/cyverse-de/app-exposer/substrate-operator/atefake"
	"github.com/labstack/echo/v4"
	ateapi "go.ate.dev/substrate/api/ateapi/v1"
)

func TestActorLogLines(t *testing.T) {
	const workerLog = `{"labels":{"ate.actor.uid":"u1","ate.actor.container.name":"app"},"message":"one","time":"t1"}
{"labels":{"ate.actor.uid":"u1"},"message":"Actor restoring","time":"t2"}
not json
{"labels":{"ate.actor.uid":"u2","ate.actor.container.name":"app"},"message":"other actor","time":"t3"}
{"labels":{"ate.actor.uid":"u1","ate.actor.container.name":"_sandbox"},"message":"gvisor","time":"t4"}
{"labels":{"ate.actor.uid":"u1","ate.actor.container.name":"app"},"message":"two","time":"t5"}
{"labels":{"ate.actor.uid":"u1","ate.actor.container.name":"transfers"},"message":"uploaded","time":"t6"}
{"labels":{"ate.actor.uid":"u1","ate.actor.container.name":"app"},"message":"three","time":"t7"}`
	tests := []struct {
		name       string
		container  string
		tail       int
		timestamps bool
		want       []string
	}{
		{"app lines only", "app", 0, false, []string{"one", "two", "three"}},
		{"tail", "app", 2, false, []string{"two", "three"}},
		{"tail longer than the log", "app", 10, false, []string{"one", "two", "three"}},
		{"timestamps", "app", 1, true, []string{"t7 three"}},
		{"transfers", "transfers", 0, false, []string{"uploaded"}},
		{"no lines", "missing", 0, false, []string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// An oversize line in the middle is skipped, and the last line has no newline.
			huge := `{"labels":{"ate.actor.uid":"u1","ate.actor.container.name":"app"},"message":"` + strings.Repeat("x", maxLogLine) + "\"}\n"
			first, rest, _ := strings.Cut(workerLog, "\n")
			input := first + "\n" + huge + rest
			got, err := actorLogLines(strings.NewReader(input), "u1", tt.container, tt.tail, tt.timestamps)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Join(got, "|") != strings.Join(tt.want, "|") || got == nil {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestHandleLogsErrors(t *testing.T) {
	ate := atefake.New(testWorker())
	op := newTestOperator(t, ate)
	spec := testSpec("logs-1")
	request(t, op.e, http.MethodPost, "/analyses", spec)
	waitForState(t, ate, spec, ateapi.ActorState_ACTOR_STATE_RUNNING)
	request(t, op.e, http.MethodPost, "/analyses/"+string(spec.AnalysisID)+opapi.RouteSuspend, nil)
	logs := "/analyses/" + string(spec.AnalysisID) + opapi.RouteLogs

	tests := []struct {
		name  string
		query string
		want  int
	}{
		{"suspended analysis", "", http.StatusConflict},
		{"unknown component", "?component=proxy", http.StatusBadRequest},
		{"previous logs", "?previous=true", http.StatusBadRequest},
		{"bad tail", "?tail-lines=-1", http.StatusBadRequest},
		{"bad since", "?since=soon", http.StatusBadRequest},
		{"both time bounds", "?since=10&since-time=1700000000", http.StatusBadRequest},
		{"unknown analysis", "", http.StatusNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := logs
			if tt.want == http.StatusNotFound {
				path = "/analyses/missing" + opapi.RouteLogs
			}
			if code, body := request(t, op.e, http.MethodGet, path+tt.query, nil); code != tt.want {
				t.Errorf("status %d, want %d; body %s", code, tt.want, body)
			}
		})
	}
}

func TestParseLogQueryTail(t *testing.T) {
	tests := []struct {
		query string
		want  int
	}{
		{"", maxLogLines},
		{"?tail-lines=0", maxLogLines},
		{"?tail-lines=50", 50},
		{"?tail-lines=1000000", maxLogLines},
	}
	for _, tt := range tests {
		t.Run(tt.query, func(t *testing.T) {
			c := echo.New().NewContext(httptest.NewRequest(http.MethodGet, "/logs"+tt.query, nil), httptest.NewRecorder())
			q, err := parseLogQuery(c)
			if err != nil {
				t.Fatal(err)
			}
			if q.tail != tt.want {
				t.Errorf("tail %d, want %d", q.tail, tt.want)
			}
		})
	}
}
