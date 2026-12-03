package state

import (
	"context"
	"testing"
	"time"

	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
	"github.com/cyverse-de/app-exposer/substrate-operator/atefake"
	"github.com/cyverse-de/app-exposer/substrate-operator/store"
	ateapi "go.ate.dev/substrate/api/ateapi/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestPoll(t *testing.T) {
	ctx := t.Context()
	ate := atefake.New()
	for _, a := range []struct{ atespace, actor string }{{"u-1", "a-1"}, {"other", "a-2"}} {
		mustCreate(t, ate, a.atespace, a.actor)
	}
	records := store.NewConfigMaps(fake.NewClientset(), "substrate")
	for _, r := range []store.Record{
		{AnalysisID: "with-actor", Atespace: "u-1", Actor: "a-1"},
		{AnalysisID: "without-actor", Atespace: "u-1", Actor: "a-gone"},
	} {
		if err := records.Put(ctx, &r); err != nil {
			t.Fatal(err)
		}
	}

	var observed []Entry
	cache := NewCache()
	p := NewPoller(ate, records, cache, time.Hour, func(_ context.Context, entries []Entry) { observed = entries })
	if err := p.Poll(ctx); err != nil {
		t.Fatal(err)
	}

	if len(observed) != 2 {
		t.Fatalf("observed %d entries, want 2", len(observed))
	}
	tests := []struct {
		id        string
		wantActor bool
	}{
		{"with-actor", true},
		{"without-actor", false},
	}
	for _, tt := range tests {
		t.Run(tt.id, func(t *testing.T) {
			e, ok := cache.Get(opapi.AnalysisID(tt.id))
			if !ok {
				t.Fatal("not cached")
			}
			if (e.Actor != nil) != tt.wantActor {
				t.Errorf("actor present = %v, want %v", e.Actor != nil, tt.wantActor)
			}
		})
	}
}

func mustCreate(t *testing.T, ate *atefake.Control, atespace, name string) {
	t.Helper()
	ctx := t.Context()
	if _, err := ate.CreateAtespace(ctx, &ateapi.CreateAtespaceRequest{Atespace: &ateapi.Atespace{Metadata: &ateapi.ResourceMetadata{Name: atespace}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := ate.CreateActorTemplate(ctx, &ateapi.CreateActorTemplateRequest{ActorTemplate: &ateapi.ActorTemplate{Metadata: &ateapi.ResourceMetadata{Atespace: atespace, Name: "t"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := ate.CreateActor(ctx, &ateapi.CreateActorRequest{Actor: &ateapi.Actor{
		Metadata:      &ateapi.ResourceMetadata{Atespace: atespace, Name: name},
		ActorTemplate: &ateapi.ObjectRef{Atespace: atespace, Name: "t"},
	}}); err != nil {
		t.Fatal(err)
	}
}
