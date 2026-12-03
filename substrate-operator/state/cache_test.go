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

func TestCacheUpdate(t *testing.T) {
	running := ateapi.ActorState_ACTOR_STATE_RUNNING
	tests := []struct {
		name   string
		before func(c *Cache)
		want   bool
	}{
		{"present", func(c *Cache) { c.Put(entry("a", ateapi.ActorState_ACTOR_STATE_SUSPENDED)) }, true},
		{"never cached", func(*Cache) {}, false},
		{"removed", func(c *Cache) { c.Put(entry("a", running)); c.Remove("a") }, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := NewCache()
			tt.before(c)
			if got := c.Update(entry("a", running)); got != tt.want {
				t.Errorf("Update = %v, want %v", got, tt.want)
			}
			if _, ok := c.Get("a"); ok != tt.want {
				t.Errorf("cached = %v, want %v", ok, tt.want)
			}
		})
	}
}

func TestCacheCountAndFind(t *testing.T) {
	c := NewCache()
	c.Put(entry("a", ateapi.ActorState_ACTOR_STATE_RUNNING))
	c.Put(entry("b", ateapi.ActorState_ACTOR_STATE_SUSPENDED))
	c.Put(entry("c", ateapi.ActorState_ACTOR_STATE_RUNNING))
	if got := c.Count(func(e Entry) bool { return e.Actor.GetStatus().GetState() == ateapi.ActorState_ACTOR_STATE_RUNNING }); got != 2 {
		t.Errorf("Count = %d, want 2", got)
	}
	if e, ok := c.Find(func(e Entry) bool { return e.Record.AnalysisID == "b" }); !ok || e.Record.AnalysisID != "b" {
		t.Errorf("Find(b) = %v, %v", e.Record.AnalysisID, ok)
	}
	if _, ok := c.Find(func(Entry) bool { return false }); ok {
		t.Error("Find with no match reported one")
	}
}
