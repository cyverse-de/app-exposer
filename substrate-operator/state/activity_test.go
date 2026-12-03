package state

import (
	"testing"
	"time"

	"github.com/cyverse-de/app-exposer/substrate-operator/store"
	"k8s.io/client-go/kubernetes/fake"
)

func TestActivity(t *testing.T) {
	ctx := t.Context()
	records := store.NewConfigMaps(fake.NewClientset(), "substrate")
	if err := records.Put(ctx, &store.Record{AnalysisID: "a1"}); err != nil {
		t.Fatal(err)
	}
	a := NewActivity(records, time.Hour)
	entry := func() Entry {
		r, err := records.Get(ctx, "a1")
		if err != nil {
			t.Fatal(err)
		}
		return Entry{Record: *r}
	}

	if got := a.Last(entry()); !got.IsZero() {
		t.Fatalf("Last before any traffic = %v, want zero", got)
	}
	a.Touch("a1")
	local := a.Last(entry())
	if local.IsZero() {
		t.Fatal("Last after Touch is zero")
	}

	// The first flush shares the traffic; a second within the interval doesn't.
	a.Observe(ctx, []Entry{entry()})
	shared := entry().Record.LastActivity
	if !shared.Equal(local.Truncate(time.Second)) {
		t.Fatalf("record's LastActivity = %v, want %v", shared, local.Truncate(time.Second))
	}
	time.Sleep(1100 * time.Millisecond)
	a.Touch("a1")
	a.Observe(ctx, []Entry{entry()})
	if got := entry().Record.LastActivity; !got.Equal(shared) {
		t.Errorf("record's LastActivity = %v after a flush within the interval, want it unchanged at %v", got, shared)
	}

	// Another replica's newer traffic, read from the record, wins.
	later := time.Now().Add(time.Minute).Truncate(time.Second)
	if err := records.SetLastActivity(ctx, "a1", later); err != nil {
		t.Fatal(err)
	}
	if got := a.Last(entry()); !got.Equal(later) {
		t.Errorf("Last = %v, want the record's %v", got, later)
	}
	// This replica's older traffic isn't written over it.
	a.flushInterval = 0
	a.Touch("a1")
	a.Observe(ctx, []Entry{entry()})
	if got := entry().Record.LastActivity; !got.Equal(later) {
		t.Errorf("record's LastActivity = %v after an older local flush, want %v", got, later)
	}

	// An analysis that's gone is forgotten.
	a.Observe(ctx, nil)
	if got := a.Last(Entry{}); !got.IsZero() || len(a.seen) != 0 {
		t.Errorf("activity kept %d analyses after they were deleted", len(a.seen))
	}
}
