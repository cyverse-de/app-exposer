// Package atefake is an in-memory ateapi.ControlClient for tests. It models
// the RPCs substrate-operator uses and the parts of their semantics it relies
// on: NotFound and AlreadyExists codes, actor states, and worker capacity.
package atefake

import (
	"context"
	"sync"

	ateapi "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Control is the fake. Calling an RPC it doesn't model panics through the
// embedded nil interface, which flags new dependencies in tests.
type Control struct {
	ateapi.ControlClient

	mu        sync.Mutex
	atespaces map[string]bool
	templates map[string]*ateapi.ActorTemplate
	actors    map[string]*ateapi.Actor
	policies  map[string]*ateapi.EgressPolicy
	workers   []*ateapi.Worker
	policyErr error
	actorErr  error
}

// FailActors makes CreateActor return err; nil restores it.
func (f *Control) FailActors(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.actorErr = err
}

// FailEgressPolicies makes CreateActorEgressPolicy return err; nil restores it.
func (f *Control) FailEgressPolicies(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.policyErr = err
}

// New returns a fake with the given workers.
func New(workers ...*ateapi.Worker) *Control {
	return &Control{
		atespaces: map[string]bool{},
		templates: map[string]*ateapi.ActorTemplate{},
		actors:    map[string]*ateapi.Actor{},
		policies:  map[string]*ateapi.EgressPolicy{},
		workers:   workers,
	}
}

func key(atespace, name string) string { return atespace + "/" + name }

// Actor returns a copy of the named actor, or nil.
func (f *Control) Actor(atespace, name string) *ateapi.Actor {
	f.mu.Lock()
	defer f.mu.Unlock()
	if a, ok := f.actors[key(atespace, name)]; ok {
		return proto.CloneOf(a)
	}
	return nil
}

// Template returns a copy of the named template, or nil.
func (f *Control) Template(atespace, name string) *ateapi.ActorTemplate {
	f.mu.Lock()
	defer f.mu.Unlock()
	if t, ok := f.templates[key(atespace, name)]; ok {
		return proto.CloneOf(t)
	}
	return nil
}

// EgressPolicy returns a copy of the named actor's egress policy, or nil.
func (f *Control) EgressPolicy(atespace, name string) *ateapi.EgressPolicy {
	f.mu.Lock()
	defer f.mu.Unlock()
	if p, ok := f.policies[key(atespace, name)]; ok {
		return proto.CloneOf(p)
	}
	return nil
}

// SetState forces an actor's state, e.g. to simulate a crash.
func (f *Control) SetState(atespace, name string, s ateapi.ActorState) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if a, ok := f.actors[key(atespace, name)]; ok {
		a.Status.State = s
		a.Metadata.UpdateTime = timestamppb.Now()
	}
}

func (f *Control) CreateAtespace(_ context.Context, r *ateapi.CreateAtespaceRequest, _ ...grpc.CallOption) (*ateapi.Atespace, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	name := r.GetAtespace().GetMetadata().GetName()
	if f.atespaces[name] {
		return nil, status.Errorf(codes.AlreadyExists, "atespace %s exists", name)
	}
	f.atespaces[name] = true
	return r.GetAtespace(), nil
}

func (f *Control) GetActorTemplate(_ context.Context, r *ateapi.GetActorTemplateRequest, _ ...grpc.CallOption) (*ateapi.ActorTemplate, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	k := key(r.GetActorTemplate().GetAtespace(), r.GetActorTemplate().GetName())
	t, ok := f.templates[k]
	if !ok {
		return nil, status.Errorf(codes.NotFound, "template %s not found", k)
	}
	return proto.CloneOf(t), nil
}

func (f *Control) CreateActorTemplate(_ context.Context, r *ateapi.CreateActorTemplateRequest, _ ...grpc.CallOption) (*ateapi.ActorTemplate, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	m := r.GetActorTemplate().GetMetadata()
	if !f.atespaces[m.GetAtespace()] {
		return nil, status.Errorf(codes.NotFound, "atespace %s not found", m.GetAtespace())
	}
	k := key(m.GetAtespace(), m.GetName())
	if _, ok := f.templates[k]; ok {
		return nil, status.Errorf(codes.AlreadyExists, "template %s exists", k)
	}
	f.templates[k] = proto.CloneOf(r.GetActorTemplate())
	return r.GetActorTemplate(), nil
}

func (f *Control) DeleteActorTemplate(_ context.Context, r *ateapi.DeleteActorTemplateRequest, _ ...grpc.CallOption) (*ateapi.ActorTemplate, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ref := r.GetActorTemplate()
	k := key(ref.GetAtespace(), ref.GetName())
	t, ok := f.templates[k]
	if !ok {
		return nil, status.Errorf(codes.NotFound, "template %s not found", k)
	}
	for _, a := range f.actors {
		if a.GetActorTemplate().GetAtespace() == ref.GetAtespace() && a.GetActorTemplate().GetName() == ref.GetName() {
			return nil, status.Errorf(codes.FailedPrecondition, "template %s is in use", k)
		}
	}
	delete(f.templates, k)
	return t, nil
}

func (f *Control) CreateActorEgressPolicy(_ context.Context, r *ateapi.CreateActorEgressPolicyRequest, _ ...grpc.CallOption) (*ateapi.EgressPolicy, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.policyErr != nil {
		return nil, f.policyErr
	}
	k := key(r.GetActor().GetAtespace(), r.GetActor().GetName())
	if _, ok := f.actors[k]; !ok {
		return nil, status.Errorf(codes.NotFound, "actor %s not found", k)
	}
	if _, ok := f.policies[k]; ok {
		return nil, status.Errorf(codes.AlreadyExists, "egress policy for %s exists", k)
	}
	f.policies[k] = proto.CloneOf(r.GetEgressPolicy())
	return proto.CloneOf(r.GetEgressPolicy()), nil
}

