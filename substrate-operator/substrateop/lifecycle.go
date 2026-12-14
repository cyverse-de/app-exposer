package substrateop

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/cyverse-de/app-exposer/common"
	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
	"github.com/cyverse-de/app-exposer/substrate-operator/naming"
	"github.com/cyverse-de/app-exposer/substrate-operator/state"
	"github.com/cyverse-de/app-exposer/substrate-operator/store"
	"github.com/labstack/echo/v4"
	ateapi "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// deletePollInterval paces the wait for an actor to finish deleting before
// its template can go.
const deletePollInterval = 250 * time.Millisecond

// HandleLaunch creates an analysis's atespace, template and actor, then
// resumes the actor in the background. Every step tolerates AlreadyExists, so
// a retried launch picks up where a failed one stopped.
func (o *Operator) HandleLaunch(c echo.Context) error {
	ctx := c.Request().Context()
	var spec opapi.AnalysisSpec
	if err := c.Bind(&spec); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	if err := spec.Validate(); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	if spec.SpecVersion != opapi.CurrentSpecVersion {
		return echo.NewHTTPError(http.StatusUnprocessableEntity, fmt.Sprintf("spec version %d is not supported", spec.SpecVersion))
	}
	if f := spec.UnsupportedFeature(o.features()); f != "" {
		return echo.NewHTTPError(http.StatusUnprocessableEntity, "this operator does not support "+f+", which the analysis needs")
	}
	if err := o.requireSynced(); err != nil {
		return err
	}
	capacity, err := o.capacity(ctx)
	if err != nil {
		return ateError(err, "checking capacity")
	}
	if !capacity.HasCapacity() {
		return echo.NewHTTPError(http.StatusConflict, "no capacity for another analysis")
	}

	rec, err := o.launchRecord(ctx, &spec)
	if err != nil {
		return err
	}
	if err := ignoreExists(o.ate.CreateAtespace(ctx, &ateapi.CreateAtespaceRequest{
		Atespace: &ateapi.Atespace{Metadata: &ateapi.ResourceMetadata{Name: rec.Atespace}},
	})); err != nil {
		return ateError(err, "creating the user's atespace")
	}
	tmpl := o.actorTemplate(&spec, rec)
	_, err = o.ate.CreateActorTemplate(ctx, &ateapi.CreateActorTemplateRequest{ActorTemplate: tmpl})
	tmplCreated := err == nil
	switch {
	case status.Code(err) == codes.AlreadyExists:
		if err := o.checkRetriedTemplate(ctx, tmpl); err != nil {
			return err
		}
	case err != nil:
		return ateError(err, "creating the actor template")
	}
	// The record goes in before the actor, so a delete can always find what
	// a partial launch left behind.
	if err := o.store.Put(ctx, rec); err != nil {
		log.Errorf("launch of analysis %s could not store its record; this usually means the operator lacks RBAC on ConfigMaps: %v", rec.AnalysisID, err)
		if tmplCreated {
			o.undoTemplate(ctx, rec)
		}
		return echo.NewHTTPError(http.StatusInternalServerError, "storing the analysis record failed; see operator logs")
	}
	ref := actorRef(rec)
	actor, err := o.ate.CreateActor(ctx, &ateapi.CreateActorRequest{Actor: &ateapi.Actor{
		Metadata:      &ateapi.ResourceMetadata{Atespace: ref.Atespace, Name: ref.Name},
		ActorTemplate: &ateapi.ObjectRef{Atespace: rec.Atespace, Name: rec.Template},
	}})
	created := err == nil
	if err := ignoreExists(actor, err); err != nil {
		// A failed launch usually sends app-exposer to another operator, and
		// nothing deletes what this one left, so it's undone here unless an
		// earlier attempt's actor exists and may be in use.
		o.undoLaunchWithoutActor(ctx, rec)
		return ateError(err, "creating the actor")
	}
	// Substrate refuses all egress from an actor without a policy, which is
	// the default. An allowed actor's policy is created before its first
	// resume, so the app never starts without the egress it was promised.
	if spec.AllowHTTPEgress {
		if err := ignoreExists(o.ate.CreateActorEgressPolicy(ctx, &ateapi.CreateActorEgressPolicyRequest{
			Actor:        ref,
			EgressPolicy: egressPolicy(rec),
		})); err != nil {
			// The leader's redrive would start the actor without its policy,
			// and app-exposer tries another operator after a failed launch.
			// An actor an earlier attempt created may already be in use, so
			// only this attempt's own is undone.
			if created {
				o.undoLaunch(ctx, rec.AnalysisID)
			}
			return ateError(err, "creating the actor's egress policy")
		}
	}

	if a, err := o.ate.GetActor(ctx, &ateapi.GetActorRequest{Actor: ref}); err == nil {
		actor = a
	}
	// Cached before the resume starts, so the resume's result can't be
	// overwritten by this older view. Without an actor the entry would read
	// as stopping, so a failed describe leaves it to the next poll.
	if actor != nil {
		o.cache.Put(state.Entry{Record: *rec, Actor: actor})
	}
	o.ResumeInBackground(rec)
	// The analysis exists now, so the launch reports success even if the
	// describe failed: a 5xx would send the scheduler to another operator.
	return c.JSON(http.StatusCreated, o.describe(rec, actor))
}

