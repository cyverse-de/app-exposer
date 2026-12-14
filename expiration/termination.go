package expiration

import (
	"context"
	"errors"
	"time"

	"github.com/cyverse-de/app-exposer/db"
	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
	"github.com/cyverse-de/app-exposer/operatorclient"
)

// terminationGracePeriod bounds how long an expired analysis stays in limbo
// while the worker cannot tell whether it is still running. Waiting is the safe
// default, but waiting forever is its own failure: one permanently unreachable
// operator would otherwise pin every expired analysis in Running, holding the
// users' quota and leaving their listings wrong with no recovery short of an
// admin deleting the operator row.
const terminationGracePeriod = 24 * time.Hour

// suspendGracePeriod bounds how long after its planned end date an expired
// analysis may keep running while suspending it fails. Past it the analysis is
// terminated instead, so a broken suspend can't hold compute for the whole of
// suspend retention.
const suspendGracePeriod = time.Hour

// terminateExpired terminates the analyses that have run past their planned end
// date, and reconciles the ones that are already gone. It returns the analyses
// whose owners are owed a termination notice, which the sweep sends afterwards:
// the notification path is the slow one, and nothing about it should stand
// between the next expired analysis and its termination.
func (w *Worker) terminateExpired(ctx context.Context) []*db.Analysis {
	analyses, err := w.db.ListExpiredAnalyses(ctx)
	if err != nil {
		log.Errorf("listing analyses past their planned end date: %v", err)
		return nil
	}

	terminated := make([]*db.Analysis, 0, len(analyses))

	for i := range analyses {
		analysis := &analyses[i]

		client := w.findLiveAnalysis(ctx, analysis)
		if client == nil {
			continue
		}

		if w.suspendInstead(ctx, analysis, client) {
			continue
		}

		w.terminate(ctx, analysis, client, "it is past its planned end date")
		terminated = append(terminated, analysis)
	}

	return terminated
}

// terminateSuspended ends the suspended analyses kept past suspend retention.
// Only those suspended at their time limit are owed a termination notice, which
// is about the time limit; one whose limit was paused is reported Completed
// through the usual status notification.
func (w *Worker) terminateSuspended(ctx context.Context) []*db.Analysis {
	analyses, err := w.db.ListSuspendedPastRetention(ctx, w.suspendRetention)
	if err != nil {
		log.Errorf("listing analyses suspended for longer than %s: %v", w.suspendRetention, err)
		return nil
	}

	terminated := make([]*db.Analysis, 0, len(analyses))

	for i := range analyses {
		analysis := &analyses[i]

		client := w.findLiveAnalysis(ctx, analysis)
		if client == nil {
			continue
		}

		w.terminate(ctx, analysis, client, "it has been suspended for longer than "+w.suspendRetention.String())
		if !analysis.TimeLimitPaused {
			terminated = append(terminated, analysis)
		}
	}

	return terminated
}

// findLiveAnalysis returns the operator still running an analysis due to end,
// or nil when there is nothing to terminate: the analysis can't be identified,
// can't be located this sweep, or is already gone and has been reconciled.
func (w *Worker) findLiveAnalysis(ctx context.Context, analysis *db.Analysis) *operatorclient.Client {
	if analysis.ExternalID == "" {
		log.Warnf(
			"analysis %s is due to end but has no external ID; "+
				"skipping it. This usually means its job_steps row hasn't been written yet",
			analysis.ID,
		)
		return nil
	}

	// Ask the operators directly rather than trusting the operator id
	// recorded in the database: the question here is whether the analysis
	// still exists in a cluster, and acting on a stale answer either kills
	// nothing or marks a live analysis Completed.
	client, err := w.scheduler.FindAnalysis(ctx, analysis.ID)
	if err != nil {
		w.handleIndeterminate(ctx, analysis, err)
		return nil
	}

	if client == nil {
		w.markCompleted(ctx, analysis)
	}
	return client
}

