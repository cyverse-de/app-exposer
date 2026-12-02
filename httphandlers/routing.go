package httphandlers

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"sync"

	"github.com/cyverse-de/app-exposer/constants"
	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
	"github.com/cyverse-de/app-exposer/operatorclient"
	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
)

// operatorClientForAnalysis looks up which operator is running an analysis
// and returns the corresponding client. Uses a two-step strategy:
//  1. Fast path: check the DB for a recorded operator id.
//  2. Search path: if no id is recorded or the operator with that id isn't
//     in the scheduler, search all operators in parallel via HasAnalysis.
//     Search-path hits are NOT written back to the DB — the launch handler
//     is the only writer of jobs.operator_id, by design, to keep write
//     contention off the jobs table. With a single VICE operator the
//     fan-out is cheap; revisit if we add more.
//
// A non-nil error indicates the lookup could not be completed (e.g. a
// database outage) and the caller should surface that to the client rather
// than treat the analysis as missing. Callers requiring a live client must
// treat nil-client-with-nil-error as "not found". Callers answering an
// "exists?" question may use nil-with-nil-error as "no". An empty scheduler
// is a miss rather than an error: there is nowhere for the analysis to be.
func (h *HTTPHandlers) operatorClientForAnalysis(ctx context.Context, analysisID constants.AnalysisID) (*operatorclient.Client, error) {
	// Fast path: check the DB for a recorded operator id. GetOperatorID
	// normalizes sql.ErrNoRows to (uuid.Nil, nil); a non-nil error here
	// signals a real DB fault, which we must surface instead of silently
	// falling through to fan-out search. Under burst traffic (e.g. workshop
	// launches), a brief DB blip otherwise amplifies into a fan-out storm.
	operatorID, err := h.apps.GetOperatorID(ctx, analysisID)
	if err != nil {
		return nil, fmt.Errorf("looking up operator for analysis %s: %w", analysisID, err)
	}

	if operatorID != uuid.Nil {
		client := h.scheduler.ClientByID(operatorID)
		if client != nil {
			log.Debugf("analysis %s routed to operator %q (id=%s, fast path)", analysisID, client.Name(), operatorID)
			return client, nil
		}
		log.Warnf("operator id %s not found in scheduler for analysis %s, searching all operators", operatorID, analysisID)
	} else {
		log.Debugf("no operator id recorded for analysis %s, searching all operators", analysisID)
	}

	// Search path: ask every operator in parallel whether it has this analysis.
	client, searchErr := h.searchOperatorsForAnalysis(ctx, analysisID)
	if client == nil {
		if errors.Is(searchErr, operatorclient.ErrNoOperators) {
			// There is nowhere for the analysis to be running, which answers
			// the question rather than failing it. Callers turn a non-nil error
			// into a 503, and the scheduler is legitimately empty for as long
			// as it takes the reconciler to sync the operators table after a
			// restart — a 503 there would tell the apps service to retry a
			// save-and-exit for an analysis that is genuinely gone.
			log.Warnf("no operators are registered, so analysis %s is not running anywhere", analysisID)
			return nil, nil
		}
		if searchErr != nil {
			// Some operators errored AND none reported found. We can't
			// tell whether the analysis is genuinely missing or hiding
			// on a degraded cluster, so surface the error rather than
			// letting the handler return a misleading 404.
			return nil, searchErr
		}
		log.Warnf("no operator has analysis %s", analysisID)
		return nil, nil
	}

	log.Infof("analysis %s found on operator %q (id=%s, search path)", analysisID, client.Name(), client.ID())
	return client, nil
}

// searchOperatorsForAnalysis asks every operator which one is running the given
// analysis. See Scheduler.FindAnalysis for the (nil, nil) vs (nil, err)
// semantics — a miss is only authoritative when the error is nil.
func (h *HTTPHandlers) searchOperatorsForAnalysis(ctx context.Context, analysisID constants.AnalysisID) (*operatorclient.Client, error) {
	return h.scheduler.FindAnalysis(ctx, analysisID)
}

// subdomainMatch is the analysis that owns a subdomain and the operator
// running it.
type subdomainMatch struct {
	client   *operatorclient.Client
	analysis opapi.Analysis
}

