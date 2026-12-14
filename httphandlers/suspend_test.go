package httphandlers

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/cyverse-de/app-exposer/apps"
	"github.com/cyverse-de/app-exposer/db"
	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
	"github.com/cyverse-de/app-exposer/operatorclient"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAdminSuspendResumeHandlers(t *testing.T) {
	tests := []struct {
		name          string
		action        string
		suspendable   bool
		operatorReply int
		wantStatus    int
		wantForwarded bool
	}{
		{"suspend on a suspend-capable operator", "suspend", true, http.StatusAccepted, http.StatusOK, true},
		{"resume on a suspend-capable operator", "resume", true, http.StatusAccepted, http.StatusOK, true},
		{"operator rejects an invalid state", "resume", true, http.StatusConflict, http.StatusConflict, true},
		{"operator without suspend", "suspend", false, http.StatusAccepted, http.StatusNotImplemented, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var forwarded atomic.Bool
			mux := http.NewServeMux()
			mux.HandleFunc("GET /v1/info", func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(opapi.Info{
					OperatorKind: opapi.OperatorKindSubstrate,
					Features:     opapi.Features{Suspend: tt.suspendable},
				})
			})
			mux.HandleFunc("POST /v1/analyses/{id}/"+tt.action, func(w http.ResponseWriter, _ *http.Request) {
				forwarded.Store(true)
				w.WriteHeader(tt.operatorReply)
			})
			srv := httptest.NewServer(mux)
			t.Cleanup(srv.Close)

			opID := uuid.New()
			sched := operatorclient.NewScheduler(nil)
			require.NoError(t, sched.Sync([]operatorclient.OperatorAdminSummary{
				{ID: opID, OperatorConfig: operatorclient.OperatorConfig{Name: "substrate", URL: srv.URL}},
			}))

			rawDB, mock, err := sqlmock.New()
			require.NoError(t, err)
			t.Cleanup(func() { _ = rawDB.Close() })
			sqlxDB := sqlx.NewDb(rawDB, "postgres")
			if tt.action == "resume" {
				mock.ExpectQuery("SELECT jobs.id").
					WillReturnRows(sqlmock.NewRows([]string{"id", "planned_end_date"}).AddRow("a-1", time.Now().Add(time.Hour)))
			}
			mock.ExpectQuery("SELECT operator_id").
				WillReturnRows(sqlmock.NewRows([]string{"operator_id"}).AddRow(opID.String()))

			h := &HTTPHandlers{apps: &apps.Apps{DB: sqlxDB}, db: db.New(sqlxDB, ""), scheduler: sched}
			e := echo.New()
			e.POST("/vice/admin/analyses/:analysis-id/suspend", h.AdminSuspendHandler)
			e.POST("/vice/admin/analyses/:analysis-id/resume", h.AdminResumeHandler)

			req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/vice/admin/analyses/a-1/%s", tt.action), nil)
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)

			assert.Equal(t, tt.wantStatus, rec.Code, rec.Body.String())
			assert.Equal(t, tt.wantForwarded, forwarded.Load())
			assert.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestResumeHandlerTimeLimit(t *testing.T) {
	limits := []struct {
		name          string
		plannedEnd    any
		paused        bool
		wantStatus    int
		wantForwarded bool
	}{
		{"within its time limit", time.Now().Add(time.Hour), false, http.StatusOK, true},
		{"past its time limit", time.Now().Add(-time.Minute), false, http.StatusConflict, false},
		{"no time limit", nil, false, http.StatusOK, true},
		// A paused limit's planned end date is stale until the resume moves it.
		{"paused past its old end date", time.Now().Add(-time.Hour), true, http.StatusOK, true},
	}
	// terrain resumes users' analyses through the admin route, so both need the check.
	routes := []struct {
		name  string
		route string
		path  string
		// byExternalID routes look up the analysis ID before routing to the operator.
		byExternalID bool
		handler      func(*HTTPHandlers) echo.HandlerFunc
	}{
		{"user route", "/vice/:id/resume", "/vice/ext-1/resume", true, func(h *HTTPHandlers) echo.HandlerFunc { return h.ResumeHandler }},
		{"admin route", "/vice/admin/analyses/:analysis-id/resume", "/vice/admin/analyses/a-1/resume", false, func(h *HTTPHandlers) echo.HandlerFunc { return h.AdminResumeHandler }},
	}
	for _, rt := range routes {
		for _, tt := range limits {
			t.Run(rt.name+"/"+tt.name, func(t *testing.T) {
				var forwarded atomic.Bool
				mux := http.NewServeMux()
				mux.HandleFunc("GET /v1/info", func(w http.ResponseWriter, _ *http.Request) {
					_ = json.NewEncoder(w).Encode(opapi.Info{OperatorKind: opapi.OperatorKindSubstrate, Features: opapi.Features{Suspend: true}})
				})
				mux.HandleFunc("POST /v1/analyses/{id}/resume", func(w http.ResponseWriter, _ *http.Request) {
					forwarded.Store(true)
					w.WriteHeader(http.StatusAccepted)
				})
				srv := httptest.NewServer(mux)
				t.Cleanup(srv.Close)

				opID := uuid.New()
				sched := operatorclient.NewScheduler(nil)
				require.NoError(t, sched.Sync([]operatorclient.OperatorAdminSummary{
					{ID: opID, OperatorConfig: operatorclient.OperatorConfig{Name: "substrate", URL: srv.URL}},
				}))

				rawDB, mock, err := sqlmock.New()
				require.NoError(t, err)
				t.Cleanup(func() { _ = rawDB.Close() })
				sqlxDB := sqlx.NewDb(rawDB, "postgres")
				mock.ExpectQuery("SELECT jobs.id").
					WillReturnRows(sqlmock.NewRows([]string{"id", "planned_end_date", "time_limit_paused"}).AddRow("a-1", tt.plannedEnd, tt.paused))
				if tt.wantForwarded {
					if rt.byExternalID {
						mock.ExpectQuery("SELECT j.id").
							WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("a-1"))
					}
					mock.ExpectQuery("SELECT operator_id").
						WillReturnRows(sqlmock.NewRows([]string{"operator_id"}).AddRow(opID.String()))
				}

				h := &HTTPHandlers{apps: &apps.Apps{DB: sqlxDB}, db: db.New(sqlxDB, ""), scheduler: sched}
				e := echo.New()
				e.POST(rt.route, rt.handler(h))

				rec := httptest.NewRecorder()
				e.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, rt.path, nil))

				assert.Equal(t, tt.wantStatus, rec.Code, rec.Body.String())
				assert.Equal(t, tt.wantForwarded, forwarded.Load())
				assert.NoError(t, mock.ExpectationsWereMet())
			})
		}
	}
}