// handleIndeterminate decides what to do with an expired analysis whose
// whereabouts could not be established. The default is to wait for the next
// sweep: marking it Completed on the strength of an outage would end an
// analysis that may still be live, without saving its outputs. Past
// terminationGracePeriod the DE reconciles it anyway rather than leaving the
// row stuck in Running forever.
func (w *Worker) handleIndeterminate(ctx context.Context, analysis *db.Analysis, err error) {
	// No operator was asked at all, so nothing was learned and there is no
	// unreachable cluster to give up on. Never escalate this one: a scheduler
	// that has not synced yet would otherwise complete every expired analysis
	// in the DE once the grace period elapsed.
	if errors.Is(err, operatorclient.ErrNoOperators) {
		log.Warnf(
			"cannot determine whether expired analysis %s is still running: no operators are registered. "+
				"This usually means the reconciler has not synced the operators table yet",
			analysis.ID,
		)
		return
	}

	if analysis.PlannedEndDate != nil && time.Since(*analysis.PlannedEndDate) > terminationGracePeriod {
		log.Warnf(
			"expired analysis %s has been undeterminable for more than %s, so the DE is reconciling it anyway. "+
				"This usually means an operator in the operators table is permanently unreachable "+
				"(a decommissioned cluster, an expired certificate) and should be removed: %v",
			analysis.ID, terminationGracePeriod, err,
		)
		w.markCompleted(ctx, analysis)
		return
	}

	log.Errorf(
		"cannot determine whether expired analysis %s is still running, leaving it as-is: %v",
		analysis.ID, err,
	)
}

// markCompleted records an analysis as Completed because it is past its planned
// end date and no longer present in any cluster — the DE's record of it is
// simply out of date. No notification is sent: from the user's point of view
// the analysis already finished.
//
// Publishing the status once is meant to be enough: the DE transitions the
// analysis and it stops matching ListExpiredAnalyses. When that transition does
// not happen the analysis stays Running and expired indefinitely, so the publish
// is guarded — without that, every sweep on every replica publishes another
// status update, without bound, for a condition no amount of publishing fixes.
func (w *Worker) markCompleted(ctx context.Context, analysis *db.Analysis) {
	published, err := w.db.HasCompletedStatus(ctx, analysis.ExternalID)
	if err != nil {
		// Publishing regardless would risk the unbounded loop this check exists
		// to prevent, so leave the analysis for the next sweep.
		log.Errorf(
			"checking whether analysis %s was already reported Completed, skipping it this pass: %v",
			analysis.ID, err,
		)
		return
	}

	if published {
		log.Debugf(
			"expired analysis %s is gone from every cluster and has already been reported Completed, but "+
				"the DE still has it Running. This usually means the job-status pipeline is stalled or the "+
				"analysis's jobs row is held by a long-running transaction; re-publishing would fix neither",
			analysis.ID,
		)
		return
	}

	log.Infof(
		"expired analysis %s (external %s) is not running in any cluster; marking it Completed",
		analysis.ID, analysis.ExternalID,
	)

	if err := w.status.Success(ctx, string(analysis.ExternalID), completedMessage); err != nil {
		log.Errorf("marking analysis %s Completed: %v", analysis.ID, err)
	}
}

// terminate asks the owning operator to save the analysis's outputs and exit.
// The user is told separately, by the sweep, once every termination has been
// requested.
//
// The termination request is re-sent on every sweep until the analysis leaves
// the cluster, and every replica sweeps, so duplicates are routine: the
// operator drops a save-and-exit for an analysis whose upload is already
// running. The notification, by contrast, goes out exactly once — it is
// claim-guarded.
func (w *Worker) terminate(ctx context.Context, analysis *db.Analysis, client *operatorclient.Client, reason string) {
	log.Infof(
		"terminating analysis %s (external %s) on operator %s: %s",
		analysis.ID, analysis.ExternalID, client.Name(), reason,
	)

	if err := client.SaveAndExit(ctx, analysis.ID); err != nil {
		// Don't stop here: the user should still learn their analysis hit its
		// time limit, and the next sweep retries the termination.
		log.Errorf(
			"requesting save-and-exit for analysis %s on operator %s failed; will retry next sweep: %v",
			analysis.ID, client.Name(), err,
		)
	}
}

