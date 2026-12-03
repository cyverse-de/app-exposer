package substrateop

import (
	"context"
	"time"

	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
	"github.com/cyverse-de/app-exposer/substrate-operator/state"
)

// RedrivePending is a poller observer that restarts lost first resumes. A
// launch resumes its actor in the background of the replica that took it; if
// that replica stops first, the actor stays pending. The leader resumes any
// analysis pending longer than PendingResumeAfter, at most that often.
func (o *Operator) RedrivePending(_ context.Context, entries []state.Entry) {
	if leading, _ := o.leader.Leading(); !leading {
		return
	}
	pending := make(map[opapi.AnalysisID]bool, len(o.redrivenAt))
	for _, e := range entries {
		if e.Actor == nil {
			continue
		}
		if s, _ := state.AnalysisState(e.Actor); s != opapi.StatePending {
			continue
		}
		id := e.Record.AnalysisID
		pending[id] = true
		waited := time.Since(e.Actor.GetMetadata().GetUpdateTime().AsTime())
		if waited < o.cfg.PendingResumeAfter || time.Since(o.redrivenAt[id]) < o.cfg.PendingResumeAfter {
			continue
		}
		log.Warnf("analysis %s has waited %s for its first resume; starting it again, since the replica that launched it probably stopped before the resume began, or the last attempt failed",
			id, waited.Round(time.Second))
		o.redrivenAt[id] = time.Now()
		o.ResumeInBackground(&e.Record)
	}
	for id := range o.redrivenAt {
		if !pending[id] {
			delete(o.redrivenAt, id)
		}
	}
}
