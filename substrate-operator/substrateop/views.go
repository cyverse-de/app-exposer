package substrateop

import (
	"context"
	"errors"
	"net/http"
	"slices"

	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
	"github.com/cyverse-de/app-exposer/substrate-operator/naming"
	"github.com/cyverse-de/app-exposer/substrate-operator/store"
	"github.com/labstack/echo/v4"
	ateapi "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// HandleInfo describes this operator's contract version and features.
func (o *Operator) HandleInfo(c echo.Context) error {
	return c.JSON(http.StatusOK, opapi.Info{
		APIVersion:   opapi.APIVersion,
		OperatorKind: opapi.OperatorKindSubstrate,
		SpecVersions: []int{opapi.CurrentSpecVersion},
		BaseURL:      o.cfg.FrontendBaseURL,
		ClusterName:  o.cfg.ClusterName,
		Features:     o.features(),
	})
}

// HandleCapacity reports worker capacity and how many more default-sized
// analyses fit. Suspended analyses hold no worker, so they don't count.
func (o *Operator) HandleCapacity(c echo.Context) error {
	capacity, err := o.capacity(c.Request().Context())
	if err != nil {
		return ateError(err, "reading capacity")
	}
	return c.JSON(http.StatusOK, capacity)
}

func (o *Operator) capacity(ctx context.Context) (*opapi.Capacity, error) {
	var cap opapi.Capacity
	err := paginate(func(token string) (string, error) {
		resp, err := o.ate.ListWorkers(ctx, &ateapi.ListWorkersRequest{Options: &ateapi.ListOptions{PageToken: token}})
		if err != nil {
			return "", err
		}
		for _, w := range resp.GetWorkers() {
			if !matchesSelector(w.GetLabels(), o.cfg.WorkerSelector) {
				continue
			}
			total, used := w.GetStatus().GetCapacity(), w.GetStatus().GetAllocated()
			cap.AllocatableCPU += total.GetCpuMillicores()
			cap.AllocatableMemory += total.GetMemoryBytes()
			cap.UsedCPU += used.GetCpuMillicores()
			cap.UsedMemory += used.GetMemoryBytes()
		}
		return resp.GetNextPageToken(), nil
	})
	if err != nil {
		return nil, err
	}
	if cap.RunningAnalyses, err = o.countRunning(ctx); err != nil {
		return nil, err
	}
	def := o.cfg.DefaultResources
	cap.MaxAnalyses = int(min(cap.AllocatableCPU/def.CPUMillicores, cap.AllocatableMemory/def.MemoryBytes))
	cap.AvailableSlots = int(max(0, min((cap.AllocatableCPU-cap.UsedCPU)/def.CPUMillicores, (cap.AllocatableMemory-cap.UsedMemory)/def.MemoryBytes)))
	return &cap, nil
}

// countRunning counts the operator's actors that hold a worker.
func (o *Operator) countRunning(ctx context.Context) (int, error) {
	n := 0
	err := paginate(func(token string) (string, error) {
		resp, err := o.ate.ListActors(ctx, &ateapi.ListActorsRequest{Options: &ateapi.ListOptions{PageToken: token}})
		if err != nil {
			return "", err
		}
		for _, a := range resp.GetActors() {
			if !naming.IsManaged(a.GetMetadata().GetAtespace(), a.GetMetadata().GetName()) {
				continue
			}
			switch a.GetStatus().GetState() {
			case ateapi.ActorState_ACTOR_STATE_RESUMING, ateapi.ActorState_ACTOR_STATE_RUNNING, ateapi.ActorState_ACTOR_STATE_SUSPENDING:
				n++
			}
		}
		return resp.GetNextPageToken(), nil
	})
	return n, err
}

// HandleList lists analyses matching the v1 equality filters. It reads one
// actor listing per user in the result.
func (o *Operator) HandleList(c echo.Context) error {
	ctx := c.Request().Context()
	filters := make(map[string]string, len(c.QueryParams()))
	for k := range c.QueryParams() {
		if !slices.Contains(opapi.ListFilters, k) {
			return echo.NewHTTPError(http.StatusBadRequest, "unknown filter "+k)
		}
		filters[k] = c.QueryParam(k)
	}
	records, err := o.store.List(ctx)
	if err != nil {
		log.Errorf("listing analysis records failed; this usually means the k8s API is unavailable: %v", err)
		return echo.NewHTTPError(http.StatusInternalServerError, "listing analyses failed; see operator logs")
	}

	analyses := make([]opapi.Analysis, 0, len(records))
	actors := map[string]map[string]*ateapi.Actor{}
	for i := range records {
		r := &records[i]
		described := o.describe(r, nil)
		if !described.Matches(filters) {
			continue
		}
		if _, ok := actors[r.Atespace]; !ok {
			if actors[r.Atespace], err = o.listActors(ctx, r.Atespace); err != nil {
				return ateError(err, "listing analyses")
			}
		}
		analyses = append(analyses, o.describe(r, actors[r.Atespace][r.Actor]))
	}
	return c.JSON(http.StatusOK, opapi.AnalysisList{Analyses: analyses})
}

// listActors returns an atespace's actors by name.
func (o *Operator) listActors(ctx context.Context, atespace string) (map[string]*ateapi.Actor, error) {
	byName := map[string]*ateapi.Actor{}
	err := paginate(func(token string) (string, error) {
		resp, err := o.ate.ListActors(ctx, &ateapi.ListActorsRequest{Atespace: atespace, Options: &ateapi.ListOptions{PageToken: token}})
		if err != nil {
			return "", err
		}
		for _, a := range resp.GetActors() {
			byName[a.GetMetadata().GetName()] = a
		}
		return resp.GetNextPageToken(), nil
	})
	return byName, err
}

// HandleGet describes one analysis.
func (o *Operator) HandleGet(c echo.Context) error {
	ctx := c.Request().Context()
	rec, actor, err := o.recordAndActor(ctx, c)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, o.describe(rec, actor))
}

