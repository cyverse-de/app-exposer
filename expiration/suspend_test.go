package expiration

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
	"github.com/cyverse-de/app-exposer/operatorclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDecideExpiry(t *testing.T) {
	now := time.Now()
	retention := 24 * time.Hour
	recently := now.Add(-time.Hour)
	longAgo := now.Add(-retention - time.Minute)

	tests := []struct {
		name       string
		state      opapi.AnalysisState
		plannedEnd *time.Time
		want       expiryAction
	}{
		{"running is suspended", opapi.StateRunning, &recently, actionSuspend},
		{"resuming is suspended again", opapi.StateResuming, &recently, actionSuspend},
		{"suspending waits", opapi.StateSuspending, &recently, actionWait},
		{"suspended within retention waits", opapi.StateSuspended, &recently, actionWait},
		{"suspended past retention terminates", opapi.StateSuspended, &longAgo, actionTerminate},
		{"resumed past retention terminates", opapi.StateResuming, &longAgo, actionTerminate},
		{"running past retention terminates", opapi.StateRunning, &longAgo, actionTerminate},
		{"suspending past retention terminates", opapi.StateSuspending, &longAgo, actionTerminate},
		{"no planned end terminates", opapi.StateSuspended, nil, actionTerminate},
		{"pending terminates", opapi.StatePending, &recently, actionTerminate},
		{"starting terminates", opapi.StateStarting, &recently, actionTerminate},
		{"stopping terminates", opapi.StateStopping, &recently, actionTerminate},
		{"completed terminates", opapi.StateCompleted, &recently, actionTerminate},
		{"failed terminates", opapi.StateFailed, &recently, actionTerminate},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// SuspendedAt is recent in every case: it must not affect retention.
			a := &opapi.Analysis{State: tt.state, SuspendedAt: &now}
			assert.Equal(t, tt.want, decideExpiry(a, tt.plannedEnd, retention, now))
		})
	}
}

func TestSuspendInstead(t *testing.T) {
	tests := []struct {
		name          string
		suspendable   bool
		state         opapi.AnalysisState
		suspendStatus int
		extended      bool
		want          bool
		wantSuspend   bool
	}{
		{"operator without suspend terminates", false, opapi.StateRunning, http.StatusAccepted, false, false, false},
		{"running analysis is suspended", true, opapi.StateRunning, http.StatusAccepted, false, true, true},
		{"suspended analysis within retention is left alone", true, opapi.StateSuspended, http.StatusAccepted, false, true, false},
		{"refused suspend terminates", true, opapi.StateRunning, http.StatusConflict, false, false, true},
		{"failed suspend retries", true, opapi.StateRunning, http.StatusBadGateway, false, true, true},
		{"limit extended since listing is left alone", true, opapi.StateRunning, http.StatusAccepted, true, true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var suspended atomic.Bool
			mux := http.NewServeMux()
			mux.HandleFunc("GET /v1/info", func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(opapi.Info{OperatorKind: opapi.OperatorKindSubstrate, Features: opapi.Features{Suspend: tt.suspendable}})
			})
			mux.HandleFunc("GET /v1/analyses/{id}", func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(opapi.Analysis{
					AnalysisID:  opapi.AnalysisID(r.PathValue("id")),
					State:       tt.state,
					SuspendedAt: timePtr(time.Now()),
				})
			})
			mux.HandleFunc("POST /v1/analyses/{id}/suspend", func(w http.ResponseWriter, _ *http.Request) {
				suspended.Store(true)
				w.WriteHeader(tt.suspendStatus)
			})
			srv := httptest.NewServer(mux)
			t.Cleanup(srv.Close)

			client, err := operatorclient.NewClient(operatorclient.OperatorAdminSummary{
				OperatorConfig: operatorclient.OperatorConfig{Name: "op", URL: srv.URL},
			}, nil)
			require.NoError(t, err)

			analysis := testAnalysis("analysis-1")
			analysis.PlannedEndDate = timePtr(time.Now().Add(-time.Minute))
			database := newFakeDB()
			current := analysis
			if tt.extended {
				current.PlannedEndDate = timePtr(time.Now().Add(time.Hour))
			}
			database.byExtID[analysis.ExternalID] = &current
			w := newTestWorker(database, &fakeNotifier{})

			assert.Equal(t, tt.want, w.suspendInstead(context.Background(), &analysis, client))
			assert.Equal(t, tt.wantSuspend, suspended.Load())
		})
	}
}