// checkRetriedTemplate refuses a retried launch whose template differs from
// the one its first attempt created: templates are immutable, so the actor
// would silently run the old settings. The refusal is a 400, since app-exposer
// reads a 409 or 422 as a cue to try another operator, which would leave this
// attempt's analysis behind.
func (o *Operator) checkRetriedTemplate(ctx context.Context, want *ateapi.ActorTemplate) error {
	m := want.GetMetadata()
	got, err := o.ate.GetActorTemplate(ctx, &ateapi.GetActorTemplateRequest{
		ActorTemplate: &ateapi.ObjectRef{Atespace: m.GetAtespace(), Name: m.GetName()},
	})
	if err != nil {
		return ateError(err, "reading the existing actor template")
	}
	if !proto.Equal(templateSettings(got), templateSettings(want)) {
		log.Warnf("refused a retried launch of template %s/%s, as its spec differs from the first attempt's; the app's image, resources or arguments probably changed in between, or Substrate now fills in a default the operator doesn't set", m.GetAtespace(), m.GetName())
		return echo.NewHTTPError(http.StatusBadRequest, "the analysis was first launched with different settings; delete it before launching it again")
	}
	return nil
}

// templateSettings is t without what Substrate fills in.
func templateSettings(t *ateapi.ActorTemplate) *ateapi.ActorTemplate {
	s := proto.CloneOf(t)
	s.Metadata, s.Status = nil, nil
	return s
}

// undoLaunchWithoutActor undoes a failed launch whose actor doesn't exist.
// One that does exist, or can't be checked, is left for a delete.
func (o *Operator) undoLaunchWithoutActor(ctx context.Context, rec *store.Record) {
	_, err := o.ate.GetActor(ctx, &ateapi.GetActorRequest{Actor: actorRef(rec)})
	if status.Code(err) != codes.NotFound {
		return
	}
	o.undoLaunch(ctx, rec.AnalysisID)
}

// undoTemplate deletes the template of a launch that failed before storing
// its record, since no delete could find it afterwards.
func (o *Operator) undoTemplate(ctx context.Context, rec *store.Record) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), o.cfg.ResumeTimeout)
	defer cancel()
	if err := ignoreNotFound(o.ate.DeleteActorTemplate(ctx, &ateapi.DeleteActorTemplateRequest{
		ActorTemplate: &ateapi.ObjectRef{Atespace: rec.Atespace, Name: rec.Template},
	})); err != nil {
		log.Errorf("cleaning up the template of failed launch %s failed, so template %s/%s is left behind; this usually means Substrate is unavailable, and it must be deleted by hand: %v", rec.AnalysisID, rec.Atespace, rec.Template, err)
	}
}

// undoLaunch deletes what a failed launch left, even if the request is gone.
func (o *Operator) undoLaunch(ctx context.Context, id opapi.AnalysisID) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), o.cfg.ResumeTimeout)
	defer cancel()
	if err := o.remove(ctx, id); err != nil {
		log.Errorf("cleaning up the failed launch of analysis %s failed, so its actor may still be started without egress; delete the analysis to finish: %v", id, err)
	}
}

