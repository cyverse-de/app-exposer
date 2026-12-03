package state

import (
	"context"
	"sync/atomic"
)

// Leader tracks whether this replica holds the status Lease. Work that must
// happen once per cluster, such as publishing status and re-driving lost
// resumes, checks it.
type Leader struct {
	leading atomic.Bool
	// term counts the times this replica has become leader, so followers of
	// the flag can tell a new term from a continuing one.
	term atomic.Uint64
}

// Leading reports whether this replica holds the Lease, and the current term.
func (l *Leader) Leading() (bool, uint64) {
	return l.leading.Load(), l.term.Load()
}

// Lead marks this replica as leader until ctx is done. It is the callback for
// jobstatus.RunWhileLeader.
func (l *Leader) Lead(ctx context.Context) {
	l.term.Add(1)
	l.leading.Store(true)
	defer l.leading.Store(false)
	<-ctx.Done()
}
