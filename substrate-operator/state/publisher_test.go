package state

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cyverse-de/app-exposer/jobstatus"
	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
	"github.com/cyverse-de/app-exposer/substrate-operator/store"
	"github.com/cyverse-de/messaging/v12"
	ateapi "go.ate.dev/substrate/api/ateapi/v1"
)

// listener is a fake job-status-listener that records what it receives and
// can be told to fail.
type listener struct {
	mu   sync.Mutex
	got  []string
	fail bool
}

func (l *listener) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.fail {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	var p jobstatus.UpdatePayload
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/"), "/status")
	l.got = append(l.got, id+"="+string(p.State))
}

func (l *listener) take() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	got := l.got
	l.got = nil
	return got
}

func (l *listener) setFail(fail bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.fail = fail
}

func analysis(ext string, s ateapi.ActorState, snapshots int) Entry {
	a := &ateapi.Actor{Status: &ateapi.ActorStatus{State: s}}
	for range snapshots {
		a.Status.Snapshots = append(a.Status.Snapshots, &ateapi.Snapshot{})
	}
	return Entry{Record: store.Record{ExternalID: opapi.ExternalID(ext), AnalysisName: ext}, Actor: a}
}

// lead makes leader lead until the test ends, and waits for it to take effect.
func lead(t *testing.T, leader *Leader) context.CancelFunc {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	go leader.Lead(ctx)
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if leading, _ := leader.Leading(); leading {
			return cancel
		}
	}
	t.Fatal("leader never started leading")
	return cancel
}

func TestStatusPublisher(t *testing.T) {
	const (
		running   = ateapi.ActorState_ACTOR_STATE_RUNNING
		suspended = ateapi.ActorState_ACTOR_STATE_SUSPENDED
		resuming  = ateapi.ActorState_ACTOR_STATE_RESUMING
		crashed   = ateapi.ActorState_ACTOR_STATE_CRASHED
	)
	type poll struct {
		entries []Entry
		fail    bool
		// follow runs the poll as a follower; a later leading poll starts a new term.
		follow  bool
		newTerm bool
		want    []string
	}
	tests := []struct {
		name  string
		polls []poll
	}{
		{"first boot publishes Running once it runs", []poll{
			{entries: []Entry{analysis("a", suspended, 0)}},
			{entries: []Entry{analysis("a", resuming, 0)}},
			{entries: []Entry{analysis("a", running, 0)}, want: []string{"a=Running"}},
			{entries: []Entry{analysis("a", running, 0)}},
		}},
		{"suspension publishes Suspended until running again", []poll{
			{entries: []Entry{analysis("a", running, 0)}, want: []string{"a=Running"}},
			{entries: []Entry{analysis("a", suspended, 1)}, want: []string{"a=Suspended"}},
			{entries: []Entry{analysis("a", resuming, 1)}},
			{entries: []Entry{analysis("a", running, 1)}, want: []string{"a=Running"}},
		}},
		{"deletion publishes Succeeded", []poll{
			{entries: []Entry{analysis("a", running, 0)}, want: []string{"a=Running"}},
			{want: []string{"a=Completed"}},
			{},
		}},
		{"deleting a pending analysis publishes Succeeded", []poll{
			{entries: []Entry{analysis("a", suspended, 0)}},
			{want: []string{"a=Completed"}},
		}},
		{"a crash publishes Failed and nothing after it", []poll{
			{entries: []Entry{analysis("a", running, 0)}, want: []string{"a=Running"}},
			{entries: []Entry{analysis("a", crashed, 1)}, want: []string{"a=Failed"}},
			{entries: []Entry{analysis("a", suspended, 1)}},
			{},
		}},
		{"a failed send is retried", []poll{
			{entries: []Entry{analysis("a", running, 0)}, fail: true},
			{entries: []Entry{analysis("a", running, 0)}, want: []string{"a=Running"}},
		}},
		{"a failed deletion send is retried", []poll{
			{entries: []Entry{analysis("a", running, 0)}, want: []string{"a=Running"}},
			{fail: true},
			{want: []string{"a=Completed"}},
		}},
		{"a new term republishes", []poll{
			{entries: []Entry{analysis("a", running, 0)}, want: []string{"a=Running"}},
			{entries: []Entry{analysis("a", running, 0)}, newTerm: true, want: []string{"a=Running"}},
		}},
		{"a record with no actor publishes nothing", []poll{
			{entries: []Entry{{Record: store.Record{ExternalID: "a"}}}},
		}},
		{"a follower publishes nothing", []poll{
			{entries: []Entry{analysis("a", running, 0)}, follow: true},
			{follow: true},
		}},
		{"a new leader reports a deletion made during the handoff", []poll{
			{entries: []Entry{analysis("a", running, 0)}, follow: true},
			{follow: true},
			{want: []string{"a=Completed"}},
		}},
		{"a new leader keeps its own terminal statuses", []poll{
			{entries: []Entry{analysis("a", crashed, 1)}, want: []string{"a=Failed"}},
			{entries: []Entry{analysis("a", suspended, 1)}, follow: true},
			{entries: []Entry{analysis("a", running, 1)}},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l := &listener{}
			srv := httptest.NewServer(l)
			defer srv.Close()
			pub, err := jobstatus.NewPublisher(srv.URL, "test")
			if err != nil {
				t.Fatal(err)
			}
			leader := &Leader{}
			stop := lead(t, leader)
			p := NewStatusPublisher(pub, leader)
			for i, poll := range tt.polls {
				leading, _ := leader.Leading()
				if leading && (poll.follow || poll.newTerm) {
					stop()
					waitForFollowing(t, leader)
					leading = false
				}
				if !leading && !poll.follow {
					stop = lead(t, leader)
				}
				l.setFail(poll.fail)
				p.Observe(t.Context(), poll.entries)
				if got := l.take(); strings.Join(got, ",") != strings.Join(poll.want, ",") {
					t.Errorf("poll %d published %v, want %v", i, got, poll.want)
				}
			}
			stop()
		})
	}
}