// launchRecord builds the record for a new analysis, keeping the creation
// time and permissions of one a previous attempt stored.
func (o *Operator) launchRecord(ctx context.Context, spec *opapi.AnalysisSpec) (*store.Record, error) {
	owner := spec.Submitter
	if !strings.HasSuffix(owner, o.cfg.UserSuffix) {
		owner += o.cfg.UserSuffix
	}
	rec := &store.Record{
		AnalysisID:   spec.AnalysisID,
		ExternalID:   spec.ExternalID,
		UserID:       spec.UserID,
		Username:     spec.Submitter,
		AppID:        spec.AppID,
		AppName:      spec.AppName,
		AnalysisName: spec.JobName,
		Subdomain:    common.Subdomain(spec.UserID, string(spec.ExternalID)),
		CreatedAt:    time.Now().UTC(),
		Atespace:     naming.Atespace(spec.UserID),
		Actor:        naming.Actor(string(spec.ExternalID)),
		Template:     naming.Template(string(spec.ExternalID)),
		AllowedUsers: []string{owner},
		Resources:    o.grantedResources(spec.Resources),
		AppPort:      spec.Container.Ports[0],
	}
	if spec.Suspend != nil {
		rec.IdleTimeoutSeconds = &spec.Suspend.IdleTimeoutSeconds
	}

	prev, err := o.store.Get(ctx, spec.AnalysisID)
	var nf *store.NotFoundError
	switch {
	case errors.As(err, &nf):
	case err != nil:
		log.Errorf("launch of analysis %s could not read an earlier record; this usually means the k8s API is unavailable: %v", spec.AnalysisID, err)
		return nil, echo.NewHTTPError(http.StatusInternalServerError, "reading the analysis record failed; see operator logs")
	default:
		rec.CreatedAt, rec.AllowedUsers = prev.CreatedAt, prev.AllowedUsers
	}
	return rec, nil
}

// HandleDelete deletes an analysis; deleting one that doesn't exist succeeds.
func (o *Operator) HandleDelete(c echo.Context) error {
	if err := o.remove(c.Request().Context(), opapi.AnalysisID(c.Param(opapi.AnalysisIDParam))); err != nil {
		return err
	}
	return c.NoContent(http.StatusNoContent)
}

// remove deletes the actor, then its template, then the record. A failure
// leaves the record, so a retry knows what is left to delete.
func (o *Operator) remove(ctx context.Context, id opapi.AnalysisID) error {
	rec, err := o.store.Get(ctx, id)
	var nf *store.NotFoundError
	if errors.As(err, &nf) {
		return nil
	}
	if err != nil {
		log.Errorf("delete of analysis %s could not read its record; this usually means the k8s API is unavailable: %v", id, err)
		return echo.NewHTTPError(http.StatusInternalServerError, "reading the analysis record failed; see operator logs")
	}

	ref := actorRef(rec)
	if err := ignoreNotFound(o.ate.DeleteActor(ctx, &ateapi.DeleteActorRequest{Actor: ref})); err != nil {
		return ateError(err, "deleting the actor")
	}
	if err := o.waitForActorGone(ctx, ref); err != nil {
		return ateError(err, "waiting for the actor to be deleted")
	}
	if err := ignoreNotFound(o.ate.DeleteActorTemplate(ctx, &ateapi.DeleteActorTemplateRequest{
		ActorTemplate: &ateapi.ObjectRef{Atespace: rec.Atespace, Name: rec.Template},
	})); err != nil {
		return ateError(err, "deleting the actor template")
	}
	if err := o.store.Delete(ctx, id); err != nil {
		log.Errorf("analysis %s was deleted but its record was not; a retry will finish it: %v", id, err)
		return echo.NewHTTPError(http.StatusInternalServerError, "deleting the analysis record failed; see operator logs")
	}
	o.cache.Remove(id)
	return nil
}

// waitForActorGone polls until the actor has left DELETING, since its
// template can't be deleted while the actor exists.
func (o *Operator) waitForActorGone(ctx context.Context, ref *ateapi.ObjectRef) error {
	for {
		_, err := o.ate.GetActor(ctx, &ateapi.GetActorRequest{Actor: ref})
		if status.Code(err) == codes.NotFound {
			return nil
		}
		if err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(deletePollInterval):
		}
	}
}

