package substrateop

import (
	"context"
	"time"

	"github.com/cyverse-de/app-exposer/substrate-operator/state"
	"github.com/cyverse-de/app-exposer/substrate-operator/store"
	ateapi "go.ate.dev/substrate/api/ateapi/v1"
)

// SuspendIdle is a poller observer: while leading, it suspends each running
// analysis that has had no user traffic for longer than its idle timeout.
// The clock starts at the actor's last update, which is no earlier than its
// last resume, so a resumed analysis gets a full timeout before any traffic.
func (o *Operator) SuspendIdle(_ context.Context, entries []state.Entry) {
	if leading, _ := o.leader.Leading(); !leading {
		return
	}
	now := time.Now()
	for _, e := range entries {
		timeout := o.idleTimeout(&e.Record)
		if timeout <= 0 || e.Actor.GetStatus().GetState() != ateapi.ActorState_ACTOR_STATE_RUNNING {
			continue
		}
		since := e.Actor.GetMetadata().GetUpdateTime().AsTime()
		if last := o.activity.Last(e); last.After(since) {
			since = last
		}
		if now.Sub(since) < timeout {
			continue
		}
		log.Infof("suspending analysis %s, idle since %s", e.Record.AnalysisID, since.Format(time.RFC3339))
		o.suspendInBackground(&e.Record)
	}
}

// idleTimeout is the analysis's idle-suspend timeout; 0 disables it.
func (o *Operator) idleTimeout(r *store.Record) time.Duration {
	if r.IdleTimeoutSeconds == nil {
		return o.cfg.DefaultIdleTimeout
	}
	return time.Duration(*r.IdleTimeoutSeconds) * time.Second
}

// suspendInBackground suspends the actor without blocking the poller. A
// suspend already in flight for the analysis makes this a no-op.
func (o *Operator) suspendInBackground(rec *store.Record) {
	if _, inFlight := o.suspending.LoadOrStore(rec.AnalysisID, struct{}{}); inFlight {
		return
	}
	r := *rec
	o.background("suspending idle analysis "+string(r.AnalysisID), func(ctx context.Context) error {
		defer o.suspending.Delete(r.AnalysisID)
		resp, err := o.ate.SuspendActor(ctx, &ateapi.SuspendActorRequest{
			Actor:   actorRef(&r),
			Options: &ateapi.SuspendOptions{Mode: ateapi.DurabilityMode_DURABILITY_MODE_ASYNCHRONOUS},
		})
		if err != nil {
			return err
		}
		o.cache.Update(state.Entry{Record: r, Actor: resp.GetActor()})
		return nil
	})
}
