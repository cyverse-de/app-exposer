package substrateop

import (
	"testing"
	"time"

	"github.com/cyverse-de/app-exposer/substrate-operator/atefake"
	"github.com/cyverse-de/app-exposer/substrate-operator/state"
	ateapi "go.ate.dev/substrate/api/ateapi/v1"
)

// fakeCPU reports the same CPU use for every analysis.
type fakeCPU struct {
	cores float64
	ok    bool
}

func (f fakeCPU) Cores(string, string, time.Time) (float64, bool) { return f.cores, f.ok }

func TestSuspendIdle(t *testing.T) {
	disabled := 0
	// Analyses get the test operator's default 1 core, so 5% is 0.05 cores.
	quiet, busy, unmeasured := &fakeCPU{0.01, true}, &fakeCPU{0.5, true}, &fakeCPU{0, false}
	tests := []struct {
		name          string
		leading       bool
		timeout       time.Duration
		specTimeout   *int
		recentTraffic bool
		cpu           *fakeCPU
		wantSuspended bool
	}{
		{"leader suspends an idle analysis", true, time.Nanosecond, nil, false, nil, true},
		{"follower leaves it alone", false, time.Nanosecond, nil, false, nil, false},
		{"recently resumed analysis keeps running", true, time.Hour, nil, false, nil, false},
		{"recent traffic keeps it running", true, 50 * time.Millisecond, nil, true, nil, false},
		{"spec timeout of 0 disables idle suspend", true, time.Nanosecond, &disabled, false, nil, false},
		{"no traffic and little CPU", true, time.Nanosecond, nil, false, quiet, true},
		{"no traffic but busy CPU keeps it running", true, time.Nanosecond, nil, false, busy, false},
		{"unmeasured CPU counts as busy", true, time.Nanosecond, nil, false, unmeasured, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ate := atefake.New(testWorker())
			op := newTestOperator(t, ate)
			op.cfg.DefaultIdleTimeout = tt.timeout
			if tt.cpu != nil {
				op.cfg.IdleCPUPercent, op.cpu = 5, *tt.cpu
			}
			if tt.leading {
				lead(t, op)
			}
			rec := pendingAnalysis(t, op, ate, "idle-1")
			rec.IdleTimeoutSeconds = tt.specTimeout
			if _, err := ate.ResumeActor(t.Context(), &ateapi.ResumeActorRequest{Actor: actorRef(rec)}); err != nil {
				t.Fatal(err)
			}
			if tt.recentTraffic {
				time.Sleep(2 * tt.timeout)
				op.activity.Touch(rec.AnalysisID)
			}
			entry := state.Entry{Record: *rec, Actor: ate.Actor(rec.Atespace, rec.Actor)}
			op.SuspendIdle(t.Context(), []state.Entry{entry})

			want := ateapi.ActorState_ACTOR_STATE_RUNNING
			if tt.wantSuspended {
				want = ateapi.ActorState_ACTOR_STATE_SUSPENDED
			}
			deadline := time.Now().Add(time.Second)
			for time.Now().Before(deadline) && ate.Actor(rec.Atespace, rec.Actor).GetStatus().GetState() != want {
				time.Sleep(5 * time.Millisecond)
			}
			// Give a wrong suspend time to land before checking for none.
			time.Sleep(20 * time.Millisecond)
			if got := ate.Actor(rec.Atespace, rec.Actor).GetStatus().GetState(); got != want {
				t.Errorf("actor state = %v, want %v", got, want)
			}
		})
	}
}
