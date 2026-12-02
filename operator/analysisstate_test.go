package operator

import (
	"testing"
	"time"

	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"
	"github.com/stretchr/testify/assert"

	appsv1 "k8s.io/api/apps/v1"
	apiv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestAnalysisState(t *testing.T) {
	now := metav1.NewTime(time.Now())
	older := metav1.NewTime(now.Add(-time.Minute))
	pod := func(created metav1.Time, phase apiv1.PodPhase, node string, mutate ...func(*apiv1.Pod)) apiv1.Pod {
		p := apiv1.Pod{
			ObjectMeta: metav1.ObjectMeta{CreationTimestamp: created},
			Spec:       apiv1.PodSpec{NodeName: node},
			Status:     apiv1.PodStatus{Phase: phase},
		}
		for _, m := range mutate {
			m(&p)
		}
		return p
	}
	unschedulable := func(p *apiv1.Pod) {
		p.Status.Conditions = []apiv1.PodCondition{{Type: apiv1.PodScheduled, Status: apiv1.ConditionFalse, Message: "0/3 nodes available"}}
	}
	pulling := func(p *apiv1.Pod) {
		p.Status.ContainerStatuses = []apiv1.ContainerStatus{{
			Name:  "analysis",
			State: apiv1.ContainerState{Waiting: &apiv1.ContainerStateWaiting{Reason: "ImagePullBackOff"}},
		}}
	}
	failed := func(p *apiv1.Pod) { p.Status.Reason = "Evicted" }

	tests := []struct {
		name      string
		deleting  bool
		ready     int32
		pods      []apiv1.Pod
		wantState opapi.AnalysisState
		wantMsg   string
	}{
		{"being deleted", true, 1, nil, opapi.StateStopping, ""},
		{"ready replica", false, 1, nil, opapi.StateRunning, ""},
		{"no pods yet", false, 0, nil, opapi.StatePending, "waiting for a pod to be created"},
		{"unscheduled pod", false, 0, []apiv1.Pod{pod(now, apiv1.PodPending, "", unschedulable)}, opapi.StatePending, "0/3 nodes available"},
		{"scheduled pod pulling image", false, 0, []apiv1.Pod{pod(now, apiv1.PodPending, "node1", pulling)}, opapi.StateStarting, "analysis: ImagePullBackOff"},
		{"running but not ready", false, 0, []apiv1.Pod{pod(now, apiv1.PodRunning, "node1")}, opapi.StateRunning, "waiting for the app to pass its readiness check"},
		{"failed pod", false, 0, []apiv1.Pod{pod(now, apiv1.PodFailed, "node1", failed)}, opapi.StateFailed, "Evicted"},
		{"succeeded pod", false, 0, []apiv1.Pod{pod(now, apiv1.PodSucceeded, "node1")}, opapi.StateCompleted, ""},
		{"newest pod wins", false, 0, []apiv1.Pod{
			pod(older, apiv1.PodFailed, "node1", failed),
			pod(now, apiv1.PodRunning, "node2"),
		}, opapi.StateRunning, "waiting for the app to pass its readiness check"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dep := &appsv1.Deployment{Status: appsv1.DeploymentStatus{ReadyReplicas: tt.ready}}
			if tt.deleting {
				dep.DeletionTimestamp = &now
			}
			state, msg := analysisState(dep, tt.pods)
			assert.Equal(t, tt.wantState, state)
			assert.Equal(t, tt.wantMsg, msg)
		})
	}
}
