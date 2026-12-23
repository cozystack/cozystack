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
	"strings"
	"testing"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	internalv1alpha1 "github.com/cozystack/cozystack/api/internalapi/v1alpha1"
)

// A tenant is Ready only when its own release and every module, with the
// releases the module creates, are; the claim and the allocation say which
// one is not, in tenant terms.
func TestReadyCountsModulesAndTheirChildren(t *testing.T) {
	e := newEnv(t, boundClaim(map[string]any{"monitoring": true}))
	e.installTenant("tenant-acme", "dev")
	ns := &corev1.Namespace{}
	if err := e.c.Get(e.ctx, client.ObjectKey{Name: "tenant-acme-dev"}, ns); err != nil {
		t.Fatal(err)
	}
	ns.Status.Phase = corev1.NamespaceActive
	if err := e.c.Status().Update(e.ctx, ns); err != nil {
		t.Fatal(err)
	}
	e.setReady("tenant-acme", ReleaseName("dev"), metav1.ConditionTrue, "InstallSucceeded")
	e.setReady("tenant-acme-dev", "info", metav1.ConditionTrue, "InstallSucceeded")
	e.setReady("tenant-acme-dev", "monitoring", metav1.ConditionTrue, "InstallSucceeded")

	// monitoring-system, created by the monitoring release, has run out of
	// install retries.
	child := &helmv2.HelmRelease{ObjectMeta: metav1.ObjectMeta{
		Name: "monitoring-system", Namespace: "tenant-acme-dev",
		Labels: map[string]string{fluxReleaseNameLabel: "monitoring", fluxReleaseNamespaceLabel: "tenant-acme-dev"},
	}, Spec: helmv2.HelmReleaseSpec{Chart: &helmv2.HelmChartTemplate{Spec: helmv2.HelmChartTemplateSpec{Chart: "x", SourceRef: helmv2.CrossNamespaceObjectReference{Kind: "HelmRepository", Name: "x"}}}}}
	if err := e.c.Create(e.ctx, child); err != nil {
		t.Fatal(err)
	}
	child.Status.Conditions = []metav1.Condition{
		{Type: "Ready", Status: metav1.ConditionFalse, Reason: "InstallFailed", Message: "Helm install failed for release ...: context deadline exceeded", LastTransitionTime: metav1.Now()},
		{Type: "Stalled", Status: metav1.ConditionTrue, Reason: "RetriesExceeded", Message: "Failed to install after 3 attempt(s)", LastTransitionTime: metav1.Now()},
	}
	if err := e.c.Status().Update(e.ctx, child); err != nil {
		t.Fatal(err)
	}
	e.reconcile("tenant-acme", "dev")

	claim := e.getClaim("tenant-acme", "dev")
	ready := meta.FindStatusCondition(claim.Status.Conditions, "Ready")
	if ready == nil || ready.Status != metav1.ConditionFalse || ready.Message != "monitoring-system: install retries exhausted" {
		t.Fatalf("Ready = %+v", ready)
	}
	if strings.Contains(ready.Message, "deadline") {
		t.Errorf("Ready copies Helm's message: %q", ready.Message)
	}
	modules := meta.FindStatusCondition(claim.Status.Conditions, ConditionModules)
	if modules == nil || modules.Status != metav1.ConditionFalse || modules.Reason != "RetriesExhausted" {
		t.Fatalf("ModulesReady = %+v", modules)
	}

	allocation := &internalv1alpha1.TenantAllocation{}
	if err := e.c.Get(e.ctx, client.ObjectKey{Name: "tenant-acme-dev"}, allocation); err != nil {
		t.Fatal(err)
	}
	var mon *internalv1alpha1.TenantModuleState
	for i := range allocation.Status.Modules {
		if allocation.Status.Modules[i].Name == "monitoring" {
			mon = &allocation.Status.Modules[i]
		}
	}
	if mon == nil || mon.Ready != metav1.ConditionFalse || mon.Release != "monitoring" || mon.Message != "monitoring-system: install retries exhausted" {
		t.Fatalf("allocation modules = %+v", allocation.Status.Modules)
	}

	// Recovered: the tenant is Ready.
	child.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue, Reason: "InstallSucceeded", LastTransitionTime: metav1.Now()}}
	if err := e.c.Status().Update(e.ctx, child); err != nil {
		t.Fatal(err)
	}
	e.reconcile("tenant-acme", "dev")
	ready = meta.FindStatusCondition(e.getClaim("tenant-acme", "dev").Status.Conditions, "Ready")
	if ready == nil || ready.Status != metav1.ConditionTrue {
		t.Fatalf("Ready after recovery = %+v", ready)
	}
}

func TestStateOfPutsReleasesInTenantTerms(t *testing.T) {
	cond := func(typ string, status metav1.ConditionStatus, reason string) metav1.Condition {
		return metav1.Condition{Type: typ, Status: status, Reason: reason}
	}
	deployed := helmv2.Snapshots{{Status: "deployed"}}
	for name, tc := range map[string]struct {
		hr      helmv2.HelmRelease
		status  metav1.ConditionStatus
		message string
	}{
		"ready":            {helmv2.HelmRelease{Status: helmv2.HelmReleaseStatus{Conditions: []metav1.Condition{cond("Ready", "True", "InstallSucceeded")}}}, metav1.ConditionTrue, "ready"},
		"no condition yet": {helmv2.HelmRelease{}, metav1.ConditionUnknown, "installing"},
		"upgrading":        {helmv2.HelmRelease{Status: helmv2.HelmReleaseStatus{History: deployed, Conditions: []metav1.Condition{cond("Ready", "Unknown", "Progressing")}}}, metav1.ConditionUnknown, "upgrading"},
		"stale ready": {helmv2.HelmRelease{ObjectMeta: metav1.ObjectMeta{Generation: 2}, Status: helmv2.HelmReleaseStatus{History: deployed, Conditions: []metav1.Condition{
			{Type: "Ready", Status: "True", Reason: "UpgradeSucceeded", ObservedGeneration: 1}}}}, metav1.ConditionUnknown, "upgrading"},
		"upgrade retries": {helmv2.HelmRelease{Status: helmv2.HelmReleaseStatus{History: deployed, Conditions: []metav1.Condition{
			cond("Ready", "False", "UpgradeFailed"), cond("Stalled", "True", "RetriesExceeded")}}}, metav1.ConditionFalse, "upgrade retries exhausted"},
		"install failed": {helmv2.HelmRelease{Status: helmv2.HelmReleaseStatus{Conditions: []metav1.Condition{cond("Ready", "False", "InstallFailed")}}}, metav1.ConditionFalse, "install failed, retrying"},
		"chart":          {helmv2.HelmRelease{Status: helmv2.HelmReleaseStatus{Conditions: []metav1.Condition{cond("Ready", "False", "ArtifactFailed")}}}, metav1.ConditionFalse, "chart is not available"},
		"other":          {helmv2.HelmRelease{Status: helmv2.HelmReleaseStatus{Conditions: []metav1.Condition{cond("Ready", "False", "HealthCheckFailed")}}}, metav1.ConditionFalse, "not ready: health check failed"},
		"suspended":      {helmv2.HelmRelease{Spec: helmv2.HelmReleaseSpec{Suspend: true}}, metav1.ConditionFalse, "suspended"},
	} {
		t.Run(name, func(t *testing.T) {
			got := stateOf(&tc.hr)
			if got.status != tc.status || got.message != tc.message {
				t.Errorf("stateOf = %+v, want %s %q", got, tc.status, tc.message)
			}
		})
	}
}
