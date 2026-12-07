package operatorclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
	"github.com/cyverse-de/app-exposer/reporting"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// v1Server is a fake v1 operator that records the requests it receives.
type v1Server struct {
	server *httptest.Server
	mu     sync.Mutex
	hits   []string // "METHOD path?query"
	// refuseLaunch makes POST /v1/analyses answer 422, as an operator does
	// for a spec it can't run.
	refuseLaunch bool
}

func (s *v1Server) record(r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	hit := r.Method + " " + r.URL.Path
	if r.URL.RawQuery != "" {
		hit += "?" + r.URL.RawQuery
	}
	s.hits = append(s.hits, hit)
}

func (s *v1Server) requests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.hits...)
}

// newV1Server serves a v1 operator advertising info, with one analysis "a-1".
// It also serves the legacy listing, as vice-operator does.
func newV1Server(t *testing.T, info opapi.Info) *v1Server {
	t.Helper()
	s := &v1Server{}
	writeJSON := func(w http.ResponseWriter, status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	analysis := opapi.Analysis{AnalysisID: "a-1", ExternalID: "e-1", Username: "alice", State: opapi.StateSuspended}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/info", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, info) })
	mux.HandleFunc("GET /v1/capacity", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, 200, opapi.Capacity{MaxAnalyses: 10, AvailableSlots: 5})
	})
	mux.HandleFunc("POST /v1/analyses", func(w http.ResponseWriter, _ *http.Request) {
		s.mu.Lock()
		refuse := s.refuseLaunch
		s.mu.Unlock()
		if refuse {
			writeJSON(w, http.StatusUnprocessableEntity, opapi.ErrorResponse{Message: "this operator does not support analysis kind vice"})
			return
		}
		writeJSON(w, 201, analysis)
	})
	mux.HandleFunc("GET /v1/analyses", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, 200, opapi.AnalysisList{Analyses: []opapi.Analysis{analysis}})
	})
	mux.HandleFunc("GET /v1/analyses/{id}", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("id") != "a-1" {
			writeJSON(w, 404, opapi.ErrorResponse{Message: "not found"})
			return
		}
		writeJSON(w, 200, analysis)
	})
	mux.HandleFunc("DELETE /v1/analyses/{id}", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })
	mux.HandleFunc("POST /v1/analyses/{id}/{action}", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(202) })
	mux.HandleFunc("GET /v1/analyses/{id}/sessions", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, 200, opapi.ActiveSessionsResponse{})
	})
	mux.HandleFunc("GET /v1/analyses/{id}/instances", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, 200, opapi.InstanceList{Instances: []opapi.Instance{{Name: "i-1", State: "Running", Ready: true}}})
	})
	mux.HandleFunc("GET /v1/analyses/{id}/logs", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, 200, opapi.LogsResponse{Lines: []string{"hello"}})
	})
	mux.HandleFunc("GET /analyses/{id}/logs", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, 200, reporting.VICELogEntry{Lines: []string{"init"}})
	})
	mux.HandleFunc("POST /analyses", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(201) })
	mux.HandleFunc("GET /analyses", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, 200, reporting.NewResourceInfo())
	})

	s.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.record(r)
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(s.server.Close)
	return s
}

func viceInfo(f opapi.Features) opapi.Info {
	return opapi.Info{APIVersion: opapi.APIVersion, OperatorKind: opapi.OperatorKindVICE, SpecVersions: []int{opapi.CurrentSpecVersion}, Features: f}
}

func substrateInfo() opapi.Info {
	return opapi.Info{
		APIVersion: opapi.APIVersion, OperatorKind: opapi.OperatorKindSubstrate,
		SpecVersions: []int{opapi.CurrentSpecVersion},
		Features:     opapi.Features{Suspend: true, FileTransfers: true},
	}
}

