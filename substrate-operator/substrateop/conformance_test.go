package substrateop

import (
	"context"
	"strings"
	"testing"
	"time"

	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
	"github.com/cyverse-de/app-exposer/operatorapi/v1/conformance"
	"github.com/cyverse-de/app-exposer/substrate-operator/atefake"
	"github.com/cyverse-de/app-exposer/substrate-operator/images"
	"github.com/cyverse-de/app-exposer/substrate-operator/state"
	"github.com/cyverse-de/app-exposer/substrate-operator/store"
	"github.com/labstack/echo/v4"
	ateapi "go.ate.dev/substrate/api/ateapi/v1"
	"k8s.io/client-go/kubernetes/fake"
)

var workerLabels = map[string]string{"workload": "vice"}

// testWorker has room for four default-sized analyses.
func testWorker() *ateapi.Worker {
	return &ateapi.Worker{
		Metadata: &ateapi.ResourceMetadata{Name: "w1"},
		Labels:   workerLabels,
		Status: &ateapi.WorkerStatus{
			Capacity:  &ateapi.WorkerResources{CpuMillicores: 4000, MemoryBytes: 8 << 30},
			Allocated: &ateapi.WorkerResources{},
		},
	}
}

// testOperator is an Operator over fakes, with its cache synced by one poll.
type testOperator struct {
	*Operator
	e      *echo.Echo
	poller *state.Poller
	leader *state.Leader
}

func newTestOperator(t *testing.T, ate *atefake.Control, observers ...state.Observer) *testOperator {
	t.Helper()
	kube := fake.NewClientset()
	records := store.NewConfigMaps(kube, "substrate")
	cache, leader := state.NewCache(), &state.Leader{}
	deps := Deps{ATE: ate, Records: records, Kube: kube, Resolve: fakeResolve, Cache: cache, Leader: leader, Activity: state.NewActivity(records, time.Hour)}
	op, err := New(deps, Config{
		ClusterName:        "test",
		UserSuffix:         "@example.org",
		FrontendBaseURL:    "https://cyverse.run",
		WorkerSelector:     workerLabels,
		DefaultResources:   opapi.GrantedResources{CPUMillicores: 1000, MemoryBytes: 2 << 30},
		MaxResources:       opapi.GrantedResources{CPUMillicores: 4000, MemoryBytes: 8 << 30},
		ResumeTimeout:      time.Minute,
		PendingResumeAfter: time.Minute,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	poller := state.NewPoller(ate, records, cache, time.Hour, observers...)
	if err := poller.Poll(t.Context()); err != nil {
		t.Fatalf("first poll: %v", err)
	}
	e := echo.New()
	op.RegisterRoutes(e.Group(opapi.PathPrefix))
	return &testOperator{Operator: op, e: e, poller: poller, leader: leader}
}

// fakeResolve pins every image to the same digest without a registry.
func fakeResolve(_ context.Context, ref string) (images.Image, error) {
	return images.Image{Ref: ref + "@sha256:" + strings.Repeat("0", 64)}, nil
}

func testSpec(id opapi.AnalysisID) opapi.AnalysisSpec {
	return opapi.AnalysisSpec{
		SpecVersion: opapi.CurrentSpecVersion,
		AnalysisID:  id,
		ExternalID:  opapi.ExternalID("ext-" + id),
		JobName:     "conformance",
		AppID:       "app-1",
		AppName:     "jupyter",
		UserID:      "user-1",
		Submitter:   "alice",
		Container:   opapi.ContainerSpec{Image: "quay.io/jupyter/base-notebook", Tag: "latest", Ports: []int{8888}},
	}
}

func TestConformance(t *testing.T) {
	op := newTestOperator(t, atefake.New(testWorker()))
	conformance.Run(t, conformance.Harness{Handler: op.e, NewSpec: testSpec})
}
