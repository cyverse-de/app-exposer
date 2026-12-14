package httphandlers

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"time"

	"github.com/cyverse-de/app-exposer/constants"
	"github.com/cyverse-de/app-exposer/db"
	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
	"github.com/cyverse-de/app-exposer/operatorclient"
	"github.com/labstack/echo/v4"
)

// suspendAction and resumeAction forward to the operator running the analysis.
func suspendAction(ctx context.Context, client *operatorclient.Client, analysisID constants.AnalysisID) error {
	log.Infof("routing suspend for analysis %s to operator %s", analysisID, client.Name())
	return operatorHTTPError(client.Suspend(ctx, analysisID))
}

func resumeAction(ctx context.Context, client *operatorclient.Client, analysisID constants.AnalysisID) error {
	log.Infof("routing resume for analysis %s to operator %s", analysisID, client.Name())
	return operatorHTTPError(client.Resume(ctx, analysisID))
}

// SuspendHandler checkpoints a running VICE analysis so it stops using compute.
// The DE reports it Suspended; resuming restores it where it left off.
//
//	@ID				suspend
//	@Summary		Suspends a VICE analysis
//	@Description	Checkpoints the analysis and frees its compute. Only analyses on an
//	@Description	operator that supports suspension can be suspended.
//	@Param			id	path	string	true	"The external ID of the VICE analysis"
//	@Success		200
//	@Failure		404	{object}	common.ErrorResponse
//	@Failure		409	{object}	common.ErrorResponse	"The analysis can't be suspended in its current state"
//	@Failure		501	{object}	common.ErrorResponse	"The analysis's operator can't suspend analyses"
//	@Failure		500	{object}	common.ErrorResponse
//	@Router			/vice/{id}/suspend [post]
func (h *HTTPHandlers) SuspendHandler(c echo.Context) error {
	return h.routeOperatorAction(c, suspendAction)
}

// ResumeHandler restores a suspended VICE analysis. An analysis that is past its
// time limit is refused: extending the limit resumes it instead, and resuming it
// without one would only have the expiration sweep suspend it again.
//
//	@ID				resume
//	@Summary		Resumes a suspended VICE analysis
//	@Description	Restores a suspended analysis from its checkpoint. An analysis that
//	@Description	has reached its time limit can't be resumed; extending its time limit
//	@Description	resumes it.
//	@Param			id	path	string	true	"The external ID of the VICE analysis"
//	@Success		200
//	@Failure		404	{object}	common.ErrorResponse
//	@Failure		409	{object}	common.ErrorResponse	"The analysis isn't suspended or has reached its time limit"
//	@Failure		501	{object}	common.ErrorResponse	"The analysis's operator can't suspend analyses"
//	@Failure		500	{object}	common.ErrorResponse
//	@Router			/vice/{id}/resume [post]
func (h *HTTPHandlers) ResumeHandler(c echo.Context) error {
	externalID := constants.ExternalID(c.Param("id"))
	a, err := h.db.GetAnalysisByExternalID(c.Request().Context(), externalID)
	if err := refuseResumePastTimeLimit(a, err, "external ID "+string(externalID)); err != nil {
		return err
	}
	return h.routeOperatorAction(c, resumeAction)
}

// refuseResumePastTimeLimit returns the error a resume request gets when the
// analysis is past its time limit or can't be looked up. A missing analysis
// passes, so the operator routing that follows reports it. So does one whose
// limit is paused: its planned end date only moves forward on resume.
func refuseResumePastTimeLimit(a *db.Analysis, err error, desc string) error {
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil
	case err != nil:
		log.Errorf("error looking up analysis for %s; the database may be unreachable: %v", desc, err)
		return echo.NewHTTPError(http.StatusInternalServerError, "failed to look up analysis")
	case a.TimeLimitPaused:
		return nil
	case a.PlannedEndDate != nil && !a.PlannedEndDate.After(time.Now()):
		return echo.NewHTTPError(http.StatusConflict, "the analysis has reached its time limit; extend the time limit to resume it")
	}
	return nil
}

// AdminSuspendHandler suspends an analysis by analysis ID, without user
// information.
//
//	@ID				admin-suspend
//	@Summary		Suspends a VICE analysis
//	@Description	Admin version of SuspendHandler, keyed by analysis ID.
//	@Param			analysis-id	path	string	true	"Analysis ID"
//	@Success		200
//	@Failure		404	{object}	common.ErrorResponse
//	@Failure		409	{object}	common.ErrorResponse
//	@Failure		501	{object}	common.ErrorResponse
//	@Failure		500	{object}	common.ErrorResponse
//	@Router			/vice/admin/analyses/{analysis-id}/suspend [post]
func (h *HTTPHandlers) AdminSuspendHandler(c echo.Context) error {
	return h.routeAdminOperatorAction(c, suspendAction)
}