// expiryAction is what the sweep does with an expired analysis on an operator
// that can suspend.
type expiryAction int

const (
	// actionTerminate saves outputs and exits, as on operators that can't
	// suspend.
	actionTerminate expiryAction = iota
	// actionSuspend checkpoints the analysis instead of ending it.
	actionSuspend
	// actionWait leaves the analysis alone this sweep.
	actionWait
)

// decideExpiry chooses how to handle an expired analysis on a suspend-capable
// operator. Within retention after its planned end date it is kept suspended;
// after that it is terminated whatever its state. One still running more than
// suspendGracePeriod after its planned end date is terminated too, since the
// sweep has been failing to suspend it. Once the DE records it as
// Suspended, terminateSuspended applies the same retention. Retention runs from the
// planned end date, not from the latest suspend, so resuming and re-suspending
// an expired analysis can't extend it. States with nothing worth preserving
// (never started, already ending) are terminated straight away.
func decideExpiry(a *opapi.Analysis, plannedEnd *time.Time, retention time.Duration, now time.Time) expiryAction {
	if plannedEnd == nil || !now.Before(plannedEnd.Add(retention)) {
		return actionTerminate
	}
	switch a.State {
	case opapi.StateSuspended, opapi.StateSuspending:
		return actionWait
	case opapi.StateRunning, opapi.StateResuming:
		if !now.Before(plannedEnd.Add(suspendGracePeriod)) {
			return actionTerminate
		}
		return actionSuspend
	default:
		return actionTerminate
	}
}

// suspendInstead handles an expired analysis on an operator that can suspend,
// reporting whether it did so. It returns false, leaving the analysis to
// terminate, when the operator can't suspend it or its retention has run out.
// Transient failures return true, so the next sweep retries; they can't delay
// a termination past suspendGracePeriod, because decideExpiry runs first next
// time.
func (w *Worker) suspendInstead(ctx context.Context, analysis *db.Analysis, client *operatorclient.Client) bool {
	info, err := client.Info(ctx)
	if err != nil {
		log.Errorf("checking whether operator %s can suspend expired analysis %s failed; "+
			"this usually means the operator is unreachable. Will retry next sweep: %v", client.Name(), analysis.ID, err)
		return true
	}
	if info == nil || !info.Features.Suspend {
		return false
	}

	a, err := client.GetAnalysis(ctx, analysis.ID)
	if operatorclient.IsNotFound(err) {
		return false
	}
	if err != nil {
		log.Errorf("describing expired analysis %s on operator %s failed; this usually means the operator is "+
			"unreachable. Will retry next sweep: %v", analysis.ID, client.Name(), err)
		return true
	}

	switch decideExpiry(a, analysis.PlannedEndDate, w.suspendRetention, time.Now()) {
	case actionTerminate:
		if a.State == opapi.StateRunning || a.State == opapi.StateResuming {
			log.Warnf("ending expired analysis %s in state %s rather than suspending it (planned end %v, suspend "+
				"grace %s, suspend retention %s); this usually means suspending it kept failing, or its operator "+
				"doesn't hold resumes and its user's traffic resumed it", analysis.ID, a.State,
				analysis.PlannedEndDate, suspendGracePeriod, w.suspendRetention)
			return false
		}
		log.Infof("ending expired analysis %s in state %s (planned end %v, suspend retention %s)",
			analysis.ID, a.State, analysis.PlannedEndDate, w.suspendRetention)
		return false
	case actionSuspend:
		if w.extendedSinceListed(ctx, analysis) {
			return true
		}
		if !w.holdResume(ctx, analysis, client) {
			return true
		}
		log.Infof("suspending analysis %s (external %s) on operator %s: it is past its planned end date",
			analysis.ID, analysis.ExternalID, client.Name())
		var se *operatorclient.HTTPStatusError
		err := client.Suspend(ctx, analysis.ID)
		if errors.As(err, &se) && se.StatusCode >= 400 && se.StatusCode < 500 {
			log.Warnf("operator %s refused to suspend expired analysis %s (status %d), which usually means it is "+
				"in a state that can't be checkpointed; ending it instead", client.Name(), analysis.ID, se.StatusCode)
			return false
		}
		if err != nil {
			log.Errorf("suspending expired analysis %s on operator %s failed; this usually means the operator "+
				"is unreachable. Will retry next sweep: %v", analysis.ID, client.Name(), err)
		}
	}
	return true
}

