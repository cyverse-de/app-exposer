package expiration

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cyverse-de/app-exposer/db"
	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
	"github.com/cyverse-de/app-exposer/operatorclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDecideExpiry(t *testing.T) {
	now := time.Now()
	retention := 24 * time.Hour
	recently := now.Add(-time.Minute)
	pastGrace := now.Add(-suspendGracePeriod - time.Minute)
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
		{"running past the suspend grace terminates", opapi.StateRunning, &pastGrace, actionTerminate},
		{"resuming past the suspend grace terminates", opapi.StateResuming, &pastGrace, actionTerminate},
		{"suspended past the suspend grace waits", opapi.StateSuspended, &pastGrace, actionWait},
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
		holdable      bool
		state         opapi.AnalysisState
		holdStatus    int
		suspendStatus int
		extended      bool
		want          bool
		wantHold      bool
		wantSuspend   bool
	}{
		{"operator without suspend terminates", false, false, opapi.StateRunning, http.StatusNoContent, http.StatusAccepted, false, false, false, false},
		{"running analysis is held, then suspended", true, true, opapi.StateRunning, http.StatusNoContent, http.StatusAccepted, false, true, true, true},
		{"operator without holds still suspends", true, false, opapi.StateRunning, http.StatusNoContent, http.StatusAccepted, false, true, false, true},
		{"refused hold still suspends", true, true, opapi.StateRunning, http.StatusNotFound, http.StatusAccepted, false, true, true, true},
		{"failed hold retries without suspending", true, true, opapi.StateRunning, http.StatusBadGateway, http.StatusAccepted, false, true, true, false},
		{"suspended analysis within retention is left alone", true, true, opapi.StateSuspended, http.StatusNoContent, http.StatusAccepted, false, true, false, false},
		{"refused suspend terminates", true, true, opapi.StateRunning, http.StatusNoContent, http.StatusConflict, false, false, true, true},
		{"failed suspend retries", true, true, opapi.StateRunning, http.StatusNoContent, http.StatusBadGateway, false, true, true, true},
		{"limit extended since listing is left alone", true, true, opapi.StateRunning, http.StatusNoContent, http.StatusAccepted, true, true, false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var suspended, held, suspendedBeforeHold atomic.Bool
			mux := http.NewServeMux()
			mux.HandleFunc("GET /v1/info", func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(opapi.Info{
					OperatorKind: opapi.OperatorKindSubstrate,
					Features:     opapi.Features{Suspend: tt.suspendable, ResumeHold: tt.holdable},
				})
			})
			mux.HandleFunc("PUT /v1/analyses/{id}/resume-hold", func(w http.ResponseWriter, _ *http.Request) {
				held.Store(true)
				suspendedBeforeHold.Store(suspended.Load())
				w.WriteHeader(tt.holdStatus)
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
			assert.Equal(t, tt.wantHold, held.Load())
			assert.Equal(t, tt.wantSuspend, suspended.Load())
			assert.False(t, suspendedBeforeHold.Load(), "the hold must be placed before the suspend")
		})
	}
}

func TestTerminateSuspended(t *testing.T) {
	tests := []struct {
		name         string
		paused       bool
		present      bool
		wantExit     bool
		wantNotified bool
		wantComplete bool
	}{
		{"suspended at its limit is ended with a notice", false, true, true, true, false},
		{"suspended with time left is ended without a notice", true, true, true, false, false},
		{"gone from the cluster is marked Completed", false, false, false, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var exited atomic.Bool
			mux := http.NewServeMux()
			mux.HandleFunc("GET /v1/info", func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(opapi.Info{OperatorKind: opapi.OperatorKindSubstrate, Features: opapi.Features{Suspend: true}})
			})
			mux.HandleFunc("GET /v1/analyses/{id}", func(w http.ResponseWriter, r *http.Request) {
				if !tt.present {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				_ = json.NewEncoder(w).Encode(opapi.Analysis{
					AnalysisID: opapi.AnalysisID(r.PathValue("id")),
					State:      opapi.StateSuspended,
				})
			})
			mux.HandleFunc("POST /v1/analyses/{id}/save-and-exit", func(w http.ResponseWriter, _ *http.Request) {
				exited.Store(true)
				w.WriteHeader(http.StatusAccepted)
			})
			srv := httptest.NewServer(mux)
			t.Cleanup(srv.Close)

			scheduler := operatorclient.NewScheduler(nil)
			require.NoError(t, scheduler.Sync([]operatorclient.OperatorAdminSummary{
				{OperatorConfig: operatorclient.OperatorConfig{Name: "op", URL: srv.URL}},
			}))

			analysis := testAnalysis("analysis-1")
			analysis.Status = "Suspended"
			analysis.TimeLimitPaused = tt.paused
			database := newFakeDB()
			database.suspended = []db.Analysis{analysis}
			status := &fakeStatusPublisher{}
			w := New(database, &fakeNotifier{}, scheduler, status, Init{})

			terminated := w.terminateSuspended(context.Background())

			assert.Equal(t, tt.wantExit, exited.Load())
			assert.Equal(t, tt.wantNotified, len(terminated) == 1)
			assert.Equal(t, tt.wantComplete, len(status.succeeded) == 1)
		})
	}
}

func TestHoldSuspendedAtLimit(t *testing.T) {
	tests := []struct {
		name      string
		operators bool
		present   bool
		holdable  bool
		wantDone  bool
		wantHold  bool
	}{
		{"held on its operator", true, true, true, true, true},
		// The operator may not be upgraded yet.
		{"operator without holds is retried", true, true, false, false, false},
		{"gone from every cluster is skipped", true, false, true, true, false},
		// app-exposer's first sweep can run before the reconciler registers operators.
		{"no operators yet waits for the next sweep", false, true, true, false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var held atomic.Bool
			mux := http.NewServeMux()
			mux.HandleFunc("GET /v1/info", func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(opapi.Info{
					OperatorKind: opapi.OperatorKindSubstrate,
					Features:     opapi.Features{Suspend: true, ResumeHold: tt.holdable},
				})
			})
			mux.HandleFunc("GET /v1/analyses/{id}", func(w http.ResponseWriter, r *http.Request) {
				if !tt.present {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				_ = json.NewEncoder(w).Encode(opapi.Analysis{AnalysisID: opapi.AnalysisID(r.PathValue("id")), State: opapi.StateSuspended})
			})
			mux.HandleFunc("PUT /v1/analyses/{id}/resume-hold", func(w http.ResponseWriter, _ *http.Request) {
				held.Store(true)
				w.WriteHeader(http.StatusNoContent)
			})
			srv := httptest.NewServer(mux)
			t.Cleanup(srv.Close)

			scheduler := operatorclient.NewScheduler(nil)
			if tt.operators {
				require.NoError(t, scheduler.Sync([]operatorclient.OperatorAdminSummary{
					{OperatorConfig: operatorclient.OperatorConfig{Name: "op", URL: srv.URL}},
				}))
			}
			database := newFakeDB()
			database.atLimit = []db.Analysis{testAnalysis("analysis-1")}
			w := New(database, &fakeNotifier{}, scheduler, &fakeStatusPublisher{}, Init{})

			assert.Equal(t, tt.wantDone, w.holdSuspendedAtLimit(context.Background()))
			assert.Equal(t, tt.wantHold, held.Load())
		})
	}
}