// findAnalysisBySubdomain queries every configured operator in parallel for
// the given subdomain and returns the first operator (in priority order) that
// lists an analysis for it. Returns a nil match with a (possibly empty) opErrs
// slice when no operator claims the subdomain.
func (h *HTTPHandlers) findAnalysisBySubdomain(ctx context.Context, subdomain string) (*subdomainMatch, []OperatorError) {
	clients := h.scheduler.Clients()
	if len(clients) == 0 {
		return nil, nil
	}

	filters := map[string]string{opapi.FilterSubdomain: subdomain}

	type result struct {
		analyses []opapi.Analysis
		err      error
	}
	results := make([]result, len(clients))

	var wg sync.WaitGroup
	for i, client := range clients {
		wg.Go(func() {
			analyses, err := client.ListAnalyses(ctx, filters)
			results[i] = result{analyses: analyses, err: err}
		})
	}
	wg.Wait()

	var (
		opErrs []OperatorError
		match  *subdomainMatch
	)
	for i, r := range results {
		if r.err != nil {
			opErrs = append(opErrs, OperatorError{Operator: clients[i].Name(), Error: r.err.Error()})
			continue
		}
		if match == nil && len(r.analyses) > 0 {
			match = &subdomainMatch{client: clients[i], analysis: r.analyses[0]}
		}
	}
	return match, opErrs
}

// operatorAction is a function that performs an operation on an operator client
// for a given analysis. Used by routeOperatorAction and routeAdminOperatorAction
// to eliminate boilerplate in handlers that resolve an ID and forward to an operator.
type operatorAction func(ctx context.Context, client *operatorclient.Client, analysisID constants.AnalysisID) error

// routeOperatorAction resolves an external ID to an analysis ID, finds the
// operator running it, and invokes fn. Intended for user-facing handlers that
// receive an external ID via path param "id".
func (h *HTTPHandlers) routeOperatorAction(c echo.Context, fn operatorAction) error {
	ctx := c.Request().Context()
	externalID := constants.ExternalID(c.Param("id"))

	analysisID, err := h.apps.GetAnalysisIDByExternalID(ctx, externalID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return echo.NewHTTPError(http.StatusNotFound, "analysis not found for external ID")
		}
		log.Errorf("error looking up analysis for external ID %s: %v", externalID, err)
		return echo.NewHTTPError(http.StatusInternalServerError, "failed to look up analysis")
	}

	client, err := h.operatorClientForAnalysis(ctx, analysisID)
	if err != nil {
		log.Errorf("operator routing unavailable for analysis %s: %v", analysisID, err)
		return echo.NewHTTPError(http.StatusServiceUnavailable, "operator routing temporarily unavailable")
	}
	if client == nil {
		return echo.NewHTTPError(http.StatusNotFound, "no operator found for analysis")
	}

	return fn(ctx, client, analysisID)
}

// routeAdminOperatorAction finds the operator running the analysis identified
// by the constants.AnalysisIDLabel path param and invokes fn. Intended for admin handlers
// that receive an analysis ID directly.
func (h *HTTPHandlers) routeAdminOperatorAction(c echo.Context, fn operatorAction) error {
	ctx := c.Request().Context()
	analysisID := constants.AnalysisID(c.Param(constants.AnalysisIDLabel))

	client, err := h.operatorClientForAnalysis(ctx, analysisID)
	if err != nil {
		log.Errorf("operator routing unavailable for analysis %s: %v", analysisID, err)
		return echo.NewHTTPError(http.StatusServiceUnavailable, "operator routing temporarily unavailable")
	}
	if client == nil {
		return echo.NewHTTPError(http.StatusNotFound, "no operator found for analysis")
	}

	return fn(ctx, client, analysisID)
}

// operatorHTTPError maps an operator client error onto the response app-exposer
// returns. Statuses that describe the analysis or the request pass through and
// a missing suspend feature is 501. Any other operator status, such as a 401
// or 403 about app-exposer's own credentials, is a 502, and a failure to reach
// the operator is a 500.
func operatorHTTPError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, operatorclient.ErrSuspendNotSupported) {
		return echo.NewHTTPError(http.StatusNotImplemented, err.Error())
	}
	var se *operatorclient.HTTPStatusError
	if errors.As(err, &se) {
		switch se.StatusCode {
		case http.StatusBadRequest, http.StatusNotFound, http.StatusConflict, http.StatusUnprocessableEntity:
			return echo.NewHTTPError(se.StatusCode, se.Body)
		case http.StatusUnauthorized, http.StatusForbidden:
			log.Errorf("operator rejected app-exposer's request; its operator credentials are probably wrong, expired or missing the admin role: %v", err)
		default:
			log.Errorf("operator failed the request; check the operator's logs: %v", err)
		}
		return echo.NewHTTPError(http.StatusBadGateway, "the analysis's operator returned an error")
	}
	log.Errorf("operator request failed; the operator may be unreachable: %v", err)
	return echo.NewHTTPError(http.StatusInternalServerError, "failed to reach the analysis's operator")
}
