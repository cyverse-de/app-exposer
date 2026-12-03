package substrateop

import (
	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
	"github.com/cyverse-de/app-exposer/substrate-operator/state"
	"github.com/cyverse-de/app-exposer/substrate-operator/store"
	ateapi "go.ate.dev/substrate/api/ateapi/v1"
)

// describe builds the v1 view of an analysis from its record and its actor.
// A nil actor means no actor exists, which happens briefly partway through a
// launch or a delete; it reads as stopping.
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
	out.State, out.StateMessage = state.AnalysisState(a)
	// ResumeActor reports RUNNING only after the wakeup probe passes.
	out.Ready = out.State == opapi.StateRunning
	if out.State == opapi.StateSuspended {
		// Snapshots carry no time; the actor's last update is its suspend.
		t := a.GetMetadata().GetUpdateTime().AsTime()
		out.SuspendedAt = &t
	}
	return out
}
