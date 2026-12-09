package store

import (
	"context"
	"errors"
	"testing"
	"time"

	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestConfigMaps(t *testing.T) {
	ctx := context.Background()
	s := NewConfigMaps(fake.NewClientset(), "substrate")

	r := &Record{AnalysisID: "a1", ExternalID: "e1", Username: "alice", AllowedUsers: []string{"alice"}}
	if err := s.Put(ctx, r); err != nil {
		t.Fatalf("Put: %v", err)
	}
	r.AllowedUsers = append(r.AllowedUsers, "bob")
	if err := s.Put(ctx, r); err != nil {
		t.Fatalf("Put over an existing record: %v", err)
	}

	got, err := s.Get(ctx, "a1")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if len(got.AllowedUsers) != 2 || got.Username != "alice" {
		t.Errorf("Get returned %+v", got)
	}

	list, err := s.List(ctx)
	if err != nil || len(list) != 1 {
		t.Fatalf("List = %v, %v; want one record", list, err)
	}

	for range 2 {
		if err := s.Delete(ctx, "a1"); err != nil {
			t.Fatalf("Delete: %v", err)
		}
	}
	var nf *NotFoundError
	if _, err := s.Get(ctx, "a1"); !errors.As(err, &nf) || nf.AnalysisID != opapi.AnalysisID("a1") {
		t.Errorf("Get after Delete: %v, want NotFoundError", err)
	}
}

func TestLastActivity(t *testing.T) {
	ctx := context.Background()
	s := NewConfigMaps(fake.NewClientset(), "substrate")
	if err := s.Put(ctx, &Record{AnalysisID: "a1"}); err != nil {
		t.Fatalf("Put: %v", err)
	}
	at := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	if err := s.SetLastActivity(ctx, "a1", at); err != nil {
		t.Fatalf("SetLastActivity: %v", err)
	}
	got, err := s.Get(ctx, "a1")
	if err != nil || !got.LastActivity.Equal(at) {
		t.Fatalf("Get = %v, %v; want LastActivity %v", got, err, at)
	}

	// A read-modify-write of the record keeps the activity it read.
	got.AllowedUsers = []string{"bob"}
	if err := s.Put(ctx, got); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if got, _ := s.Get(ctx, "a1"); !got.LastActivity.Equal(at) {
		t.Errorf("LastActivity after Put = %v, want %v", got.LastActivity, at)
	}

	// Nor does rewriting it from a stale or fresh copy move it back.
	if err := s.Put(ctx, &Record{AnalysisID: "a1", LastActivity: at.Add(-time.Hour)}); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if err := s.Put(ctx, &Record{AnalysisID: "a1"}); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if got, _ := s.Get(ctx, "a1"); !got.LastActivity.Equal(at) {
		t.Errorf("LastActivity after stale Puts = %v, want %v", got.LastActivity, at)
	}

	if err := s.SetLastActivity(ctx, "missing", at); err != nil {
		t.Errorf("SetLastActivity on a deleted analysis: %v", err)
	}
}

func TestResumeHold(t *testing.T) {
	ctx := context.Background()
	s := NewConfigMaps(fake.NewClientset(), "substrate")
	if err := s.Put(ctx, &Record{AnalysisID: "a1"}); err != nil {
		t.Fatalf("Put: %v", err)
	}
	at := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	if err := s.SetLastActivity(ctx, "a1", at); err != nil {
		t.Fatalf("SetLastActivity: %v", err)
	}

	steps := []struct {
		name string
		do   func() error
		want string
	}{
		{"held", func() error { return s.SetResumeHold(ctx, "a1", ResumeHoldTimeLimit) }, ResumeHoldTimeLimit},
		{"held twice", func() error { return s.SetResumeHold(ctx, "a1", ResumeHoldTimeLimit) }, ResumeHoldTimeLimit},
		// Another replica rewriting the record from an older copy keeps the hold.
		{"record replaced", func() error { return s.Put(ctx, &Record{AnalysisID: "a1", AppName: "Jupyter"}) }, ResumeHoldTimeLimit},
		{"cleared", func() error { return s.SetResumeHold(ctx, "a1", "") }, ""},
		{"cleared twice", func() error { return s.SetResumeHold(ctx, "a1", "") }, ""},
	}
	for _, step := range steps {
		if err := step.do(); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		got, err := s.Get(ctx, "a1")
		if err != nil {
			t.Fatalf("%s: Get: %v", step.name, err)
		}
		if got.ResumeHold != step.want {
			t.Errorf("%s: ResumeHold = %q, want %q", step.name, got.ResumeHold, step.want)
		}
		if !got.LastActivity.Equal(at) {
			t.Errorf("%s: LastActivity = %v, want %v; the hold must not disturb it", step.name, got.LastActivity, at)
		}
	}

	var nf *NotFoundError
	if err := s.SetResumeHold(ctx, "missing", ResumeHoldTimeLimit); !errors.As(err, &nf) {
		t.Errorf("SetResumeHold on a missing record: %v, want NotFoundError", err)
	}
}