func waitForFollowing(t *testing.T, leader *Leader) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if leading, _ := leader.Leading(); !leading {
			return
		}
	}
	t.Fatal("leader never stopped leading")
}

func TestStatusPublisherForgetsAfterHandoffWindow(t *testing.T) {
	l := &listener{}
	srv := httptest.NewServer(l)
	defer srv.Close()
	pub, err := jobstatus.NewPublisher(srv.URL, "test")
	if err != nil {
		t.Fatal(err)
	}
	leader := &Leader{}
	p := NewStatusPublisher(pub, leader)
	p.handoffWindow = time.Millisecond
	p.Observe(t.Context(), []Entry{analysis("a", ateapi.ActorState_ACTOR_STATE_RUNNING, 0)})
	time.Sleep(5 * time.Millisecond)
	p.Observe(t.Context(), nil)
	stop := lead(t, leader)
	defer stop()
	p.Observe(t.Context(), nil)
	if got := l.take(); len(got) != 0 {
		t.Errorf("published %v for an analysis gone longer than the handoff window", got)
	}
}

func TestStatusPublisherFollower(t *testing.T) {
	l := &listener{}
	srv := httptest.NewServer(l)
	defer srv.Close()
	pub, err := jobstatus.NewPublisher(srv.URL, "test")
	if err != nil {
		t.Fatal(err)
	}
	NewStatusPublisher(pub, &Leader{}).Observe(t.Context(), []Entry{analysis("a", ateapi.ActorState_ACTOR_STATE_RUNNING, 0)})
	if got := l.take(); len(got) != 0 {
		t.Errorf("a follower published %v", got)
	}
}

func TestStatusMessage(t *testing.T) {
	tests := []struct {
		status messaging.JobState
		detail string
		want   string
	}{
		{messaging.RunningState, "", "analysis a is running"},
		{messaging.FailedState, "out of memory", "analysis a stopped: out of memory"},
		{messaging.SucceededState, "", "analysis a was deleted"},
	}
	for _, tt := range tests {
		t.Run(string(tt.status), func(t *testing.T) {
			if got := statusMessage("a", tt.status, tt.detail); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}
