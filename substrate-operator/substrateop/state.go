package substrateop

import (
	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
	"github.com/cyverse-de/app-exposer/substrate-operator/store"
	ateapi "go.ate.dev/substrate/api/ateapi/v1"
)

// analysisState maps an actor onto the v1 state machine. An actor with no
// snapshots has never been suspended, which separates a first boot (pending,
// starting) from a later resume.
func analysisState(a *ateapi.Actor) (state opapi.AnalysisState, message string) {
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

// describe builds the v1 view of an analysis from its record and its actor.
// A nil actor means the record outlived the actor, which happens only partway
// through a delete.
func (o *Operator) describe(r *store.Record, a *ateapi.Actor) opapi.Analysis {
	out := opapi.Analysis{
		AnalysisID:   r.AnalysisID,
		ExternalID:   r.ExternalID,
		UserID:       r.UserID,
		Username:     r.Username,
		AppID:        r.AppID,
		AppName:      r.AppName,
		AnalysisName: r.AnalysisName,
		Subdomain:    r.Subdomain,
		CreatedAt:    r.CreatedAt,
		AccessURL:    o.accessURL(r.Subdomain),
		Resources:    r.Resources,
	}
	if a == nil {
		out.State, out.StateMessage = opapi.StateStopping, "deleting"
		return out
	}
	out.State, out.StateMessage = analysisState(a)
	// ResumeActor reports RUNNING only after the wakeup probe passes.
	out.Ready = out.State == opapi.StateRunning
	if out.State == opapi.StateSuspended {
		// Snapshots carry no time; the actor's last update is its suspend.
		t := a.GetMetadata().GetUpdateTime().AsTime()
		out.SuspendedAt = &t
	}
	return out
}
