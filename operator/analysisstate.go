package operator

import (
	"cmp"
	"fmt"
	"slices"

	"github.com/cyverse-de/app-exposer/constants"
	opapi "github.com/cyverse-de/app-exposer/operatorapi/v1"

	appsv1 "k8s.io/api/apps/v1"
	apiv1 "k8s.io/api/core/v1"
)

// analysisFromK8s describes an analysis in the v1 API's neutral terms, from
// its Deployment and the pods it owns. Identity comes from the Deployment's
// labels, which vicebuild and the legacy bundle path both stamp.
func (o *Operator) analysisFromK8s(dep *appsv1.Deployment, pods []apiv1.Pod) opapi.Analysis {
	l := dep.Labels
	state, msg := analysisState(dep, pods)
	a := opapi.Analysis{
		AnalysisID:   constants.AnalysisID(l[constants.AnalysisIDLabel]),
		ExternalID:   constants.ExternalID(l[constants.ExternalIDLabel]),
		UserID:       l[constants.UserIDLabel],
		Username:     l[constants.UsernameLabel],
		AppID:        l[constants.AppIDLabel],
		AppName:      l[constants.AppNameLabel],
		AnalysisName: l[constants.AnalysisNameLabel],
		Subdomain:    l[constants.SubdomainLabel],
		CreatedAt:    dep.CreationTimestamp.UTC(),
		State:        state,
		StateMessage: msg,
		Ready:        dep.Status.ReadyReplicas > 0,
		Resources:    grantedResources(dep),
	}
	if a.Subdomain != "" && o.baseDomain != "" {
		a.AccessURL = fmt.Sprintf("https://%s.%s", a.Subdomain, o.baseDomain)
	}
	return a
}

// analysisState maps a Deployment and its pods onto a neutral state plus a
// human-readable reason. A ready replica wins; otherwise the newest pod's
// phase decides, since a rollout can briefly leave an old pod behind. A pod
// whose containers run but never pass readiness (a wrong port, a crash loop)
// is running, not starting: the DE must see it as Running so its time limit
// still applies. Analysis.Ready separates it from one that is serving.
func analysisState(dep *appsv1.Deployment, pods []apiv1.Pod) (opapi.AnalysisState, string) {
	if dep.DeletionTimestamp != nil {
		return opapi.StateStopping, ""
	}
	if dep.Status.ReadyReplicas > 0 {
		return opapi.StateRunning, ""
	}
	if len(pods) == 0 {
		return opapi.StatePending, "waiting for a pod to be created"
	}
	pod := slices.MaxFunc(pods, func(a, b apiv1.Pod) int {
		return a.CreationTimestamp.Compare(b.CreationTimestamp.Time)
	})
	switch pod.Status.Phase {
	case apiv1.PodFailed:
		return opapi.StateFailed, cmp.Or(pod.Status.Message, pod.Status.Reason)
	case apiv1.PodSucceeded:
		return opapi.StateCompleted, ""
	case apiv1.PodPending:
		if pod.Spec.NodeName == "" {
			return opapi.StatePending, podConditionMessage(&pod, apiv1.PodScheduled)
		}
		return opapi.StateStarting, waitingReason(&pod)
	default:
		return opapi.StateRunning, cmp.Or(waitingReason(&pod), "waiting for the app to pass its readiness check")
	}
}

// grantedResources reads the analysis container's limits, which are the
// resources the operator granted after clamping the spec's asks.
func grantedResources(dep *appsv1.Deployment) opapi.GrantedResources {
	for _, c := range dep.Spec.Template.Spec.Containers {
		if c.Name != constants.AnalysisContainerName {
			continue
		}
		return opapi.GrantedResources{
			CPUMillicores: c.Resources.Limits.Cpu().MilliValue(),
			MemoryBytes:   c.Resources.Limits.Memory().Value(),
		}
	}
	return opapi.GrantedResources{}
}

// podConditionMessage returns the message on the pod's condition of type t
// when that condition is not true, e.g. why a pod can't be scheduled.
func podConditionMessage(pod *apiv1.Pod, t apiv1.PodConditionType) string {
	for _, cond := range pod.Status.Conditions {
		if cond.Type == t && cond.Status != apiv1.ConditionTrue {
			return cmp.Or(cond.Message, cond.Reason)
		}
	}
	return ""
}

// waitingReason returns why the first waiting container in the pod hasn't
// started (e.g. ImagePullBackOff), checking init containers first.
func waitingReason(pod *apiv1.Pod) string {
	statuses := slices.Concat(pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses)
	for _, cs := range statuses {
		if w := cs.State.Waiting; w != nil {
			return fmt.Sprintf("%s: %s", cs.Name, cmp.Or(w.Reason, w.Message))
		}
	}
	return ""
}
