package store

import (
	"context"
	"errors"
	"testing"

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