func TestOperatorHTTPError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want int
	}{
		{"suspend unsupported", operatorclient.ErrSuspendNotSupported, http.StatusNotImplemented},
		{"operator client error keeps its status", &operatorclient.HTTPStatusError{StatusCode: http.StatusConflict}, http.StatusConflict},
		{"operator validation error keeps its status", &operatorclient.HTTPStatusError{StatusCode: http.StatusUnprocessableEntity}, http.StatusUnprocessableEntity},
		{"operator auth failure is a 502", &operatorclient.HTTPStatusError{StatusCode: http.StatusUnauthorized}, http.StatusBadGateway},
		{"operator forbidden is a 502", &operatorclient.HTTPStatusError{StatusCode: http.StatusForbidden}, http.StatusBadGateway},
		{"operator server error is a 502", &operatorclient.HTTPStatusError{StatusCode: http.StatusInternalServerError}, http.StatusBadGateway},
		{"network error is a 500", errors.New("connection refused"), http.StatusInternalServerError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var he *echo.HTTPError
			require.ErrorAs(t, operatorHTTPError(tt.err), &he)
			assert.Equal(t, tt.want, he.Code)
		})
	}
	assert.NoError(t, operatorHTTPError(nil))
}

func TestResumeIfSuspended(t *testing.T) {
	tests := []struct {
		name        string
		states      []opapi.AnalysisState
		wantResumed bool
	}{
		{"already suspended", []opapi.AnalysisState{opapi.StateSuspended}, true},
		{"suspend lands after the extension", []opapi.AnalysisState{opapi.StateRunning, opapi.StateSuspending, opapi.StateSuspended}, true},
		{"stopping", []opapi.AnalysisState{opapi.StateStopping}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var (
				calls   atomic.Int32
				resumed atomic.Bool
			)
			mux := http.NewServeMux()
			mux.HandleFunc("GET /v1/info", func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(opapi.Info{OperatorKind: opapi.OperatorKindSubstrate, Features: opapi.Features{Suspend: true}})
			})
			mux.HandleFunc("GET /v1/analyses/{id}", func(w http.ResponseWriter, r *http.Request) {
				i := min(int(calls.Add(1))-1, len(tt.states)-1)
				_ = json.NewEncoder(w).Encode(opapi.Analysis{AnalysisID: opapi.AnalysisID(r.PathValue("id")), State: tt.states[i]})
			})
			mux.HandleFunc("POST /v1/analyses/{id}/resume", func(w http.ResponseWriter, _ *http.Request) {
				resumed.Store(true)
				w.WriteHeader(http.StatusAccepted)
			})
			srv := httptest.NewServer(mux)
			t.Cleanup(srv.Close)

			opID := uuid.New()
			sched := operatorclient.NewScheduler(nil)
			require.NoError(t, sched.Sync([]operatorclient.OperatorAdminSummary{
				{ID: opID, OperatorConfig: operatorclient.OperatorConfig{Name: "substrate", URL: srv.URL}},
			}))
			rawDB, mock, err := sqlmock.New()
			require.NoError(t, err)
			t.Cleanup(func() { _ = rawDB.Close() })
			mock.ExpectQuery("SELECT operator_id").
				WillReturnRows(sqlmock.NewRows([]string{"operator_id"}).AddRow(opID.String()))

			h := &HTTPHandlers{apps: &apps.Apps{DB: sqlx.NewDb(rawDB, "postgres")}, scheduler: sched}
			h.resumeIfSuspended(t.Context(), "a-1")

			assert.Equal(t, tt.wantResumed, resumed.Load())
		})
	}
}
