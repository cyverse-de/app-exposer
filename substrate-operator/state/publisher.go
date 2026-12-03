package state

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/cyverse-de/app-exposer/jobstatus"
	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
	"github.com/cyverse-de/messaging/v12"
)

// DefaultHandoffWindow is how long a follower remembers an analysis after it
// disappears. Lease failover takes about 15s; a minute leaves room for slow
// polls, so a new leader still reports deletions made during the handoff.
const DefaultHandoffWindow = time.Minute

// StatusPublisher sends each analysis's DE status changes to
// job-status-listener. Only the leader publishes, but every replica tracks
// the analyses it sees, so a new leader can report ones deleted during the
// handoff. A new leader republishes each analysis's current status once.
type StatusPublisher struct {
	pub    *jobstatus.Publisher
	leader *Leader
	// handoffWindow is how long a follower keeps an analysis it no longer
	// sees; DefaultHandoffWindow outside tests.
	handoffWindow time.Duration

	mu   sync.Mutex
	term uint64
	last map[opapi.ExternalID]tracked
}

// tracked is what this replica knows about an analysis: the status it last
// published, empty if none, plus the name for messages and when a poll last
// listed it.
type tracked struct {
	status messaging.JobState
	name   string
	seenAt time.Time
}

// NewStatusPublisher returns a publisher that sends through pub while leader
// says this replica leads.
func NewStatusPublisher(pub *jobstatus.Publisher, leader *Leader) *StatusPublisher {
	return &StatusPublisher{pub: pub, leader: leader, handoffWindow: DefaultHandoffWindow, last: map[opapi.ExternalID]tracked{}}
}

func isTerminal(s messaging.JobState) bool {
	return s == messaging.SucceededState || s == messaging.FailedState
}

// Observe is the poller observer. While leading, it publishes every analysis
// whose DE status changed, and Succeeded for each one that disappeared.
// Within a term nothing follows a terminal status, so reverting a crashed
// analysis doesn't flap a Failed job; app-exposer's reconciler treats the
// cluster as the truth and may still move it later. A failed send is retried
// on the next poll.
func (p *StatusPublisher) Observe(ctx context.Context, entries []Entry) {
	leading, term := p.leader.Leading()
	now := time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	if leading && term != p.term {
		p.term = term
		p.forgetNonTerminal()
	}

	seen := make(map[opapi.ExternalID]bool, len(entries))
	for _, e := range entries {
		id := e.Record.ExternalID
		seen[id] = true
		t := p.last[id]
		t.name, t.seenAt = e.Record.AnalysisName, now
		p.last[id] = t
		if !leading || e.Actor == nil || isTerminal(t.status) {
			continue
		}
		state, message := AnalysisState(e.Actor)
		if status, ok := DEStatus(state); ok && status != t.status {
			p.send(ctx, id, status, statusMessage(t.name, status, message))
		}
	}

	for id, t := range p.last {
		switch {
		case seen[id]:
		case !leading:
			if now.Sub(t.seenAt) > p.handoffWindow {
				delete(p.last, id)
			}
		// Forget it once its final status is out; a failed send keeps it for a retry.
		case isTerminal(t.status) || p.send(ctx, id, messaging.SucceededState, statusMessage(t.name, messaging.SucceededState, "")):
			delete(p.last, id)
		}
	}
}

// forgetNonTerminal clears the statuses not yet known to be final, so a new
// term republishes them once.
func (p *StatusPublisher) forgetNonTerminal() {
	for id, t := range p.last {
		if !isTerminal(t.status) {
			t.status = ""
			p.last[id] = t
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
	t := p.last[id]
	t.status = status
	p.last[id] = t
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