func TestClientV1Routes(t *testing.T) {
	tests := []struct {
		name     string
		info     opapi.Info
		invoke   func(context.Context, *Client) (any, error)
		want     any
		wantErr  error
		wantHits []string // requests after the /v1/info probe
	}{
		{
			name:     "HasAnalysis found",
			info:     substrateInfo(),
			invoke:   func(ctx context.Context, c *Client) (any, error) { return c.HasAnalysis(ctx, "a-1") },
			want:     true,
			wantHits: []string{"GET /v1/analyses/a-1"},
		},
		{
			name:     "HasAnalysis missing",
			info:     substrateInfo(),
			invoke:   func(ctx context.Context, c *Client) (any, error) { return c.HasAnalysis(ctx, "nope") },
			want:     false,
			wantHits: []string{"GET /v1/analyses/nope"},
		},
		{
			name: "ActiveSessions uses sessions route",
			info: substrateInfo(),
			invoke: func(ctx context.Context, c *Client) (any, error) {
				_, err := c.ActiveSessions(ctx, "a-1")
				return nil, err
			},
			wantHits: []string{"GET /v1/analyses/a-1/sessions"},
		},
		{
			name:     "Pods built from instances",
			info:     substrateInfo(),
			invoke:   func(ctx context.Context, c *Client) (any, error) { return c.Pods(ctx, "a-1") },
			want:     []StatusPod{{Name: "i-1", Phase: "Running", Ready: true}},
			wantHits: []string{"GET /v1/analyses/a-1/instances"},
		},
		{
			name: "Logs translates container to component",
			info: substrateInfo(),
			invoke: func(ctx context.Context, c *Client) (any, error) {
				_, err := c.Logs(ctx, "a-1", url.Values{"container": {"vice-proxy"}, "tail-lines": {"5"}})
				return nil, err
			},
			wantHits: []string{"GET /v1/analyses/a-1/logs?component=proxy&tail-lines=5"},
		},
		{
			name:     "Suspend when supported",
			info:     substrateInfo(),
			invoke:   func(ctx context.Context, c *Client) (any, error) { return nil, c.Suspend(ctx, "a-1") },
			wantHits: []string{"POST /v1/analyses/a-1/suspend"},
		},
		{
			name:    "Resume refused without the feature",
			info:    viceInfo(opapi.Features{FileTransfers: true}),
			invoke:  func(ctx context.Context, c *Client) (any, error) { return nil, c.Resume(ctx, "a-1") },
			wantErr: ErrSuspendNotSupported,
		},
		{
			name:     "Exit deletes under v1",
			info:     substrateInfo(),
			invoke:   func(ctx context.Context, c *Client) (any, error) { return nil, c.Exit(ctx, "a-1") },
			wantHits: []string{"DELETE /v1/analyses/a-1"},
		},
		{
			name:     "SaveAndExit posts under v1",
			info:     substrateInfo(),
			invoke:   func(ctx context.Context, c *Client) (any, error) { return nil, c.SaveAndExit(ctx, "a-1") },
			wantHits: []string{"POST /v1/analyses/a-1/save-and-exit"},
		},
		{
			name: "Listing on vice-operator keeps the native k8s listing",
			info: viceInfo(opapi.Features{FileTransfers: true}),
			invoke: func(ctx context.Context, c *Client) (any, error) {
				_, err := c.Listing(ctx, url.Values{"username": {"alice"}})
				return nil, err
			},
			wantHits: []string{"GET /analyses?username=alice"},
		},
		{
			name: "Listing on substrate-operator is synthesized",
			info: substrateInfo(),
			invoke: func(ctx context.Context, c *Client) (any, error) {
				info, err := c.Listing(ctx, url.Values{"username": {"alice"}})
				if err != nil {
					return nil, err
				}
				return []string{info.Deployments[0].Username, info.Pods[0].Phase}, nil
			},
			want:     []string{"alice", "Running"},
			wantHits: []string{"GET /v1/analyses?username=alice"},
		},
		{
			name: "Listing filters app-name client-side",
			info: substrateInfo(),
			invoke: func(ctx context.Context, c *Client) (any, error) {
				info, err := c.Listing(ctx, url.Values{"app-name": {"JupyterLab"}})
				if err != nil {
					return nil, err
				}
				return len(info.Deployments), nil
			},
			want:     0,
			wantHits: []string{"GET /v1/analyses"},
		},
		{
			name: "Listing with an unknown filter matches nothing",
			info: substrateInfo(),
			invoke: func(ctx context.Context, c *Client) (any, error) {
				info, err := c.Listing(ctx, url.Values{"usrname": {"alice"}})
				if err != nil {
					return nil, err
				}
				return len(info.Deployments), nil
			},
			want: 0,
		},
		{
			name: "Logs for an init container use vice-operator's unversioned route",
			info: viceInfo(opapi.Features{FileTransfers: true}),
			invoke: func(ctx context.Context, c *Client) (any, error) {
				_, err := c.Logs(ctx, "a-1", url.Values{"container": {"input-files-init"}})
				return nil, err
			},
			wantHits: []string{"GET /analyses/a-1/logs?container=input-files-init"},
		},
		{
			name: "Logs for an unknown container on substrate-operator are a 400",
			info: substrateInfo(),
			invoke: func(ctx context.Context, c *Client) (any, error) {
				_, err := c.Logs(ctx, "a-1", url.Values{"container": {"input-files-init"}})
				var se *HTTPStatusError
				if errors.As(err, &se) {
					return se.StatusCode, nil
				}
				return nil, err
			},
			want: http.StatusBadRequest,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := newV1Server(t, tt.info)
			client, err := NewClient(OperatorAdminSummary{OperatorConfig: OperatorConfig{Name: "v1-op", URL: srv.server.URL}}, nil)
			require.NoError(t, err)

			got, err := tt.invoke(context.Background(), client)
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}
			if tt.want != nil {
				assert.Equal(t, tt.want, got)
			}
			hits := srv.requests()
			require.NotEmpty(t, hits)
			assert.Equal(t, "GET /v1/info", hits[0], "the client should probe the API version first")
			assert.ElementsMatch(t, tt.wantHits, hits[1:])
		})
	}
}