// holdResume keeps user traffic from resuming an analysis the sweep is about
// to suspend at its time limit, reporting whether the suspend should go ahead.
// A failure the next sweep may not fix, such as an operator without holds or
// one refusing the request, still suspends: without the hold, this sweep
// suspends the analysis again whenever traffic resumes it.
func (w *Worker) holdResume(ctx context.Context, analysis *db.Analysis, client *operatorclient.Client) bool {
	err := client.HoldResume(ctx, analysis.ID)
	var se *operatorclient.HTTPStatusError
	switch {
	case err == nil, errors.Is(err, operatorclient.ErrResumeHoldNotSupported):
		return true
	case errors.As(err, &se) && se.StatusCode >= 400 && se.StatusCode < 500:
		log.Warnf("operator %s refused a resume hold on expired analysis %s (status %d); suspending it anyway, "+
			"so its user's traffic may resume it until the next sweep suspends it again", client.Name(), analysis.ID, se.StatusCode)
		return true
	default:
		log.Errorf("placing a resume hold on expired analysis %s on operator %s failed, so it wasn't suspended; "+
			"this usually means the operator is unreachable. Will retry next sweep: %v", analysis.ID, client.Name(), err)
		return false
	}
}

// holdSuspendedAtLimit places resume holds on the analyses that were suspended
// at their time limit before the sweep held them as it suspended them. It
// reports whether every one is held or gone. It isn't done while the scheduler
// doesn't know the operators yet, as on app-exposer's first sweep, or while an
// analysis's operator can't be reached or predates holds, as when app-exposer
// is upgraded first.
func (w *Worker) holdSuspendedAtLimit(ctx context.Context) bool {
	analyses, err := w.db.ListSuspendedAtTimeLimit(ctx)
	if err != nil {
		log.Errorf("listing analyses suspended at their time limit to hold them failed; will retry next sweep: %v", err)
		return false
	}
	done := true
	for i := range analyses {
		analysis := &analyses[i]
		client, err := w.scheduler.FindAnalysis(ctx, analysis.ID)
		if errors.Is(err, operatorclient.ErrNoOperators) {
			log.Infof("no operators are registered yet, so holding analyses suspended at their time limit waits for the next sweep")
			return false
		}
		if err != nil {
			log.Warnf("couldn't find analysis %s, suspended at its time limit, to hold it, so its user's traffic can resume it "+
				"until the sweep suspends it again; will retry in %s. This usually means its operator is unreachable: %v",
				analysis.ID, atLimitRetryInterval, err)
			done = false
			continue
		}
		if client == nil {
			continue
		}
		if err := client.HoldResume(ctx, analysis.ID); err != nil {
			log.Warnf("holding analysis %s, suspended at its time limit, on operator %s failed, so its user's traffic can resume it "+
				"until the sweep suspends it again; will retry in %s. This usually means the operator is unreachable or not "+
				"yet upgraded to support holds: %v", analysis.ID, client.Name(), atLimitRetryInterval, err)
			done = false
		}
	}
	return done
}

// extendedSinceListed reports whether the analysis's time limit was extended
// after this sweep listed it, so a suspend now would undo the extension.
func (w *Worker) extendedSinceListed(ctx context.Context, analysis *db.Analysis) bool {
	current, err := w.db.GetAnalysisByExternalID(ctx, analysis.ExternalID)
	if err != nil {
		log.Errorf("re-reading the time limit of analysis %s before suspending it failed; this usually means "+
			"the database is unavailable. Will retry next sweep: %v", analysis.ID, err)
		return true
	}
	return current.PlannedEndDate != nil && current.PlannedEndDate.After(time.Now())
}
