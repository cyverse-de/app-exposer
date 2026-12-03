package substrateop

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/cyverse-de/app-exposer/filetransfer"
	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
	"github.com/cyverse-de/app-exposer/substrate-operator/edge"
	"github.com/cyverse-de/app-exposer/substrate-operator/state"
	"github.com/cyverse-de/app-exposer/substrate-operator/store"
	"github.com/labstack/echo/v4"
	ateapi "go.ate.dev/substrate/api/ateapi/v1"
)

// sidecarRequestTimeout bounds each request to a transfers container; the
// transfer itself is polled.
const sidecarRequestTimeout = 30 * time.Second

// HandleDownloadInputFiles stages the analysis's inputs again, resuming it
// first if it's suspended.
func (o *Operator) HandleDownloadInputFiles(c echo.Context) error {
	return o.startTransfer(c, "download-input-files", func(ctx context.Context, rec *store.Record) error {
		return o.transfer(ctx, rec, filetransfer.RouteDownload)
	})
}

// HandleSaveOutputFiles uploads the analysis's working directory, resuming
// it first if it's suspended.
func (o *Operator) HandleSaveOutputFiles(c echo.Context) error {
	return o.startTransfer(c, "save-output-files", func(ctx context.Context, rec *store.Record) error {
		return o.transfer(ctx, rec, filetransfer.RouteUpload)
	})
}

// HandleSaveAndExit uploads the analysis's outputs, then deletes it. A
// request while one is running for the analysis is accepted and dropped. A
// failed upload leaves the analysis in place, so its work isn't lost.
func (o *Operator) HandleSaveAndExit(c echo.Context) error {
	id := opapi.AnalysisID(c.Param(opapi.AnalysisIDParam))
	if _, inFlight := o.saving.LoadOrStore(id, struct{}{}); inFlight {
		return c.NoContent(http.StatusAccepted)
	}
	err := o.startTransfer(c, "save-and-exit", func(ctx context.Context, rec *store.Record) error {
		defer o.saving.Delete(id)
		if err := o.transfer(ctx, rec, filetransfer.RouteUpload); err != nil {
			return fmt.Errorf("uploading outputs, so the analysis was kept: %w", err)
		}
		return o.remove(ctx, id)
	})
	if err != nil {
		o.saving.Delete(id)
	}
	return err
}

// startTransfer answers 202 and runs fn in the background for the analysis.
func (o *Operator) startTransfer(c echo.Context, action string, fn func(context.Context, *store.Record) error) error {
	id := opapi.AnalysisID(c.Param(opapi.AnalysisIDParam))
	e, ok := o.cache.Get(id)
	if !ok {
		return echo.NewHTTPError(http.StatusNotFound, "analysis "+string(id)+" not found")
	}
	log.Infof("%s requested for analysis %s", action, id)
	rec := e.Record
	o.background(action+" for analysis "+string(id), o.cfg.TransferTimeout, func(ctx context.Context) error {
		return fn(ctx, &rec)
	})
	return c.NoContent(http.StatusAccepted)
}

// transfer runs one transfer on the analysis's transfers container. Without
// file transfers there is nothing to move.
func (o *Operator) transfer(ctx context.Context, rec *store.Record, route string) error {
	if o.sidecar == nil {
		return nil
	}
	if err := o.ensureRunning(ctx, rec); err != nil {
		return err
	}
	base := edge.ActorURL(rec.Atespace, rec.Actor, filetransfer.Port)
	return o.sidecar.Run(ctx, base, route, "analysis "+string(rec.AnalysisID))
}

// ensureRunning resumes a suspended analysis and waits for it; ResumeActor
// returns once the actor's wakeup probe answers.
func (o *Operator) ensureRunning(ctx context.Context, rec *store.Record) error {
	if e, ok := o.cache.Get(rec.AnalysisID); ok && e.Actor.GetStatus().GetState() == ateapi.ActorState_ACTOR_STATE_RUNNING {
		return nil
	}
	resp, err := o.ate.ResumeActor(ctx, &ateapi.ResumeActorRequest{Actor: actorRef(rec)})
	if err != nil {
		return fmt.Errorf("resuming the analysis for its transfer: %w", err)
	}
	o.cache.Update(state.Entry{Record: *rec, Actor: resp.GetActor()})
	if resp.GetActor().GetStatus().GetState() != ateapi.ActorState_ACTOR_STATE_RUNNING {
		return errors.New("the analysis didn't reach RUNNING after its resume")
	}
	return nil
}