// HandleSuspend checkpoints a running analysis. The suspend is asynchronous:
// it returns once the snapshot is on the node, and uploads in the background.
func (o *Operator) HandleSuspend(c echo.Context) error {
	ctx := c.Request().Context()
	rec, err := o.record(ctx, c)
	if err != nil {
		return err
	}
	resp, err := o.ate.SuspendActor(ctx, &ateapi.SuspendActorRequest{
		Actor:   actorRef(rec),
		Options: &ateapi.SuspendOptions{Mode: ateapi.DurabilityMode_DURABILITY_MODE_ASYNCHRONOUS},
	})
	if err != nil {
		return ateError(err, "suspending")
	}
	o.cache.Put(state.Entry{Record: *rec, Actor: resp.GetActor()})
	return c.NoContent(http.StatusAccepted)
}

// HandleResume restores a suspended analysis in the background, clearing any
// resume hold first: the DE only resumes a held analysis once it may run.
func (o *Operator) HandleResume(c echo.Context) error {
	ctx := c.Request().Context()
	rec, err := o.record(ctx, c)
	if err != nil {
		return err
	}
	actor, err := o.ate.GetActor(ctx, &ateapi.GetActorRequest{Actor: actorRef(rec)})
	if err != nil {
		return ateError(err, "resuming")
	}
	switch actor.GetStatus().GetState() {
	case ateapi.ActorState_ACTOR_STATE_CRASHED, ateapi.ActorState_ACTOR_STATE_DELETING:
		s, _ := state.AnalysisState(actor)
		return echo.NewHTTPError(http.StatusConflict, "the analysis can't be resumed from state "+string(s))
	}
	if rec.ResumeHold != "" {
		if err := o.store.SetResumeHold(ctx, rec.AnalysisID, ""); err != nil {
			log.Errorf("clearing the resume hold on analysis %s failed, so it wasn't resumed; this usually means the k8s API is unavailable: %v", rec.AnalysisID, err)
			return echo.NewHTTPError(http.StatusInternalServerError, "clearing the analysis's resume hold failed; see operator logs")
		}
		log.Infof("cleared the %q resume hold on analysis %s", rec.ResumeHold, rec.AnalysisID)
		rec.ResumeHold = ""
	}
	o.ResumeInBackground(rec)
	return c.NoContent(http.StatusAccepted)
}

// HandleResumeHold keeps user traffic from resuming the analysis until the
// API resumes it. The hold is on the analysis's record, so every replica's
// edge honors it.
func (o *Operator) HandleResumeHold(c echo.Context) error {
	ctx := c.Request().Context()
	id := opapi.AnalysisID(c.Param(opapi.AnalysisIDParam))
	err := o.store.SetResumeHold(ctx, id, store.ResumeHoldTimeLimit)
	var nf *store.NotFoundError
	if errors.As(err, &nf) {
		return echo.NewHTTPError(http.StatusNotFound, "analysis not found")
	}
	if err != nil {
		log.Errorf("holding analysis %s failed; this usually means the k8s API is unavailable: %v", id, err)
		return echo.NewHTTPError(http.StatusInternalServerError, "holding the analysis failed; see operator logs")
	}
	log.Infof("analysis %s is held: user traffic won't resume it until the API does", id)
	return c.NoContent(http.StatusNoContent)
}

// ResumeInBackground resumes the actor without holding the request open: a
// first boot includes pulling the image, which can take minutes. A resume
// already in flight for the analysis makes this a no-op.
func (o *Operator) ResumeInBackground(rec *store.Record) {
	if _, inFlight := o.resuming.LoadOrStore(rec.AnalysisID, struct{}{}); inFlight {
		return
	}
	r := *rec
	o.background("resuming analysis "+string(r.AnalysisID), func(ctx context.Context) error {
		defer o.resuming.Delete(r.AnalysisID)
		resp, err := o.ate.ResumeActor(ctx, &ateapi.ResumeActorRequest{Actor: actorRef(&r)})
		if err != nil {
			return err
		}
		o.cache.Update(state.Entry{Record: r, Actor: resp.GetActor()})
		return nil
	})
}

func actorRef(r *store.Record) *ateapi.ObjectRef {
	return &ateapi.ObjectRef{Atespace: r.Atespace, Name: r.Actor}
}

// ignoreExists drops an AlreadyExists error from a create call.
func ignoreExists[T any](_ T, err error) error {
	if status.Code(err) == codes.AlreadyExists {
		return nil
	}
	return err
}

// ignoreNotFound drops a NotFound error from a delete call.
func ignoreNotFound[T any](_ T, err error) error {
	if status.Code(err) == codes.NotFound {
		return nil
	}
	return err
}
