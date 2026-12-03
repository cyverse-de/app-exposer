package substrateop

import (
	"context"
	"testing"
	"time"

	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
	"github.com/cyverse-de/app-exposer/substrate-operator/atefake"
	"github.com/cyverse-de/app-exposer/substrate-operator/images"
	"github.com/cyverse-de/app-exposer/substrate-operator/state"
	"github.com/cyverse-de/app-exposer/substrate-operator/store"
	ateapi "go.ate.dev/substrate/api/ateapi/v1"
)

// pendingAnalysis stores a record and creates its actor without resuming it,
// as a launch leaves things when its replica stops before the resume.
func pendingAnalysis(t *testing.T, op *testOperator, ate *atefake.Control, id string) *store.Record {
	t.Helper()
	ctx := t.Context()
	spec := testSpec(opapi.AnalysisID(id))
	rec, err := op.launchRecord(ctx, &spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := ignoreExists(ate.CreateAtespace(ctx, &ateapi.CreateAtespaceRequest{Atespace: &ateapi.Atespace{Metadata: &ateapi.ResourceMetadata{Name: rec.Atespace}}})); err != nil {
		t.Fatal(err)
	}
	if _, err := ate.CreateActorTemplate(ctx, &ateapi.CreateActorTemplateRequest{ActorTemplate: op.actorTemplate(&spec, rec, images.Image{Ref: "image@sha256:0"})}); err != nil {
		t.Fatal(err)
	}
	if err := op.store.Put(ctx, rec); err != nil {
		t.Fatal(err)
	}
	if _, err := ate.CreateActor(ctx, &ateapi.CreateActorRequest{Actor: &ateapi.Actor{
		Metadata:      &ateapi.ResourceMetadata{Atespace: rec.Atespace, Name: rec.Actor},
		ActorTemplate: &ateapi.ObjectRef{Atespace: rec.Atespace, Name: rec.Template},
	}}); err != nil {
		t.Fatal(err)
	}
	return rec
}

// lead makes op the leader until the test ends.
func lead(t *testing.T, op *testOperator) {
	t.Helper()
	go op.leader.Lead(t.Context())
	for leading, _ := op.leader.Leading(); !leading; leading, _ = op.leader.Leading() {
		time.Sleep(time.Millisecond)
	}
}

func TestRedrivePending(t *testing.T) {
	tests := []struct {
		name        string
		leading     bool
		waitedLong  bool
		wantResumed bool
	}{
		{"leader resumes a stalled launch", true, true, true},
		{"follower leaves it alone", false, true, false},
		{"leader waits out a recent launch", true, false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ate := atefake.New(testWorker())
			op := newTestOperator(t, ate)
			if tt.waitedLong {
				op.cfg.PendingResumeAfter = time.Nanosecond
			}
			if tt.leading {
				lead(t, op)
			}
			rec := pendingAnalysis(t, op, ate, "redrive-1")
			time.Sleep(time.Millisecond)

			var observed []state.Entry
			p := state.NewPoller(ate, op.store, op.cache, time.Hour, func(ctx context.Context, e []state.Entry) {
				observed = e
				op.RedrivePending(ctx, e)
			})
			if err := p.Poll(t.Context()); err != nil {
				t.Fatal(err)
			}
			if len(observed) != 1 {
				t.Fatalf("observed %d analyses, want 1", len(observed))
			}

			running := ateapi.ActorState_ACTOR_STATE_RUNNING
			deadline := time.Now().Add(time.Second)
			for time.Now().Before(deadline) && ate.Actor(rec.Atespace, rec.Actor).GetStatus().GetState() != running {
				time.Sleep(5 * time.Millisecond)
			}
			if resumed := ate.Actor(rec.Atespace, rec.Actor).GetStatus().GetState() == running; resumed != tt.wantResumed {
				t.Errorf("resumed = %v, want %v", resumed, tt.wantResumed)
			}
		})
	}
}
