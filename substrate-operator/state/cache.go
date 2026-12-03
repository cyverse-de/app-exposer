package state

import (
	"slices"
	"strings"
	"sync"
	"time"

	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
	"github.com/cyverse-de/app-exposer/substrate-operator/store"
	ateapi "go.ate.dev/substrate/api/ateapi/v1"
)

// Entry is an analysis's record and its actor. Actor is nil when no actor
// exists: partway through a launch or a delete.
type Entry struct {
	Record store.Record
	Actor  *ateapi.Actor
}

// localWrite is a handler's change to the cache. A nil entry is a removal.
type localWrite struct {
	at    time.Time
	entry *Entry
}

// Cache holds every analysis as of the last poll, plus this replica's own
// changes since. It is safe for concurrent use.
type Cache struct {
	mu      sync.RWMutex
	entries map[opapi.AnalysisID]Entry
	// writes are kept until a poll that started after them replaces the
	// entries, so a poll already in flight can't undo a handler's change.
	writes map[opapi.AnalysisID]localWrite
	synced bool
}

// NewCache returns an empty cache that reports unsynced until its first poll.
func NewCache() *Cache {
	return &Cache{
		entries: map[opapi.AnalysisID]Entry{},
		writes:  map[opapi.AnalysisID]localWrite{},
	}
}

// Synced reports whether a full poll has filled the cache.
func (c *Cache) Synced() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.synced
}

// Get returns the analysis with id, if the cache has it.
func (c *Cache) Get(id opapi.AnalysisID) (Entry, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	e, ok := c.entries[id]
	return e, ok
}

// List returns every analysis, ordered by analysis ID.
func (c *Cache) List() []Entry {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]Entry, 0, len(c.entries))
	for _, e := range c.entries {
		out = append(out, e)
	}
	slices.SortFunc(out, func(a, b Entry) int {
		return strings.Compare(string(a.Record.AnalysisID), string(b.Record.AnalysisID))
	})
	return out
}

// Put records a change this replica made, so it reads its own writes before
// the next poll sees them.
func (c *Cache) Put(e Entry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries[e.Record.AnalysisID] = e
	c.writes[e.Record.AnalysisID] = localWrite{at: time.Now(), entry: &e}
}

// Update is Put for an analysis the cache still has. It returns false, and
// changes nothing, once the analysis is gone, so a slow background call
// can't bring back an analysis deleted meanwhile.
func (c *Cache) Update(e Entry) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.entries[e.Record.AnalysisID]; !ok {
		return false
	}
	c.entries[e.Record.AnalysisID] = e
	c.writes[e.Record.AnalysisID] = localWrite{at: time.Now(), entry: &e}
	return true
}

// Count returns how many analyses match.
func (c *Cache) Count(match func(Entry) bool) int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	n := 0
	for _, e := range c.entries {
		if match(e) {
			n++
		}
	}
	return n
}

// Find returns an analysis that matches, if any does.
func (c *Cache) Find(match func(Entry) bool) (Entry, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	for _, e := range c.entries {
		if match(e) {
			return e, true
		}
	}
	return Entry{}, false
}

// Remove records that this replica deleted an analysis.
func (c *Cache) Remove(id opapi.AnalysisID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.entries, id)
	c.writes[id] = localWrite{at: time.Now()}
}

// replace swaps in a poll's entries. Local writes made after the poll started
// are reapplied on top; older ones are dropped, since the poll saw them.
func (c *Cache) replace(entries map[opapi.AnalysisID]Entry, pollStarted time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, w := range c.writes {
		if w.at.Before(pollStarted) {
			delete(c.writes, id)
			continue
		}
		if w.entry == nil {
			delete(entries, id)
		} else {
			entries[id] = *w.entry
		}
	}
	c.entries = entries
	c.synced = true
}