func TestClientInfoCachesLegacyAndRetriesErrors(t *testing.T) {
	var mu sync.Mutex
	probes, status := 0, http.StatusBadGateway
	client, _ := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		probes++
		w.WriteHeader(status)
	}))

	_, err := client.Info(context.Background())
	require.Error(t, err, "a 502 probe is an error, not a legacy operator")

	mu.Lock()
	status = http.StatusNotFound
	mu.Unlock()
	for range 2 {
		info, err := client.Info(context.Background())
		require.NoError(t, err)
		assert.Nil(t, info, "404 means legacy")
	}
	assert.Equal(t, 2, probes, "the failed probe is retried; the legacy answer is cached")
}

func TestSchedulerV1FeatureGating(t *testing.T) {
	gpuSpec := func() *VICESpec {
		s := launchSpec()
		s.GPU = &GPUSpec{Count: 1}
		return s
	}
	agentSpec := func(mutate func(*VICESpec)) *VICESpec {
		s := launchSpec()
		s.Kind = opapi.AnalysisKindAgent
		s.Container.Digest = testDigest
		s.Container.WorkingDir = "/home/agent"
		mutate(s)
		return s
	}
	agentInfo := substrateInfo()
	agentInfo.Features.AnalysisKinds = []opapi.AnalysisKind{opapi.AnalysisKindAgent}
	sensitiveSpec := func() *VICESpec {
		s := launchSpec()
		s.SensitiveEnvironment = map[string]string{"API_KEY": "sekrit"}
		return s
	}
	specLaunchDisabled := func() *opapi.Info {
		i := viceInfo(opapi.Features{FileTransfers: true, SensitiveEnvironment: true})
		i.SpecVersions = nil
		return &i
	}
	tests := []struct {
		name        string
		infos       []*opapi.Info // nil entry = legacy operator
		spec        *VICESpec
		wantName    string
		wantBundle  bool
		wantErr     error
		wantErrText string
	}{
		{
			name:     "an agent skips vice and legacy operators",
			infos:    []*opapi.Info{new(viceInfo(opapi.Features{FileTransfers: true})), nil, &agentInfo},
			spec:     agentSpec(func(*VICESpec) {}),
			wantName: "op-2",
		},
		{
			name:    "an agent with no operator that runs agents",
			infos:   []*opapi.Info{new(viceInfo(opapi.Features{FileTransfers: true})), nil},
			spec:    agentSpec(func(*VICESpec) {}),
			wantErr: ErrNoCapableOperator,
		},
		{
			name:    "a vice analysis skips an agent-only operator",
			infos:   []*opapi.Info{&agentInfo},
			spec:    launchSpec(),
			wantErr: ErrNoCapableOperator,
		},
		{
			name:        "an agent without a digest is refused before any operator",
			infos:       []*opapi.Info{&agentInfo},
			spec:        agentSpec(func(s *VICESpec) { s.Container.Digest = "" }),
			wantErrText: "container.digest",
		},
		{
			name:        "an agent whose working directory is /",
			infos:       []*opapi.Info{&agentInfo},
			spec:        agentSpec(func(s *VICESpec) { s.Container.WorkingDir = "/" }),
			wantErrText: "container.workingDir",
		},
		{
			name:     "gpu analysis skips a v1 operator without gpu",
			infos:    []*opapi.Info{new(substrateInfo()), nil},
			spec:     gpuSpec(),
			wantName: "op-1",
		},
		{
			name:    "gpu analysis with only non-gpu v1 operators",
			infos:   []*opapi.Info{new(substrateInfo())},
			spec:    gpuSpec(),
			wantErr: ErrNoCapableOperator,
		},
		{
			name:     "gpu analysis lands on a gpu-capable v1 operator",
			infos:    []*opapi.Info{new(viceInfo(opapi.Features{GPU: true, FileTransfers: true}))},
			spec:     gpuSpec(),
			wantName: "op-0",
		},
		{
			name: "vice-operator with spec launch disabled gets a legacy bundle",
			infos: []*opapi.Info{func() *opapi.Info {
				i := viceInfo(opapi.Features{FileTransfers: true})
				i.SpecVersions = nil
				return &i
			}()},
			spec:       launchSpec(),
			wantName:   "op-0",
			wantBundle: true,
		},
		{
			name:     "sensitive environment skips a v1 operator without the feature",
			infos:    []*opapi.Info{new(viceInfo(opapi.Features{FileTransfers: true})), new(viceInfo(opapi.Features{FileTransfers: true, SensitiveEnvironment: true}))},
			spec:     sensitiveSpec(),
			wantName: "op-1",
		},
		{
			name:    "sensitive environment never falls back to a legacy bundle",
			infos:   []*opapi.Info{specLaunchDisabled()},
			spec:    sensitiveSpec(),
			wantErr: ErrNoCapableOperator,
		},
		{
			name: "unsupported spec version",
			infos: []*opapi.Info{func() *opapi.Info {
				i := substrateInfo()
				i.SpecVersions = []int{99}
				return &i
			}()},
			spec:    launchSpec(),
			wantErr: ErrNoCapableOperator,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			configs := make([]OperatorConfig, 0, len(tt.infos))
			for i, info := range tt.infos {
				var u string
				if info == nil {
					srv := newSpecRoutingServer(5, CurrentVICESpecVersion)
					t.Cleanup(srv.server.Close)
					u = srv.server.URL
				} else {
					u = newV1Server(t, *info).server.URL
				}
				configs = append(configs, OperatorConfig{Name: "op-" + string(rune('0'+i)), URL: u})
			}
			scheduler := schedulerWithConfigs(t, configs)

			var bundleBuilt bool
			_, name, err := scheduler.LaunchAnalysisSpec(context.Background(), tt.spec, func() (*AnalysisBundle, error) {
				bundleBuilt = true
				return &AnalysisBundle{AnalysisID: tt.spec.AnalysisID}, nil
			})
			assert.Equal(t, tt.wantBundle, bundleBuilt, "legacy bundle built")
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				return
			}
			if tt.wantErrText != "" {
				require.ErrorContains(t, err, tt.wantErrText)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantName, name)
		})
	}
}