func (f *Control) CreateActor(_ context.Context, r *ateapi.CreateActorRequest, _ ...grpc.CallOption) (*ateapi.Actor, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.actorErr != nil {
		return nil, f.actorErr
	}
	a := proto.CloneOf(r.GetActor())
	k := key(a.GetMetadata().GetAtespace(), a.GetMetadata().GetName())
	if _, ok := f.actors[k]; ok {
		return nil, status.Errorf(codes.AlreadyExists, "actor %s exists", k)
	}
	tk := key(a.GetActorTemplate().GetAtespace(), a.GetActorTemplate().GetName())
	if _, ok := f.templates[tk]; !ok {
		return nil, status.Errorf(codes.NotFound, "template %s not found", tk)
	}
	now := timestamppb.Now()
	a.Metadata.Uid = k
	a.Metadata.CreateTime, a.Metadata.UpdateTime = now, now
	a.Status = &ateapi.ActorStatus{State: ateapi.ActorState_ACTOR_STATE_SUSPENDED}
	f.actors[k] = a
	return proto.CloneOf(a), nil
}

func (f *Control) GetActor(_ context.Context, r *ateapi.GetActorRequest, _ ...grpc.CallOption) (*ateapi.Actor, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	k := key(r.GetActor().GetAtespace(), r.GetActor().GetName())
	a, ok := f.actors[k]
	if !ok {
		return nil, status.Errorf(codes.NotFound, "actor %s not found", k)
	}
	return proto.CloneOf(a), nil
}

// ListActors returns every matching actor in one page.
func (f *Control) ListActors(_ context.Context, r *ateapi.ListActorsRequest, _ ...grpc.CallOption) (*ateapi.ListActorsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	resp := &ateapi.ListActorsResponse{}
	for _, a := range f.actors {
		if r.GetAtespace() == "" || a.GetMetadata().GetAtespace() == r.GetAtespace() {
			resp.Actors = append(resp.Actors, proto.CloneOf(a))
		}
	}
	return resp, nil
}

// DeleteActor removes the actor at once; the real API passes through DELETING.
func (f *Control) DeleteActor(_ context.Context, r *ateapi.DeleteActorRequest, _ ...grpc.CallOption) (*ateapi.Actor, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	k := key(r.GetActor().GetAtespace(), r.GetActor().GetName())
	a, ok := f.actors[k]
	if !ok {
		return nil, status.Errorf(codes.NotFound, "actor %s not found", k)
	}
	delete(f.actors, k)
	delete(f.policies, k)
	return a, nil
}

func (f *Control) ResumeActor(_ context.Context, r *ateapi.ResumeActorRequest, _ ...grpc.CallOption) (*ateapi.ResumeActorResponse, error) {
	return transition(f, r.GetActor(), ateapi.ActorState_ACTOR_STATE_RUNNING, func(a *ateapi.Actor, from ateapi.ActorState) *ateapi.ResumeActorResponse {
		return &ateapi.ResumeActorResponse{Actor: a, Resumed: from != ateapi.ActorState_ACTOR_STATE_RUNNING}
	})
}

func (f *Control) SuspendActor(_ context.Context, r *ateapi.SuspendActorRequest, _ ...grpc.CallOption) (*ateapi.SuspendActorResponse, error) {
	return transition(f, r.GetActor(), ateapi.ActorState_ACTOR_STATE_SUSPENDED, func(a *ateapi.Actor, _ ateapi.ActorState) *ateapi.SuspendActorResponse {
		return &ateapi.SuspendActorResponse{Actor: a}
	})
}

// transition moves a running or suspended actor to state, as the real API
// does for resume and suspend; other states are FailedPrecondition. Suspending
// adds a snapshot. respond gets a copy of the updated actor and its old state.
func transition[T any](f *Control, ref *ateapi.ObjectRef, to ateapi.ActorState, respond func(a *ateapi.Actor, from ateapi.ActorState) T) (T, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var zero T
	k := key(ref.GetAtespace(), ref.GetName())
	a, ok := f.actors[k]
	if !ok {
		return zero, status.Errorf(codes.NotFound, "actor %s not found", k)
	}
	switch a.GetStatus().GetState() {
	case ateapi.ActorState_ACTOR_STATE_RUNNING, ateapi.ActorState_ACTOR_STATE_SUSPENDED:
	default:
		return zero, status.Errorf(codes.FailedPrecondition, "actor %s is %v", k, a.GetStatus().GetState())
	}
	from := a.GetStatus().GetState()
	if to == ateapi.ActorState_ACTOR_STATE_SUSPENDED {
		a.Status.Snapshots = append(a.Status.Snapshots, &ateapi.Snapshot{Generation: int32(len(a.Status.Snapshots) + 1)})
	}
	a.Status.State = to
	a.Metadata.UpdateTime = timestamppb.Now()
	return respond(proto.CloneOf(a), from), nil
}

func (f *Control) ListWorkers(context.Context, *ateapi.ListWorkersRequest, ...grpc.CallOption) (*ateapi.ListWorkersResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	resp := &ateapi.ListWorkersResponse{}
	for _, w := range f.workers {
		resp.Workers = append(resp.Workers, proto.CloneOf(w))
	}
	return resp, nil
}
