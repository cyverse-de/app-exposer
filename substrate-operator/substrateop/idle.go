package substrateop

import (
	"context"
	"fmt"
	"time"

	"github.com/cyverse-de/app-exposer/substrate-operator/state"
	"github.com/cyverse-de/app-exposer/substrate-operator/store"
	ateapi "go.ate.dev/substrate/api/ateapi/v1"
)

// SuspendIdle is a poller observer: while leading, it suspends each running
// analysis that has had no user traffic for longer than its idle timeout and,
// when IdleCPUPercent is set, has used no more than that share of its CPU
// limit. The clock starts at the actor's last update, which is no earlier
// than its last resume, so a resumed analysis gets a full timeout before any
// traffic, and its CPU is measured only since then. An analysis whose CPU
// can't be measured yet counts as busy.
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
		resumed := e.Actor.GetMetadata().GetUpdateTime().AsTime()
		since := resumed
		if last := o.activity.Last(e); last.After(since) {
			since = last
		}
		if now.Sub(since) < timeout {
			continue
		}
		cpu := "not checked"
		if o.cfg.IdleCPUPercent > 0 {
			cores, ok := o.cpu.Cores(e.Record.Atespace, e.Record.Template, resumed)
			limit := float64(e.Record.Resources.CPUMillicores) / 1000
			if !ok || cores > limit*o.cfg.IdleCPUPercent/100 {
				continue
			}
			cpu = fmt.Sprintf("%.3f of %.3g cores", cores, limit)
		}
		log.Infof("suspending analysis %s, without traffic since %s; CPU %s", e.Record.AnalysisID, since.Format(time.RFC3339), cpu)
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
	o.background("suspending idle analysis "+string(r.AnalysisID), o.cfg.ResumeTimeout, func(ctx context.Context) error {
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