// HandleURLReady reports whether a browser request would reach the app.
func (o *Operator) HandleURLReady(c echo.Context) error {
	ctx := c.Request().Context()
	rec, actor, err := o.recordAndActor(ctx, c)
	if err != nil {
		return err
	}
	a := o.describe(rec, actor)
	return c.JSON(http.StatusOK, opapi.URLReadyResponse{Ready: a.Ready, AccessURL: a.AccessURL})
}

// HandleInstances lists the analysis's one actor.
func (o *Operator) HandleInstances(c echo.Context) error {
	ctx := c.Request().Context()
	rec, actor, err := o.recordAndActor(ctx, c)
	if err != nil {
		return err
	}
	instances := make([]opapi.Instance, 0, 1)
	if actor != nil {
		state, message := analysisState(actor)
		instances = append(instances, opapi.Instance{
			Name:    rec.Actor,
			State:   actor.GetStatus().GetState().String(),
			Ready:   state == opapi.StateRunning,
			Message: message,
		})
	}
	return c.JSON(http.StatusOK, opapi.InstanceList{Instances: instances})
}

// HandleLogs validates the component. Serving worker logs comes later.
func (o *Operator) HandleLogs(c echo.Context) error {
	switch c.QueryParam(opapi.LogsComponent) {
	case "", opapi.ComponentApp, opapi.ComponentTransfers:
		return notImplemented(c)
	default:
		return echo.NewHTTPError(http.StatusBadRequest, "unknown log component "+c.QueryParam(opapi.LogsComponent))
	}
}

// HandleGetPermissions returns the users allowed to reach the analysis.
func (o *Operator) HandleGetPermissions(c echo.Context) error {
	rec, err := o.record(c.Request().Context(), c)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, opapi.Permissions{AllowedUsers: rec.AllowedUsers})
}

// HandlePutPermissions replaces the users allowed to reach the analysis.
func (o *Operator) HandlePutPermissions(c echo.Context) error {
	ctx := c.Request().Context()
	var perms opapi.Permissions
	if err := c.Bind(&perms); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	rec, err := o.record(ctx, c)
	if err != nil {
		return err
	}
	rec.AllowedUsers = perms.AllowedUsers
	if err := o.store.Put(ctx, rec); err != nil {
		log.Errorf("updating permissions for analysis %s failed; this usually means the k8s API is unavailable: %v", rec.AnalysisID, err)
		return echo.NewHTTPError(http.StatusInternalServerError, "updating permissions failed; see operator logs")
	}
	return c.JSON(http.StatusOK, opapi.Permissions{AllowedUsers: rec.AllowedUsers})
}

// record loads the record for the request's analysis, or returns a 404.
func (o *Operator) record(ctx context.Context, c echo.Context) (*store.Record, error) {
	id := opapi.AnalysisID(c.Param(opapi.AnalysisIDParam))
	rec, err := o.store.Get(ctx, id)
	var nf *store.NotFoundError
	if errors.As(err, &nf) {
		return nil, echo.NewHTTPError(http.StatusNotFound, "analysis not found")
	}
	if err != nil {
		log.Errorf("reading the record for analysis %s failed; this usually means the k8s API is unavailable: %v", id, err)
		return nil, echo.NewHTTPError(http.StatusInternalServerError, "reading the analysis record failed; see operator logs")
	}
	return rec, nil
}

// recordAndActor loads the request's analysis and its actor. The actor is nil
// when it is already gone.
func (o *Operator) recordAndActor(ctx context.Context, c echo.Context) (*store.Record, *ateapi.Actor, error) {
	rec, err := o.record(ctx, c)
	if err != nil {
		return nil, nil, err
	}
	actor, err := o.ate.GetActor(ctx, &ateapi.GetActorRequest{Actor: actorRef(rec)})
	if status.Code(err) == codes.NotFound {
		return rec, nil, nil
	}
	if err != nil {
		return nil, nil, ateError(err, "describing the analysis")
	}
	return rec, actor, nil
}

// paginate calls page with each page token until it returns an empty one.
func paginate(page func(token string) (next string, err error)) error {
	token := ""
	for {
		next, err := page(token)
		if err != nil || next == "" {
			return err
		}
		token = next
	}
}

// matchesSelector reports whether labels has every key and value in selector.
func matchesSelector(labels, selector map[string]string) bool {
	for k, v := range selector {
		if labels[k] != v {
			return false
		}
	}
	return true
}
