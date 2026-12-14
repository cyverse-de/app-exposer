package httphandlers

import (
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/cyverse-de/app-exposer/db"
	"github.com/cyverse-de/app-exposer/operatorclient"
	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/lib/pq"
)

// OperatorCapacity contains the capacity status of an operator or an error
// if it could not be reached.
type OperatorCapacity struct {
	Operator string                           `json:"operator"`
	Capacity *operatorclient.CapacityResponse `json:"capacity,omitempty"`
	Error    string                           `json:"error,omitempty"`
}

// AdminOperatorsHandler lists all operators registered in the database,
// returning each operator's id, name, URL, TLS skip-verify flag, and
// priority. The id is included so admin clients can address an operator by
// its stable UUID for PATCH/DELETE operations.
//
//	@ID				admin-list-operators
//	@Summary		Lists registered operators
//	@Description	Returns id, name, URL, tls_skip_verify, and priority for all operators in the database.
//	@Produce		json
//	@Success		200	{array}		operatorclient.OperatorAdminSummary
//	@Failure		500	{object}	common.ErrorResponse
//	@Router			/vice/admin/operators [get]
func (h *HTTPHandlers) AdminOperatorsHandler(c echo.Context) error {
	ctx := c.Request().Context()

	ops, err := h.db.ListOperatorAdminSummaries(ctx)
	if err != nil {
		log.Errorf("failed to list operators: %v", err)
		return echo.NewHTTPError(http.StatusInternalServerError, "failed to list operators")
	}

	return c.JSON(http.StatusOK, ops)
}

// AdminOperatorCapacitiesHandler returns the live capacity status of all
// configured operators by querying each one in parallel.
//
//	@ID				admin-operator-capacities
//	@Summary		Returns operator capacities
//	@Description	Queries each configured operator's capacity endpoint in parallel and returns the results.
//	@Produce		json
//	@Success		200	{array}		OperatorCapacity
//	@Failure		500	{object}	common.ErrorResponse
//	@Router			/vice/admin/operators/capacities [get]
func (h *HTTPHandlers) AdminOperatorCapacitiesHandler(c echo.Context) error {
	if h.scheduler == nil {
		return echo.NewHTTPError(http.StatusServiceUnavailable, "operator scheduler not configured")
	}

	ctx := c.Request().Context()
	clients := h.scheduler.Clients()

	results := make([]OperatorCapacity, len(clients))
	var wg sync.WaitGroup

	for i, client := range clients {
		wg.Add(1)
		go func(idx int, cl *operatorclient.Client) {
			defer wg.Done()
			capResp, err := cl.Capacity(ctx)
			status := OperatorCapacity{Operator: cl.Name()}
			if err != nil {
				status.Error = err.Error()
			} else {
				status.Capacity = capResp
			}
			results[idx] = status
		}(i, client)
	}
	wg.Wait()

	return c.JSON(http.StatusOK, results)
}

// validateOperatorFields validates the optional name, url, and base_url for
// an operator request. nil pointers indicate the field is absent (a valid
// state for a partial update); non-nil pointers are validated against the
// same rules the operators table's CHECK and UNIQUE constraints enforce —
// non-whitespace text, and for the URL fields an HTTP(S) URL with a host.
// Uniqueness is checked at the DB layer rather than here. Requiredness (e.g.
// base_url at create time) is enforced by the calling handler, not here.
func validateOperatorFields(name, urlStr, baseURL *string) error {
	if name != nil && strings.TrimSpace(*name) == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "name must not be empty or whitespace")
	}
	if err := validateHTTPURL("url", urlStr); err != nil {
		return err
	}
	return validateHTTPURL("base_url", baseURL)
}

// validateHTTPURL checks that a non-nil pointer holds a non-whitespace
// HTTP(S) URL with a host. A nil pointer (absent field) is valid.
func validateHTTPURL(field string, urlStr *string) error {
	if urlStr == nil {
		return nil
	}
	if strings.TrimSpace(*urlStr) == "" {
		return echo.NewHTTPError(http.StatusBadRequest, field+" must not be empty or whitespace")
	}
	parsed, err := url.Parse(*urlStr)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return echo.NewHTTPError(http.StatusBadRequest, field+" must be a valid HTTP(S) URL")
	}
	return nil
}

// operatorWriteError maps an InsertOperator/UpdateOperatorByID error to the
// appropriate HTTP status. UNIQUE-constraint violations (SQLSTATE 23505)
// from name- or url-collisions become 409 Conflict; everything else is a
// 500. Callers handle sql.ErrNoRows separately because only update can
// return it.
func operatorWriteError(operation string, identifier string, err error) error {
	var pqErr *pq.Error
	if errors.As(err, &pqErr) && pqErr.Code == "23505" {
		log.Warnf("%s operator %q rejected by unique constraint: %v", operation, identifier, err)
		return echo.NewHTTPError(http.StatusConflict, "operator with that name or url already exists")
	}
	log.Errorf("failed to %s operator %q: %v", operation, identifier, err)
	return echo.NewHTTPError(http.StatusInternalServerError, "failed to "+operation+" operator")
}

