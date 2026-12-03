package state

import (
	"testing"
	"time"

	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
	"github.com/cyverse-de/app-exposer/substrate-operator/store"
	ateapi "go.ate.dev/substrate/api/ateapi/v1"
)

func entry(id string, s ateapi.ActorState) Entry {
	return Entry{
		Record: store.Record{AnalysisID: opapi.AnalysisID(id)},
		Actor:  &ateapi.Actor{Status: &ateapi.ActorStatus{State: s}},
	}
}

func TestCacheReplace(t *testing.T) {
	running, suspended := ateapi.ActorState_ACTOR_STATE_RUNNING, ateapi.ActorState_ACTOR_STATE_SUSPENDED
	tests := []struct {
		name string
		// local runs before the poll starts if early, otherwise after.
		local     func(c *Cache)
		early     bool
		poll      []Entry
		wantIDs   []string
		wantState ateapi.ActorState
	}{
		{"poll adds", nil, false, []Entry{entry("a", running)}, []string{"a"}, running},
		{"poll supersedes an older write", func(c *Cache) { c.Put(entry("a", suspended)) }, true, []Entry{entry("a", running)}, []string{"a"}, running},
		{"newer write survives the poll", func(c *Cache) { c.Put(entry("a", suspended)) }, false, []Entry{entry("a", running)}, []string{"a"}, suspended},
		{"newer write adds an entry the poll missed", func(c *Cache) { c.Put(entry("b", running)) }, false, []Entry{entry("a", running)}, []string{"a", "b"}, running},
		{"newer removal survives the poll", func(c *Cache) { c.Remove("a") }, false, []Entry{entry("a", running)}, nil, 0},
		{"poll drops what it doesn't list", func(c *Cache) { c.Put(entry("a", running)) }, true, nil, nil, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := NewCache()
			if tt.local != nil && tt.early {
				tt.local(c)
				time.Sleep(time.Millisecond)
			}
			started := time.Now()
			if tt.local != nil && !tt.early {
				tt.local(c)
			}
			polled := map[opapi.AnalysisID]Entry{}
			for _, e := range tt.poll {
				polled[e.Record.AnalysisID] = e
			}
			c.replace(polled, started)

			got := c.List()
			if len(got) != len(tt.wantIDs) {
				t.Fatalf("got %d entries, want %v", len(got), tt.wantIDs)
			}
			for i, id := range tt.wantIDs {
				if string(got[i].Record.AnalysisID) != id {
					t.Errorf("entry %d is %s, want %s", i, got[i].Record.AnalysisID, id)
				}
			}
			if e, ok := c.Get("a"); ok && e.Actor.GetStatus().GetState() != tt.wantState {
				t.Errorf("a is %v, want %v", e.Actor.GetStatus().GetState(), tt.wantState)
			}
			if !c.Synced() {
				t.Error("cache not synced after a poll")
			}
		})
	}
}

func TestCacheSyncedOnlyAfterPoll(t *testing.T) {
	c := NewCache()
	c.Put(entry("a", ateapi.ActorState_ACTOR_STATE_RUNNING))
	if c.Synced() {
		t.Error("a local write marked the cache synced")
	}
}
