package main

import (
	"sync"
	"time"

	"github.com/cyverse-de/app-exposer/filetransfer"
	"github.com/google/uuid"
)

// runs remembers every transfer for status requests and allows one running
// transfer of each kind.
type runs struct {
	mu      sync.Mutex
	records map[string]*filetransfer.Record
	running map[string]string
}

func newRuns() *runs {
	return &runs{records: map[string]*filetransfer.Record{}, running: map[string]string{}}
}

// begin starts a transfer of kind and returns it and true, or returns the
// one already running and false.
func (r *runs) begin(kind, status string) (filetransfer.Record, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if id, ok := r.running[kind]; ok {
		return *r.records[id], false
	}
	rec := &filetransfer.Record{UUID: uuid.NewString(), StartTime: time.Now(), Status: status, Kind: kind}
	r.records[rec.UUID], r.running[kind] = rec, rec.UUID
	return *rec, true
}

func (r *runs) finish(id string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rec := r.records[id]
	rec.CompletionTime, rec.Status = time.Now(), filetransfer.StatusCompleted
	if err != nil {
		rec.Status = filetransfer.StatusFailed
	}
	delete(r.running, rec.Kind)
}

func (r *runs) get(id string) (filetransfer.Record, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rec, ok := r.records[id]
	if !ok {
		return filetransfer.Record{}, false
	}
	return *rec, true
}