// AdminResumeHandler resumes an analysis by analysis ID, without user
// information. Like ResumeHandler, it refuses an analysis past its time limit;
// terrain resumes users' analyses through this route.
//
//	@ID				admin-resume
//	@Summary		Resumes a suspended VICE analysis
//	@Description	Admin version of ResumeHandler, keyed by analysis ID.
//	@Param			analysis-id	path	string	true	"Analysis ID"
//	@Success		200
//	@Failure		404	{object}	common.ErrorResponse
//	@Failure		409	{object}	common.ErrorResponse	"The analysis isn't suspended or has reached its time limit"
//	@Failure		501	{object}	common.ErrorResponse
//	@Failure		500	{object}	common.ErrorResponse
//	@Router			/vice/admin/analyses/{analysis-id}/resume [post]
func (h *HTTPHandlers) AdminResumeHandler(c echo.Context) error {
	analysisID := constants.AnalysisID(c.Param(constants.AnalysisIDLabel))
	a, err := h.db.GetAnalysisByID(c.Request().Context(), analysisID)
	if err := refuseResumePastTimeLimit(a, err, "analysis ID "+string(analysisID)); err != nil {
		return err
	}
	return h.routeAdminOperatorAction(c, resumeAction)
}

// Bounds on resuming an analysis after its time limit is extended, which
// runs after the extension request has returned.
const (
	resumeAfterExtensionTimeout = 2 * time.Minute
	suspendSettlePollInterval   = 2 * time.Second
	// suspendStartWindow is how long a running analysis is watched for a
	// suspend that the sweep decided on before the extension landed.
	suspendStartWindow = 15 * time.Second
)

// resumeAfterExtension resumes an analysis that the expiration sweep
// suspended, in the background so the extension request doesn't wait on the
// operator. Best effort: the extension itself has already succeeded, and the
// user can still resume by hand.
func (h *HTTPHandlers) resumeAfterExtension(ctx context.Context, analysisID constants.AnalysisID) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), resumeAfterExtensionTimeout)
	go func() {
		defer cancel()
		h.resumeIfSuspended(ctx, analysisID)
	}()
}

func (h *HTTPHandlers) resumeIfSuspended(ctx context.Context, analysisID constants.AnalysisID) {
	client, err := h.operatorClientForAnalysis(ctx, analysisID)
	if err != nil {
		log.Warnf("time limit extended for analysis %s, but finding its operator to resume it failed; the operator may be unreachable: %v", analysisID, err)
		return
	}
	if client == nil {
		log.Warnf("time limit extended for analysis %s, but no operator reports it; it may have already exited", analysisID)
		return
	}
	info, err := client.Info(ctx)
	if err != nil {
		log.Warnf("time limit extended for analysis %s, but operator %s did not answer /info, so it was not resumed; the operator may be down or still starting: %v", analysisID, client.Name(), err)
		return
	}
	if info == nil || !info.Features.Suspend {
		return
	}

	// A suspend that the sweep started may still be in flight; resuming
	// before it settles would be rejected. One the sweep decided on just
	// before the extension may not have reached the operator yet, so a running
	// analysis is watched briefly too.
	runningDeadline := time.Now().Add(suspendStartWindow)
	for {
		a, err := client.GetAnalysis(ctx, analysisID)
		if err != nil {
			log.Warnf("time limit extended for analysis %s, but describing it on operator %s failed, so it was not resumed; the user can resume it by hand: %v", analysisID, client.Name(), err)
			return
		}
		switch a.State {
		case opapi.StateSuspended:
			if err := client.Resume(ctx, analysisID); err != nil {
				log.Warnf("time limit extended for analysis %s, but resuming it on operator %s failed; the user can resume it by hand: %v", analysisID, client.Name(), err)
			}
			return
		case opapi.StateRunning:
			if time.Now().After(runningDeadline) {
				return
			}
			if !sleepCtx(ctx, suspendSettlePollInterval) {
				return
			}
		case opapi.StateSuspending:
			if !sleepCtx(ctx, suspendSettlePollInterval) {
				log.Warnf("time limit extended for analysis %s, but it was still suspending after %s, so it was not resumed; the user can resume it by hand", analysisID, resumeAfterExtensionTimeout)
				return
			}
		default:
			return
		}
	}
}

// sleepCtx waits for d, reporting false if ctx ended first.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}
