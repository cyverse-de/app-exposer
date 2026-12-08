package state

import (
	"testing"

	"github.com/cyverse-de/app-exposer/constants"
	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
	"github.com/cyverse-de/messaging/v12"
	ateapi "go.ate.dev/substrate/api/ateapi/v1"
)

func TestAnalysisState(t *testing.T) {
	snap := []*ateapi.Snapshot{{Generation: 1}}
	tests := []struct {
		state     ateapi.ActorState
		snapshots []*ateapi.Snapshot
		want      opapi.AnalysisState
	}{
		{ateapi.ActorState_ACTOR_STATE_SUSPENDED, nil, opapi.StatePending},
		{ateapi.ActorState_ACTOR_STATE_RESUMING, nil, opapi.StateStarting},
		{ateapi.ActorState_ACTOR_STATE_RUNNING, nil, opapi.StateRunning},
		{ateapi.ActorState_ACTOR_STATE_SUSPENDING, snap, opapi.StateSuspending},
		{ateapi.ActorState_ACTOR_STATE_SUSPENDED, snap, opapi.StateSuspended},
		{ateapi.ActorState_ACTOR_STATE_RESUMING, snap, opapi.StateResuming},
		{ateapi.ActorState_ACTOR_STATE_REVERTING, snap, opapi.StateResuming},
		{ateapi.ActorState_ACTOR_STATE_CRASHED, snap, opapi.StateFailed},
		{ateapi.ActorState_ACTOR_STATE_DELETING, snap, opapi.StateStopping},
		{ateapi.ActorState_ACTOR_STATE_UNSPECIFIED, nil, opapi.StatePending},
	}
	for _, tt := range tests {
		t.Run(tt.state.String(), func(t *testing.T) {
			a := &ateapi.Actor{Status: &ateapi.ActorStatus{State: tt.state, Snapshots: tt.snapshots}}
			if got, _ := AnalysisState(a); got != tt.want {
				t.Errorf("got %s, want %s", got, tt.want)
			}
		})
	}
}

func TestDEStatus(t *testing.T) {
	tests := []struct {
		state  opapi.AnalysisState
		want   messaging.JobState
		wantOK bool
	}{
		{opapi.StatePending, "", false},
		{opapi.StateStarting, "", false},
		{opapi.StateRunning, messaging.RunningState, true},
		{opapi.StateSuspending, messaging.RunningState, true},
		{opapi.StateSuspended, messaging.JobState(constants.Suspended), true},
		{opapi.StateResuming, messaging.JobState(constants.Suspended), true},
		{opapi.StateStopping, "", false},
		{opapi.StateCompleted, messaging.SucceededState, true},
		{opapi.StateFailed, messaging.FailedState, true},
	}
	for _, tt := range tests {
		t.Run(string(tt.state), func(t *testing.T) {
			got, ok := DEStatus(tt.state)
			if got != tt.want || ok != tt.wantOK {
				t.Errorf("got %q, %v; want %q, %v", got, ok, tt.want, tt.wantOK)
			}
		})
	}
}
