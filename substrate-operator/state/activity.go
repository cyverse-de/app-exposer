package state

import (
	"context"
	"sync"
	"time"

	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
	"github.com/cyverse-de/app-exposer/substrate-operator/store"
)

// DefaultActivityFlushInterval is how often a replica writes an analysis's
// latest traffic to its record. Idle timeouts under about twice this would
// see other replicas' traffic too late.
const DefaultActivityFlushInterval = 15 * time.Second

// Activity records the user traffic this replica's edge proxy sees, and
// shares it with the other replicas through the analysis records, so the
// leader judges idleness by traffic on every replica.
type Activity struct {
	records       *store.ConfigMaps
	flushInterval time.Duration

	mu   sync.Mutex
	seen map[opapi.AnalysisID]traffic
}

// traffic is one analysis's latest local traffic, and the latest time
// written to its record.
type traffic struct {
	last, flushed time.Time
}

// NewActivity returns a tracker that writes each analysis's traffic to
// records at most once per flushInterval.
func NewActivity(records *store.ConfigMaps, flushInterval time.Duration) *Activity {
	return &Activity{records: records, flushInterval: flushInterval, seen: map[opapi.AnalysisID]traffic{}}
}

// Touch records traffic for an analysis now.
func (a *Activity) Touch(id opapi.AnalysisID) {
	now := time.Now()
	a.mu.Lock()
	defer a.mu.Unlock()
	t := a.seen[id]
	t.last = now
	a.seen[id] = t
}

// Last is the latest traffic for e on any replica: this replica's own, or
// what the others had written to the record by the last poll.
func (a *Activity) Last(e Entry) time.Time {
	a.mu.Lock()
	defer a.mu.Unlock()
	if local := a.seen[e.Record.AnalysisID].last; local.After(e.Record.LastActivity) {
		return local
	}
	return e.Record.LastActivity
}

// Observe is the poller observer that writes traffic newer than the record's
// to the record, once per flushInterval per analysis, and forgets analyses
// that no longer exist.
func (a *Activity) Observe(ctx context.Context, entries []Entry) {
	// recorded is each analysis's activity as written by any replica.
	recorded := make(map[opapi.AnalysisID]time.Time, len(entries))
	for _, e := range entries {
		recorded[e.Record.AnalysisID] = e.Record.LastActivity
	}
	now := time.Now()
	due := map[opapi.AnalysisID]time.Time{}
	a.mu.Lock()
	for id, t := range a.seen {
		shared, exists := recorded[id]
		switch {
		case !exists:
			delete(a.seen, id)
		// Writing traffic older than another replica's would move it back.
		case t.last.After(t.flushed) && t.last.After(shared) && now.Sub(t.flushed) >= a.flushInterval:
			due[id] = t.last
		}
	}
	a.mu.Unlock()

	for id, last := range due {
		if err := a.records.SetLastActivity(ctx, id, last); err != nil {
			log.Errorf("sharing traffic for analysis %s failed, so other replicas may suspend it early; the k8s API is probably unavailable, and the next poll retries: %v", id, err)
			continue
		}
		a.mu.Lock()
		if t, ok := a.seen[id]; ok {
			t.flushed = last
			a.seen[id] = t
		}
		a.mu.Unlock()
	}
}
