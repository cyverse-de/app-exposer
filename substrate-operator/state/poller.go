package state

import (
	"context"
	"fmt"
	"time"

	"github.com/cyverse-de/app-exposer/common"
	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
	"github.com/cyverse-de/app-exposer/substrate-operator/ate"
	"github.com/cyverse-de/app-exposer/substrate-operator/store"
	ateapi "go.ate.dev/substrate/api/ateapi/v1"
)

var log = common.Log

// pollTimeout bounds one poll, so a hung ateapi call can't stall the loop.
const pollTimeout = 30 * time.Second

// Observer is called with each successful poll's entries, one observer after
// another. Under Run they get their own goroutine, so a slow observer, such
// as a publisher waiting on job-status-listener, delays only later
// observations and never the cache refresh; polls finished meanwhile are
// skipped in favour of the newest.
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
	latest := make(chan []Entry, 1)
	go p.observeLatest(ctx, latest)

	t := time.NewTicker(p.interval)
	defer t.Stop()
	for {
		entries, err := p.refresh(ctx)
		switch {
		case err == nil:
			offerLatest(latest, entries)
		case ctx.Err() == nil:
			log.Errorf("polling analysis state failed; the API serves the previous poll's state until a poll succeeds: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// offerLatest hands entries to the observer goroutine, replacing any poll it
// hasn't picked up yet. Run is the only sender, so the send can't block.
func offerLatest(latest chan []Entry, entries []Entry) {
	select {
	case <-latest:
	default:
	}
	latest <- entries
}

func (p *Poller) observeLatest(ctx context.Context, latest <-chan []Entry) {
	for {
		select {
		case <-ctx.Done():
			return
		case entries := <-latest:
			p.observe(ctx, entries)
		}
	}
}

func (p *Poller) observe(ctx context.Context, entries []Entry) {
	for _, observe := range p.observers {
		observe(ctx, entries)
	}
}

// Poll runs one poll and then the observers, on the caller's goroutine.
func (p *Poller) Poll(ctx context.Context) error {
	entries, err := p.refresh(ctx)
	if err != nil {
		return err
	}
	p.observe(ctx, entries)
	return nil
}

// refresh lists the records and every actor and replaces the cache. It
// returns the poll's entries for the observers.
func (p *Poller) refresh(ctx context.Context) ([]Entry, error) {
	ctx, cancel := context.WithTimeout(ctx, pollTimeout)
	defer cancel()
	started := time.Now()

	records, err := p.records.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing records; the k8s API may be unavailable or the operator may lack RBAC on ConfigMaps: %w", err)
	}
	actors, err := listAllActors(ctx, p.ate)
	if err != nil {
		return nil, fmt.Errorf("listing actors; ateapi may be unreachable, or the operator may lack the global role that listing across atespaces needs: %w", err)
	}

	// Observers get the poll's own view; replace takes ownership of byID and
	// merges this replica's newer writes into it.
	byID := make(map[opapi.AnalysisID]Entry, len(records))
	entries := make([]Entry, 0, len(records))
	for _, r := range records {
		e := Entry{Record: r, Actor: actors[actorKey(r.Atespace, r.Actor)]}
		byID[r.AnalysisID] = e
		entries = append(entries, e)
	}
	p.cache.replace(byID, started)
	return entries, nil
}

func actorKey(atespace, name string) string { return atespace + "/" + name }

// listAllActors lists the actors in every atespace, keyed by atespace and name.
func listAllActors(ctx context.Context, control ateapi.ControlClient) (map[string]*ateapi.Actor, error) {
	actors := map[string]*ateapi.Actor{}
	err := ate.Paginate(func(token string) (string, error) {
		resp, err := control.ListActors(ctx, &ateapi.ListActorsRequest{Options: &ateapi.ListOptions{PageToken: token}})
		if err != nil {
			return "", err
		}
		for _, a := range resp.GetActors() {
			actors[actorKey(a.GetMetadata().GetAtespace(), a.GetMetadata().GetName())] = a
		}
		return resp.GetNextPageToken(), nil
	})
	return actors, err
}
