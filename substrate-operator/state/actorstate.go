// Package state keeps substrate-operator's view of its analyses: a poller
// that joins the analysis records with Substrate's actors, the in-memory
// cache the API reads, and the leader-elected status publisher.
package state

import (
	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
	"github.com/cyverse-de/messaging/v12"
	ateapi "go.ate.dev/substrate/api/ateapi/v1"
)

// AnalysisState maps an actor onto the v1 state machine. An actor with no
// snapshots has never been suspended, which separates a first boot (pending,
// starting) from a later resume.
func AnalysisState(a *ateapi.Actor) (state opapi.AnalysisState, message string) {
	booted := len(a.GetStatus().GetSnapshots()) > 0
	switch a.GetStatus().GetState() {
	case ateapi.ActorState_ACTOR_STATE_RUNNING:
		return opapi.StateRunning, ""
	case ateapi.ActorState_ACTOR_STATE_RESUMING:
		if booted {
			return opapi.StateResuming, ""
		}
		return opapi.StateStarting, "starting the analysis"
	case ateapi.ActorState_ACTOR_STATE_SUSPENDING:
		return opapi.StateSuspending, ""
	case ateapi.ActorState_ACTOR_STATE_SUSPENDED:
		if booted {
			return opapi.StateSuspended, ""
		}
		return opapi.StatePending, "waiting to start"
	case ateapi.ActorState_ACTOR_STATE_REVERTING:
		return opapi.StateResuming, "reverting to the last snapshot"
	case ateapi.ActorState_ACTOR_STATE_CRASHED:
		return opapi.StateFailed, a.GetStatus().GetCrash().GetMessage()
	case ateapi.ActorState_ACTOR_STATE_DELETING:
		return opapi.StateStopping, ""
	default:
		return opapi.StatePending, ""
	}
}

// DEStatus maps an analysis state to the DE job status it publishes. This is
// the one place that decides what the DE sees: suspension is invisible to it
// today, so the suspend states read as Running. States with no DE
// counterpart report false and publish nothing.
func DEStatus(s opapi.AnalysisState) (messaging.JobState, bool) {
	switch {
	case s == opapi.StateRunning || s.IsSuspendedLike():
		return messaging.RunningState, true
	case s == opapi.StateFailed:
		return messaging.FailedState, true
	case s == opapi.StateCompleted:
		return messaging.SucceededState, true
	default:
		return "", false
	}
}
