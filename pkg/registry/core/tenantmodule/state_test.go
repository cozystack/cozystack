// SPDX-License-Identifier: Apache-2.0

package tenantmodule

import (
	"testing"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	internalv1alpha1 "github.com/cozystack/cozystack/api/internalapi/v1alpha1"
)

// A TenantModule shows the state cozystack-controller records for it on the
// tenant's allocation, not its release's Helm conditions; a module release
// without one shows its own.
func TestTenantModuleReadsItsStateFromTheAllocation(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := helmv2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := internalv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	allocation := &internalv1alpha1.TenantAllocation{
		ObjectMeta: metav1.ObjectMeta{Name: testNamespace},
		Status: internalv1alpha1.TenantAllocationStatus{Modules: []internalv1alpha1.TenantModuleState{{
			Name: "monitoring", Release: "monitoring", Ready: metav1.ConditionFalse,
			Reason: "RetriesExhausted", Message: "monitoring-system: install retries exhausted",
		}}},
	}
	fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(allocation).Build()
	r := NewREST(fc, fc)

	helmReady := []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue, Reason: "InstallSucceeded", Message: "Helm install succeeded"}}
	module, err := r.ConvertHelmReleaseToTenantModule(&helmv2.HelmRelease{
		ObjectMeta: metav1.ObjectMeta{Name: "monitoring", Namespace: testNamespace},
		Status:     helmv2.HelmReleaseStatus{Conditions: helmReady},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(module.Status.Conditions) != 1 {
		t.Fatalf("conditions = %+v", module.Status.Conditions)
	}
	if c := module.Status.Conditions[0]; c.Status != metav1.ConditionFalse || c.Message != "monitoring-system: install retries exhausted" {
		t.Errorf("Ready = %+v", c)
	}

	legacy, err := r.ConvertHelmReleaseToTenantModule(&helmv2.HelmRelease{
		ObjectMeta: metav1.ObjectMeta{Name: "etcd", Namespace: testNamespace},
		Status:     helmv2.HelmReleaseStatus{Conditions: helmReady},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(legacy.Status.Conditions) != 1 || legacy.Status.Conditions[0].Message != "Helm install succeeded" {
		t.Errorf("a module without a recorded state shows %+v", legacy.Status.Conditions)
	}
}