// CreateOperatorHandler adds a new operator to the database. The response
// echoes the persisted row's id alongside the public config fields so
// callers can address the new operator by id (e.g., for a follow-up PATCH
// or DELETE) without a separate list call.
//
//	@ID				admin-create-operator
//	@Summary		Creates a new operator
//	@Description	Adds a new operator to the database. Returns the new row including its server-assigned UUID.
//	@Accept			json
//	@Produce		json
//	@Param			body	body		operatorclient.OperatorConfig	true	"Operator to create"
//	@Success		201		{object}	operatorclient.OperatorAdminSummary
//	@Failure		400		{object}	common.ErrorResponse
//	@Failure		409		{object}	common.ErrorResponse
//	@Failure		500		{object}	common.ErrorResponse
//	@Router			/vice/admin/operators [post]
func (h *HTTPHandlers) CreateOperatorHandler(c echo.Context) error {
	ctx := c.Request().Context()

	// The request body uses operatorclient.OperatorConfig because clients
	// don't supply an id at create time — id is server-assigned. The
	// response shape (OperatorAdminSummary) carries the new id back.
	var req operatorclient.OperatorConfig
	if err := c.Bind(&req); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}

	// name, url, and base_url are all required at create time. base_url is a
	// pointer (nullable column), so its presence is checked explicitly here;
	// name and url are value types and always "present". Format/whitespace
	// validation is left to validateOperatorFields so the error messages
	// stay consistent across all three fields.
	if req.BaseURL == nil {
		return echo.NewHTTPError(http.StatusBadRequest, "base_url is required")
	}
	if err := validateOperatorFields(&req.Name, &req.URL, req.BaseURL); err != nil {
		return err
	}

	op := &db.Operator{
		Name:          req.Name,
		URL:           req.URL,
		TLSSkipVerify: req.TLSSkipVerify,
		Priority:      req.Priority,
		BaseURL:       req.BaseURL,
	}

	created, err := h.db.InsertOperator(ctx, op)
	if err != nil {
		return operatorWriteError("insert", req.Name, err)
	}

	// Project to the admin-summary shape, dropping timestamps and
	// reconciliation state.
	return c.JSON(http.StatusCreated, created.ToOperatorAdminSummary())
}

// UpdateOperatorHandler applies a partial update to the operator with the
// given UUID. The path identifies the row by id rather than name so that
// renames don't break the path semantics: PATCH targets the same row even
// if the name field is being changed in the body.
//
//	@ID				admin-update-operator
//	@Summary		Updates an operator
//	@Description	Partial update of an operator identified by UUID. Only fields supplied in the body are changed. The response carries the row's id alongside the updated fields, mirroring the create endpoint.
//	@Accept			json
//	@Produce		json
//	@Param			id		path		string									true	"Operator UUID"
//	@Param			body	body		operatorclient.UpdateOperatorRequest	true	"Fields to update"
//	@Success		200		{object}	operatorclient.OperatorAdminSummary
//	@Failure		400		{object}	common.ErrorResponse
//	@Failure		404		{object}	common.ErrorResponse
//	@Failure		409		{object}	common.ErrorResponse
//	@Failure		500		{object}	common.ErrorResponse
//	@Router			/vice/admin/operators/id/{id} [patch]
func (h *HTTPHandlers) UpdateOperatorHandler(c echo.Context) error {
	ctx := c.Request().Context()

	idStr := c.Param("id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "id must be a valid UUID")
	}

	var req operatorclient.UpdateOperatorRequest
	if err := c.Bind(&req); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}

	if req.Name == nil && req.URL == nil && req.TLSSkipVerify == nil && req.Priority == nil &&
		req.BaseURL == nil && req.AcceptingLaunches == nil && req.Deactivated == nil {
		return echo.NewHTTPError(http.StatusBadRequest, "request body must update at least one field")
	}

	if err := validateOperatorFields(req.Name, req.URL, req.BaseURL); err != nil {
		return err
	}

	updated, err := h.db.UpdateOperatorByID(ctx, id, db.OperatorUpdate{
		Name:              req.Name,
		URL:               req.URL,
		TLSSkipVerify:     req.TLSSkipVerify,
		Priority:          req.Priority,
		BaseURL:           req.BaseURL,
		AcceptingLaunches: req.AcceptingLaunches,
		Deactivated:       req.Deactivated,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return echo.NewHTTPError(http.StatusNotFound, "operator not found")
	}
	if err != nil {
		return operatorWriteError("update", idStr, err)
	}

	return c.JSON(http.StatusOK, updated.ToOperatorAdminSummary())
}

// DeleteOperatorHandler deletes an operator by UUID. The operation is
// idempotent for operators with no associated jobs: deleting a non-existent
// operator returns 200. Deleting an operator that still has jobs referencing
// it will fail due to the jobs.operator_id ON DELETE RESTRICT FK.
//
//	@ID				admin-delete-operator
//	@Summary		Deletes an operator by id
//	@Description	Removes the operator with the given UUID. Succeeds silently if the operator does not exist. Fails if jobs still reference the operator.
//	@Param			id	path	string	true	"Operator UUID"
//	@Success		200
//	@Failure		400	{object}	common.ErrorResponse
//	@Failure		500	{object}	common.ErrorResponse
//	@Router			/vice/admin/operators/id/{id} [delete]
func (h *HTTPHandlers) DeleteOperatorHandler(c echo.Context) error {
	ctx := c.Request().Context()

	idStr := c.Param("id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "id must be a valid UUID")
	}

	if err := h.db.DeleteOperatorByID(ctx, id); err != nil {
		log.Errorf("failed to delete operator %q: %v", idStr, err)
		return echo.NewHTTPError(http.StatusInternalServerError, "failed to delete operator")
	}

	return c.NoContent(http.StatusOK)
}
