/*
Copyright 2026 The Cozystack Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package tenantclaim

import (
	"context"
	"fmt"
	"sort"
	"strings"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	internalv1alpha1 "github.com/cozystack/cozystack/api/internalapi/v1alpha1"
)

const (
	// Flux labels every object a HelmRelease applies with the release it
	// came from; a module's child releases are found by them.
	fluxReleaseNameLabel      = "helm.toolkit.fluxcd.io/name"
	fluxReleaseNamespaceLabel = "helm.toolkit.fluxcd.io/namespace"

	// retriesExceeded is the reason helm-controller stalls a release on
	// once its install or upgrade remediation retries are used up.
	retriesExceeded = "RetriesExceeded"

	// childDepth bounds the walk down a module's releases: monitoring
	// creates monitoring-system, which creates none.
	childDepth = 3
)

// releaseState is one release, put in tenant terms.
type releaseState struct {
	status  metav1.ConditionStatus
	reason  string
	message string
}

// stateOf puts a HelmRelease's conditions in tenant terms: whether it is
// ready, and if not, what is happening to it, without Helm's own message.
func stateOf(hr *helmv2.HelmRelease) releaseState {
	if hr.Spec.Suspend {
		return releaseState{metav1.ConditionFalse, "Suspended", "suspended"}
	}
	everInstalled := installed(hr)
	action := "install"
	if everInstalled {
		action = "upgrade"
	}
	if stalled := meta.FindStatusCondition(hr.Status.Conditions, "Stalled"); stalled != nil && stalled.Status == metav1.ConditionTrue {
		if stalled.Reason == retriesExceeded {
			return releaseState{metav1.ConditionFalse, "RetriesExhausted", action + " retries exhausted"}
		}
		return releaseState{metav1.ConditionFalse, "Stalled", "stalled: " + humanize(stalled.Reason)}
	}
	ready := meta.FindStatusCondition(hr.Status.Conditions, "Ready")
	if ready == nil || ready.ObservedGeneration < hr.Generation {
		return releaseState{metav1.ConditionUnknown, "Progressing", progressing(action)}
	}
	switch ready.Status {
	case metav1.ConditionTrue:
		return releaseState{metav1.ConditionTrue, "Ready", "ready"}
	case metav1.ConditionUnknown:
		return releaseState{metav1.ConditionUnknown, "Progressing", progressing(action)}
	}
	switch ready.Reason {
	case helmv2.InstallFailedReason:
		return releaseState{metav1.ConditionFalse, "InstallFailed", "install failed, retrying"}
	case helmv2.UpgradeFailedReason:
		return releaseState{metav1.ConditionFalse, "UpgradeFailed", "upgrade failed, retrying"}
	case helmv2.ArtifactFailedReason, "SourceNotReady":
		return releaseState{metav1.ConditionFalse, "ChartUnavailable", "chart is not available"}
	case helmv2.DependencyNotReadyReason:
		return releaseState{metav1.ConditionUnknown, "WaitingForDependencies", "waiting for its dependencies"}
	case "Progressing", "ProgressingWithRetry":
		return releaseState{metav1.ConditionUnknown, "Progressing", progressing(action)}
	}
	return releaseState{metav1.ConditionFalse, "NotReady", "not ready: " + humanize(ready.Reason)}
}

func progressing(action string) string {
	if action == "install" {
		return "installing"
	}
	return "upgrading"
}

// humanize turns a CamelCase reason into words: "HealthCheckFailed" reads
// "health check failed".
func humanize(reason string) string {
	if reason == "" {
		return "no reason given"
	}
	var b strings.Builder
	for i, c := range reason {
		if c >= 'A' && c <= 'Z' {
			if i > 0 {
				b.WriteByte(' ')
			}
			b.WriteRune(c + 'a' - 'A')
			continue
		}
		b.WriteRune(c)
	}
	return b.String()
}

// moduleState computes a module's state from its release and every release
// that one creates, recursively: a module is ready only when all are.
func (r *Reconciler) moduleState(ctx context.Context, m Module, namespace string) (internalv1alpha1.TenantModuleState, error) {
	state := internalv1alpha1.TenantModuleState{Name: m.Key, Release: m.Release}
	hr := &helmv2.HelmRelease{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: namespace, Name: m.Release}, hr); err != nil {
		if client.IgnoreNotFound(err) != nil {
			return state, err
		}
		state.Ready, state.Reason, state.Message = metav1.ConditionUnknown, "Pending", m.Release+": not created yet"
		return state, nil
	}
	state.Version = hr.Status.LastAttemptedRevision

	type named struct {
		name  string
		state releaseState
	}
	var notReady []named
	visit := []*helmv2.HelmRelease{hr}
	seen := map[client.ObjectKey]bool{}
	for depth := 0; len(visit) > 0 && depth < childDepth; depth++ {
		var next []*helmv2.HelmRelease
		for _, rel := range visit {
			key := client.ObjectKeyFromObject(rel)
			if seen[key] {
				continue
			}
			seen[key] = true
			if s := stateOf(rel); s.status != metav1.ConditionTrue {
				notReady = append(notReady, named{rel.Name, s})
			}
			children := &helmv2.HelmReleaseList{}
			if err := r.List(ctx, children, client.MatchingLabels{
				fluxReleaseNameLabel:      rel.Name,
				fluxReleaseNamespaceLabel: rel.Namespace,
			}); err != nil {
				return state, err
			}
			for i := range children.Items {
				next = append(next, &children.Items[i])
			}
		}
		visit = next
	}

	state.Ready, state.Reason, state.Message = metav1.ConditionTrue, "Ready", "ready"
	if len(notReady) == 0 {
		return state, nil
	}
	// A failure outranks a release still in progress.
	sort.SliceStable(notReady, func(i, j int) bool {
		return notReady[i].state.status == metav1.ConditionFalse && notReady[j].state.status != metav1.ConditionFalse
	})
	state.Ready, state.Reason = notReady[0].state.status, notReady[0].state.reason
	parts := make([]string, 0, len(notReady))
	for _, n := range notReady {
		parts = append(parts, n.name+": "+n.state.message)
	}
	state.Message = strings.Join(parts, "; ")
	return state, nil
}

// recordModules writes the modules' state to the allocation, when it
// changed.
func (r *Reconciler) recordModules(ctx context.Context, allocation *internalv1alpha1.TenantAllocation, modules []internalv1alpha1.TenantModuleState) error {
	if equality.Semantic.DeepEqual(allocation.Status.Modules, modules) {
		return nil
	}
	patch := client.MergeFrom(allocation.DeepCopy())
	allocation.Status.Modules = modules
	return client.IgnoreNotFound(r.Status().Patch(ctx, allocation, patch))
}

// modulesCondition sums the modules' state up for the claim. A failed
// module outranks one still in progress.
func modulesCondition(modules []internalv1alpha1.TenantModuleState) metav1.Condition {
	c := metav1.Condition{Type: ConditionModules, Status: metav1.ConditionTrue, Reason: "Ready", Message: "every enabled module is ready"}
	if len(modules) == 0 {
		c.Message = "no module is enabled"
		return c
	}
	var parts []string
	for _, m := range modules {
		if m.Ready == metav1.ConditionTrue {
			continue
		}
		parts = append(parts, m.Message)
		if c.Status != metav1.ConditionFalse {
			c.Status, c.Reason = m.Ready, m.Reason
		}
	}
	if len(parts) > 0 {
		c.Message = strings.Join(parts, "; ")
	}
	return c
}

// readyCondition is the tenant's Ready: its namespace is active, its own
// release is ready and so is every enabled module.
func readyCondition(ns *corev1.Namespace, namespace string, release *helmv2.HelmRelease, modules metav1.Condition) metav1.Condition {
	c := metav1.Condition{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Ready", Message: "the tenant and its modules are ready"}
	if namespace != RootNamespace && (ns == nil || ns.Status.Phase != corev1.NamespaceActive) {
		c.Status, c.Reason, c.Message = metav1.ConditionUnknown, "NamespacePending", fmt.Sprintf("namespace %s is not active yet", namespace)
		return c
	}
	if release == nil {
		c.Status, c.Reason, c.Message = metav1.ConditionUnknown, "Pending", "the tenant release is not created yet"
		return c
	}
	if s := stateOf(release); s.status != metav1.ConditionTrue {
		c.Status, c.Reason, c.Message = s.status, s.reason, "tenant: "+s.message
		return c
	}
	if modules.Status != metav1.ConditionTrue {
		c.Status, c.Reason, c.Message = modules.Status, modules.Reason, modules.Message
	}
	return c
}

// releasedCondition says whether the tenant's own release has ever been
// installed, in tenant terms.
func releasedCondition(release *helmv2.HelmRelease) metav1.Condition {
	if release != nil && installed(release) {
		return metav1.Condition{Type: "Released", Status: metav1.ConditionTrue, Reason: "Installed", Message: "the tenant release is installed"}
	}
	msg := "the tenant release is not created yet"
	if release != nil {
		msg = "tenant: " + stateOf(release).message
	}
	return metav1.Condition{Type: "Released", Status: metav1.ConditionFalse, Reason: "NotInstalled", Message: msg}
}
