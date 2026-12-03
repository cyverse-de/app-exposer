package state

import (
	"context"
	"testing"
	"time"

	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
	"github.com/cyverse-de/app-exposer/substrate-operator/atefake"
	"github.com/cyverse-de/app-exposer/substrate-operator/store"
	ateapi "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc"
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

// removingControl deletes an analysis from the cache while a poll is in
// flight, as a concurrent delete handler would.
type removingControl struct {
	*atefake.Control
	cache *Cache
	id    opapi.AnalysisID
}

func (r *removingControl) ListActors(ctx context.Context, req *ateapi.ListActorsRequest, opts ...grpc.CallOption) (*ateapi.ListActorsResponse, error) {
	r.cache.Remove(r.id)
	return r.Control.ListActors(ctx, req, opts...)
}

func TestPollDuringDelete(t *testing.T) {
	ctx := t.Context()
	records := store.NewConfigMaps(fake.NewClientset(), "substrate")
	for _, id := range []opapi.AnalysisID{"kept", "deleted"} {
		if err := records.Put(ctx, &store.Record{AnalysisID: id, ExternalID: opapi.ExternalID("ext-" + id)}); err != nil {
			t.Fatal(err)
		}
	}
	cache := NewCache()
	var observed []Entry
	ctl := &removingControl{Control: atefake.New(), cache: cache, id: "deleted"}
	p := NewPoller(ctl, records, cache, time.Hour, func(_ context.Context, e []Entry) { observed = e })
	if err := p.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	for _, e := range observed {
		if e.Record.ExternalID == "" {
			t.Errorf("an observer got an entry with no record: %+v", e)
		}
	}
	if len(observed) != 2 {
		t.Errorf("observed %d entries, want the poll's 2", len(observed))
	}
	if _, ok := cache.Get("deleted"); ok {
		t.Error("the cache kept an analysis deleted during the poll")
	}
}

func TestRunRefreshesPastASlowObserver(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	records := store.NewConfigMaps(fake.NewClientset(), "substrate")
	release := make(chan struct{})
	defer close(release)
	blocked := func(ctx context.Context, _ []Entry) {
		select {
		case <-release:
		case <-ctx.Done():
		}
	}
	cache := NewCache()
	go NewPoller(atefake.New(), records, cache, 5*time.Millisecond, blocked).Run(ctx)

	if err := records.Put(ctx, &store.Record{AnalysisID: "late", ExternalID: "ext-late"}); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if _, ok := cache.Get("late"); ok {
			return
		}
	}
	t.Fatal("a blocked observer stopped the cache from refreshing")
}