// TestSchedulerSkipsAnOperatorThatRefusesTheSpec covers an operator whose
// cached info is stale, e.g. upgraded since the scheduler read it.
func TestSchedulerSkipsAnOperatorThatRefusesTheSpec(t *testing.T) {
	stale := newV1Server(t, substrateInfo())
	stale.mu.Lock()
	stale.refuseLaunch = true
	stale.mu.Unlock()
	ok := newV1Server(t, viceInfo(opapi.Features{FileTransfers: true}))
	scheduler := schedulerWithConfigs(t, []OperatorConfig{{Name: "stale", URL: stale.server.URL}, {Name: "vice", URL: ok.server.URL}})

	_, name, err := scheduler.LaunchAnalysisSpec(context.Background(), launchSpec(), func() (*AnalysisBundle, error) {
		return nil, fmt.Errorf("no legacy bundle expected")
	})
	require.NoError(t, err)
	assert.Equal(t, "vice", name)
	infoReads := func() int {
		n := 0
		for _, hit := range stale.requests() {
			if hit == "GET /v1/info" {
				n++
			}
		}
		return n
	}
	before := infoReads()
	_, _, err = scheduler.LaunchAnalysisSpec(context.Background(), launchSpec(), func() (*AnalysisBundle, error) {
		return nil, fmt.Errorf("no legacy bundle expected")
	})
	require.NoError(t, err)
	assert.Equal(t, before+1, infoReads(), "a refusal should make the scheduler read the operator's info again")

	// With nowhere else to go, the refusal is reported as a capability gap.
	only := schedulerWithConfigs(t, []OperatorConfig{{Name: "stale", URL: stale.server.URL}})
	_, _, err = only.LaunchAnalysisSpec(context.Background(), launchSpec(), func() (*AnalysisBundle, error) {
		return nil, fmt.Errorf("no legacy bundle expected")
	})
	require.ErrorIs(t, err, ErrNoCapableOperator)
}

