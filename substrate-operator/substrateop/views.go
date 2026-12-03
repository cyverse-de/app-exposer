package substrateop

import (
	"context"
	"errors"
	"net/http"
	"slices"

	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
	"github.com/cyverse-de/app-exposer/substrate-operator/state"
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
	if err := o.requireSynced(); err != nil {
		return err
	}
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
	cap.RunningAnalyses = o.countRunning()
	def := o.cfg.DefaultResources
	cap.MaxAnalyses = int(min(cap.AllocatableCPU/def.CPUMillicores, cap.AllocatableMemory/def.MemoryBytes))
	cap.AvailableSlots = int(max(0, min((cap.AllocatableCPU-cap.UsedCPU)/def.CPUMillicores, (cap.AllocatableMemory-cap.UsedMemory)/def.MemoryBytes)))
	return &cap, nil
}

// countRunning counts the analyses whose actors hold a worker.
func (o *Operator) countRunning() int {
	n := 0
	for _, e := range o.cache.List() {
		switch e.Actor.GetStatus().GetState() {
		case ateapi.ActorState_ACTOR_STATE_RESUMING, ateapi.ActorState_ACTOR_STATE_RUNNING, ateapi.ActorState_ACTOR_STATE_SUSPENDING:
			n++
		}
	}
	return n
}

// HandleList lists the cached analyses matching the v1 equality filters.
func (o *Operator) HandleList(c echo.Context) error {
	filters := make(map[string]string, len(c.QueryParams()))
	for k := range c.QueryParams() {
		if !slices.Contains(opapi.ListFilters, k) {
			return echo.NewHTTPError(http.StatusBadRequest, "unknown filter "+k)
		}
		filters[k] = c.QueryParam(k)
	}
	if err := o.requireSynced(); err != nil {
		return err
	}
	entries := o.cache.List()
	analyses := make([]opapi.Analysis, 0, len(entries))
	for _, e := range entries {
		if a := o.describe(&e.Record, e.Actor); a.Matches(filters) {
			analyses = append(analyses, a)
		}
	}
	return c.JSON(http.StatusOK, opapi.AnalysisList{Analyses: analyses})
}

// HandleGet describes one analysis.
func (o *Operator) HandleGet(c echo.Context) error {
	e, err := o.lookup(c)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, o.describe(&e.Record, e.Actor))
}

// HandleURLReady reports whether a browser request would reach the app.
func (o *Operator) HandleURLReady(c echo.Context) error {
	e, err := o.lookup(c)
	if err != nil {
		return err
	}
	a := o.describe(&e.Record, e.Actor)
	return c.JSON(http.StatusOK, opapi.URLReadyResponse{Ready: a.Ready, AccessURL: a.AccessURL})
}

// HandleInstances lists the analysis's one actor.
func (o *Operator) HandleInstances(c echo.Context) error {
	e, err := o.lookup(c)
	if err != nil {
		return err
	}
	instances := make([]opapi.Instance, 0, 1)
	if e.Actor != nil {
		s, message := state.AnalysisState(e.Actor)
		instances = append(instances, opapi.Instance{
			Name:    e.Record.Actor,
			State:   e.Actor.GetStatus().GetState().String(),
			Ready:   s == opapi.StateRunning,
			Message: message,
		})
	}
	return c.JSON(http.StatusOK, opapi.InstanceList{Instances: instances})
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
	if e, ok := o.cache.Get(rec.AnalysisID); ok {
		e.Record = *rec
		o.cache.Put(e)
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

// lookup returns the request's analysis from the cache. An analysis the cache
// doesn't have yet, such as one another replica launched since the last poll,
// is read live.
func (o *Operator) lookup(c echo.Context) (state.Entry, error) {
	if e, ok := o.cache.Get(opapi.AnalysisID(c.Param(opapi.AnalysisIDParam))); ok {
		return e, nil
	}
	ctx := c.Request().Context()
	rec, err := o.record(ctx, c)
	if err != nil {
		return state.Entry{}, err
	}
	actor, err := o.ate.GetActor(ctx, &ateapi.GetActorRequest{Actor: actorRef(rec)})
	if status.Code(err) == codes.NotFound {
		return state.Entry{Record: *rec}, nil
	}
	if err != nil {
		return state.Entry{}, ateError(err, "describing the analysis")
	}
	return state.Entry{Record: *rec, Actor: actor}, nil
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
