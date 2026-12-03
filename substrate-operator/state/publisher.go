package state

import (
	"context"
	"fmt"
	"sync"

	"github.com/cyverse-de/app-exposer/jobstatus"
	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
	"github.com/cyverse-de/messaging/v12"
)

// StatusPublisher sends each analysis's DE status changes to
// job-status-listener. Only the leader publishes; a new leader starts with no
// history, so it republishes each analysis's current status once.
type StatusPublisher struct {
	pub    *jobstatus.Publisher
	leader *Leader

	mu   sync.Mutex
	term uint64
	// last is what was last published for each analysis seen while leading.
	last map[opapi.ExternalID]published
}

// published is an analysis's last published status, empty if none yet, and
// its name, kept for the message when it disappears.
type published struct {
	status messaging.JobState
	name   string
}

// NewStatusPublisher returns a publisher that sends through pub while leader
// says this replica leads.
func NewStatusPublisher(pub *jobstatus.Publisher, leader *Leader) *StatusPublisher {
	return &StatusPublisher{pub: pub, leader: leader, last: map[opapi.ExternalID]published{}}
}

func isTerminal(s messaging.JobState) bool {
	return s == messaging.SucceededState || s == messaging.FailedState
}

// Observe is the poller observer. It publishes every analysis whose DE status
// changed, and Succeeded for each analysis that disappeared since the last
// poll. Nothing follows a terminal status, so an admin reverting a crashed
// analysis doesn't walk a Failed job back to Running. A failed send is
// retried on the next poll.
func (p *StatusPublisher) Observe(ctx context.Context, entries []Entry) {
	leading, term := p.leader.Leading()
	if !leading {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if term != p.term {
		p.term, p.last = term, map[opapi.ExternalID]published{}
	}

	seen := make(map[opapi.ExternalID]bool, len(entries))
	for _, e := range entries {
		id := e.Record.ExternalID
		seen[id] = true
		prev := p.last[id].status
		p.last[id] = published{status: prev, name: e.Record.AnalysisName}
		if e.Actor == nil || isTerminal(prev) {
			continue
		}
		state, message := AnalysisState(e.Actor)
		if status, ok := DEStatus(state); ok && status != prev {
			p.send(ctx, id, status, statusMessage(e.Record.AnalysisName, status, message))
		}
	}

	for id, last := range p.last {
		if seen[id] {
			continue
		}
		if isTerminal(last.status) || p.send(ctx, id, messaging.SucceededState, statusMessage(last.name, messaging.SucceededState, "")) {
			delete(p.last, id)
		}
	}
}

// send publishes one status and records it; on failure the previous status
// stays so the next poll retries.
func (p *StatusPublisher) send(ctx context.Context, id opapi.ExternalID, status messaging.JobState, message string) bool {
	if err := p.pub.Publish(ctx, id, status, message); err != nil {
		log.Errorf("publishing %s for analysis %s failed; job-status-listener may be down, and the next poll retries: %v", status, id, err)
		return false
	}
	last := p.last[id]
	last.status = status
	p.last[id] = last
	return true
}

func statusMessage(name string, status messaging.JobState, detail string) string {
	switch status {
	case messaging.RunningState:
		return fmt.Sprintf("analysis %s is running", name)
	case messaging.FailedState:
		return fmt.Sprintf("analysis %s stopped: %s", name, detail)
	case messaging.SucceededState:
		return fmt.Sprintf("analysis %s was deleted", name)
	default:
		return fmt.Sprintf("analysis %s is %s", name, status)
	}
}