func TestAnalysesFromResourceInfo(t *testing.T) {
	older := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	newer := older.Add(time.Minute)
	meta := func(id AnalysisID, created time.Time) reporting.MetaInfo {
		return reporting.MetaInfo{AnalysisID: id, ExternalID: ExternalID("e-" + id), UserID: "u", CreationTimestamp: created.Format(k8sTimeLayout)}
	}
	info := &reporting.ResourceInfo{
		Deployments: []reporting.DeploymentInfo{{MetaInfo: meta("a-1", older)}, {MetaInfo: meta("a-2", older)}},
		Pods: []reporting.PodInfo{
			{MetaInfo: meta("a-1", older), Phase: "Failed", Message: "old pod"},
			{MetaInfo: meta("a-1", newer), Phase: "Running"},
		},
	}

	got := analysesFromResourceInfo(info)
	require.Len(t, got, 2)
	assert.Equal(t, opapi.StateRunning, got[0].State, "the newest pod decides the state")
	assert.True(t, got[0].Ready)
	assert.Equal(t, older, got[0].CreatedAt)
	assert.Equal(t, opapi.StatePending, got[1].State, "no pod yet means pending")
	assert.NotEmpty(t, got[1].Subdomain)
}

func TestPodPhaseFromState(t *testing.T) {
	want := map[opapi.AnalysisState]string{
		opapi.StatePending:    "Pending",
		opapi.StateStarting:   "Pending",
		opapi.StateRunning:    "Running",
		opapi.StateSuspending: "Running",
		opapi.StateSuspended:  "Running",
		opapi.StateResuming:   "Running",
		opapi.StateStopping:   "Running",
		opapi.StateCompleted:  "Succeeded",
		opapi.StateFailed:     "Failed",
	}
	require.Len(t, want, len(opapi.AnalysisStates))
	for state, phase := range want {
		assert.Equal(t, phase, podPhaseFromState(state), string(state))
	}
}
