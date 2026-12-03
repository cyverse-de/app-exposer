package state

import (
	"context"
	"fmt"
	"time"

	"github.com/cyverse-de/app-exposer/common"
	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
	"github.com/cyverse-de/app-exposer/substrate-operator/store"
	ateapi "go.ate.dev/substrate/api/ateapi/v1"
)

var log = common.Log

// pollTimeout bounds one poll, so a hung ateapi call can't stall the loop.
const pollTimeout = 30 * time.Second

// Observer is called with each successful poll's entries. Observers run on
// the poller's goroutine, one after another.
type Observer func(ctx context.Context, entries []Entry)

// Poller rebuilds the cache from the analysis records and one listing of
// every actor. Substrate has no watch API, so this is how the operator
// notices transitions it didn't cause.
type Poller struct {
	ate       ateapi.ControlClient
	records   *store.ConfigMaps
	cache     *Cache
	interval  time.Duration
	observers []Observer
}

// NewPoller returns a poller that fills cache every interval.
func NewPoller(ate ateapi.ControlClient, records *store.ConfigMaps, cache *Cache, interval time.Duration, observers ...Observer) *Poller {
	return &Poller{ate: ate, records: records, cache: cache, interval: interval, observers: observers}
}

// Run polls every interval until ctx is done. A failed poll leaves the cache
// as it was and is retried on the next tick.
func (p *Poller) Run(ctx context.Context) {
	t := time.NewTicker(p.interval)
	defer t.Stop()
	for {
		if err := p.Poll(ctx); err != nil && ctx.Err() == nil {
			log.Errorf("polling analysis state failed; the API serves the previous poll's state until a poll succeeds: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Poll runs one poll: it lists the records and every actor, replaces the
// cache and calls the observers.
func (p *Poller) Poll(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, pollTimeout)
	defer cancel()
	started := time.Now()

	records, err := p.records.List(ctx)
	if err != nil {
		return fmt.Errorf("listing records; the k8s API may be unavailable or the operator may lack RBAC on ConfigMaps: %w", err)
	}
	actors, err := listAllActors(ctx, p.ate)
	if err != nil {
		return fmt.Errorf("listing actors; ateapi may be unreachable, or the operator may lack the global role that listing across atespaces needs: %w", err)
	}

	byID := make(map[opapi.AnalysisID]Entry, len(records))
	for _, r := range records {
		byID[r.AnalysisID] = Entry{Record: r, Actor: actors[actorKey(r.Atespace, r.Actor)]}
	}
	p.cache.replace(byID, started)

	entries := make([]Entry, 0, len(records))
	for _, r := range records {
		entries = append(entries, byID[r.AnalysisID])
	}
	for _, observe := range p.observers {
		observe(ctx, entries)
	}
	return nil
}

func actorKey(atespace, name string) string { return atespace + "/" + name }

// listAllActors lists the actors in every atespace, keyed by atespace and name.
func listAllActors(ctx context.Context, ate ateapi.ControlClient) (map[string]*ateapi.Actor, error) {
	actors := map[string]*ateapi.Actor{}
	token := ""
	for {
		resp, err := ate.ListActors(ctx, &ateapi.ListActorsRequest{Options: &ateapi.ListOptions{PageToken: token}})
		if err != nil {
			return nil, err
		}
		for _, a := range resp.GetActors() {
			actors[actorKey(a.GetMetadata().GetAtespace(), a.GetMetadata().GetName())] = a
		}
		if token = resp.GetNextPageToken(); token == "" {
			return actors, nil
		}
	}
}
