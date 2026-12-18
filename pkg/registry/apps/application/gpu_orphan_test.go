package application

import (
	"context"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const orphanGPUTotal = "gpuclass.cozystack.io/devices"

// orphanedGPUTree is a root budget of 5 devices with a stuck child tenant
// tenant-x-y whose parent tenant-x lost its HelmRelease. The orphaned
// namespace holds 2 devices of class a. tenant-s and tenant-a are unrelated.
func orphanedGPUTree(t *testing.T) []client.Object {
	return []client.Object{
		tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{orphanGPUTotal: "5"}),
		tenantHelmRelease(t, "y", "tenant-x", nil),
		tenantHelmRelease(t, "s", rootTenantNamespace, nil),
		tenantHelmRelease(t, "a", rootTenantNamespace, map[string]string{orphanGPUTotal: "1"}),
		gpuReservation("tenant-x-y", "vm-instance-held", vmInstanceKind, `{"gpus":[{"className":"a","count":2}]}`),
	}
}

func gpuVMWrite(t *testing.T, r *REST, namespace string, count string) (field.ErrorList, error) {
	t.Helper()
	return gpuKindWrite(t, r, vmInstanceKind, "vm-instance-new", namespace, count)
}

func gpuKindWrite(t *testing.T, r *REST, kind, name, namespace string, count string) (field.ErrorList, error) {
	t.Helper()
	raw := []byte(`{"maxReplicas":1,"gpus":[{"className":"a","count":` + count + `}]}`)
	return r.checkGPUWrite(context.Background(), gpuQuotaWrite{kind: kind, key: client.ObjectKey{Namespace: namespace, Name: name}, namespace: namespace, raw: raw}, field.NewPath("spec"))
}

func TestGPUOrphanDoesNotBlockAnUnrelatedWriter(t *testing.T) {
	r := gpuProducerREST(t, vmInstanceKind, new(int), orphanedGPUTree(t)...)
	if errs, err := gpuVMWrite(t, r, "tenant-a", "1"); err != nil || len(errs) > 0 {
		t.Fatalf("write in an unrelated bounded tenant: errs=%v err=%v", errs, err)
	}
	if errs, err := gpuVMWrite(t, r, "tenant-s", "2"); err != nil || len(errs) > 0 {
		t.Fatalf("write sharing the root budget: errs=%v err=%v", errs, err)
	}
}

func TestGPUOrphanDemandStaysChargedToSharedAncestor(t *testing.T) {
	r := gpuProducerREST(t, vmInstanceKind, new(int), orphanedGPUTree(t)...)
	errs, err := gpuVMWrite(t, r, "tenant-s", "3")
	if err != nil || len(errs) != 1 || errs[0].Detail != "GPU budget \"gpuclass.cozystack.io/devices\" of tenant pool tenant-root is 5 and 3 is already reserved; this application needs 3" {
		t.Fatalf("sibling write over the root total only because of the orphan's demand: errs=%v err=%v", errs, err)
	}
}

func TestGPUOrphanedSubtreeRefusesItsOwnWrites(t *testing.T) {
	r := gpuProducerREST(t, vmInstanceKind, new(int), orphanedGPUTree(t)...)
	for _, ns := range []string{"tenant-x-y", "tenant-x"} {
		_, err := gpuVMWrite(t, r, ns, "1")
		if !errors.IsInternalError(err) || !strings.Contains(err.Error(), "tenant namespace tenant-x ") {
			t.Fatalf("write in %s: %v", ns, err)
		}
	}
	if _, err := gpuVMWrite(t, r, "tenant-x-y", "1"); err == nil || !strings.Contains(err.Error(), "HelmRelease tenant-x/"+testTenantPrefix+"y ") {
		t.Fatalf("refusal does not name the stuck release: %v", err)
	}
}

func TestGPUOrphanIsNotNamedToAnUnrelatedWriter(t *testing.T) {
	r := gpuProducerREST(t, vmInstanceKind, new(int), orphanedGPUTree(t)...)
	for _, ns := range []string{"tenant-a", "tenant-s"} {
		errs, err := gpuVMWrite(t, r, ns, "9")
		text := ""
		if err != nil {
			text = err.Error()
		}
		for _, e := range errs {
			text += e.Error()
		}
		if text == "" || strings.Contains(text, "tenant-x") || strings.Contains(text, testTenantPrefix+"y") {
			t.Fatalf("refusal to %s: %q", ns, text)
		}
	}
}

func TestGPUOrphanedReservationWithoutAnyTenantIsCharged(t *testing.T) {
	objs := append(orphanedGPUTree(t), gpuReservation("tenant-ghost", "vm-instance-ghost", vmInstanceKind, `{"gpus":[{"className":"a","count":1}]}`))
	r := gpuProducerREST(t, vmInstanceKind, new(int), objs...)
	if errs, err := gpuVMWrite(t, r, "tenant-s", "1"); err != nil || len(errs) > 0 {
		t.Fatalf("fit beside a reservation whose tenant is gone: errs=%v err=%v", errs, err)
	}
	if errs, err := gpuVMWrite(t, r, "tenant-s", "2"); err != nil || len(errs) != 1 {
		t.Fatalf("that reservation's demand must stay charged: errs=%v err=%v", errs, err)
	}
	if _, err := gpuVMWrite(t, r, "tenant-ghost", "1"); !errors.IsInternalError(err) {
		t.Fatalf("write into the tenant-less namespace: %v", err)
	}
}

func TestGPUOrphanChainKeepsDemandOnTheRealAncestor(t *testing.T) {
	r := gpuProducerREST(t, vmInstanceKind, new(int),
		tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{orphanGPUTotal: "9"}),
		tenantHelmRelease(t, "x", rootTenantNamespace, map[string]string{orphanGPUTotal: "3"}),
		tenantHelmRelease(t, "z", "tenant-x-y", nil),
		gpuReservation("tenant-x-y-z", "vm-instance-held", vmInstanceKind, `{"gpus":[{"className":"a","count":2}]}`),
	)
	if errs, err := gpuVMWrite(t, r, "tenant-x", "1"); err != nil || len(errs) > 0 {
		t.Fatalf("fit under the ancestor's budget: errs=%v err=%v", errs, err)
	}
	if errs, err := gpuVMWrite(t, r, "tenant-x", "2"); err != nil || len(errs) != 1 {
		t.Fatalf("the orphan's demand must stay charged to tenant-x, not only to the root: errs=%v err=%v", errs, err)
	}
}

// Two stuck children under the same missing parent: each writer is told only
// about the release on its own chain.
func TestGPUOrphanRefusalNamesTheWritersOwnChain(t *testing.T) {
	r := gpuProducerREST(t, vmInstanceKind, new(int),
		tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{orphanGPUTotal: "9"}),
		tenantHelmRelease(t, "y", "tenant-x", nil),
		tenantHelmRelease(t, "z", "tenant-x", nil),
	)
	for ns, want := range map[string]string{"tenant-x-y": "tenant-x/" + testTenantPrefix + "y", "tenant-x-z": "tenant-x/" + testTenantPrefix + "z"} {
		other := strings.NewReplacer("y", "z", "z", "y").Replace(want)
		_, err := gpuVMWrite(t, r, ns, "1")
		if err == nil || !strings.Contains(err.Error(), "HelmRelease "+want+" ") || strings.Contains(err.Error(), other) {
			t.Fatalf("write in %s: %v, want only %s", ns, err, want)
		}
	}
}

// A writer in a rebuilt namespace is told about its own release, or about a
// real leftover release of its subtree, never about a rebuilt node.
func TestGPUOrphanRefusalNamesARealRelease(t *testing.T) {
	r := gpuProducerREST(t, vmInstanceKind, new(int),
		tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{orphanGPUTotal: "9"}),
		tenantHelmRelease(t, "z", "tenant-x-y", nil),
	)
	for ns, want := range map[string]string{
		"tenant-x-y-z": "tenant namespace tenant-x-y has no tenant HelmRelease while HelmRelease tenant-x-y/" + testTenantPrefix + "z ",
		"tenant-x-y":   "HelmRelease tenant-x-y/vm-instance-new ",
		"tenant-x":     "HelmRelease tenant-x/vm-instance-new ",
	} {
		if _, err := gpuVMWrite(t, r, ns, "1"); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("write in %s: %v, want %q", ns, err, want)
		}
	}
}

func TestGPUOrphanKubernetesNodes(t *testing.T) {
	objs := append(orphanedGPUTree(t), gpuReservation("tenant-x-y", "kubernetes-nodes-held", kubernetesNodesKind, `{"maxReplicas":1,"gpus":[{"className":"a","count":1}]}`))
	r := gpuProducerREST(t, kubernetesNodesKind, new(int), objs...)
	if errs, err := gpuKindWrite(t, r, kubernetesNodesKind, "kubernetes-nodes-new", "tenant-s", "1"); err != nil || len(errs) > 0 {
		t.Fatalf("unrelated worker write: errs=%v err=%v", errs, err)
	}
	if errs, err := gpuKindWrite(t, r, kubernetesNodesKind, "kubernetes-nodes-new", "tenant-s", "2"); err != nil || len(errs) != 1 {
		t.Fatalf("worker demand beside the orphan must stay charged: errs=%v err=%v", errs, err)
	}
	if _, err := gpuKindWrite(t, r, kubernetesNodesKind, "kubernetes-nodes-new", "tenant-x-y", "1"); !errors.IsInternalError(err) {
		t.Fatalf("worker write in the orphaned subtree: %v", err)
	}
}

// Without a write in hand, the refusal names the first real leftover release
// of the writer's own subtree.
func TestGPUOrphanRemainingBudgetNamesALeftoverRelease(t *testing.T) {
	r := gpuProducerREST(t, vmInstanceKind, new(int),
		tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{orphanGPUTotal: "9"}),
		tenantHelmRelease(t, "z", "tenant-x-y", nil),
		tenantHelmRelease(t, "w", "tenant-x-y", nil),
	)
	_, err := GPURemainingBudget(r.w)(context.Background(), "tenant-x", []string{"a"})
	want := "HelmRelease tenant-x-y/" + testTenantPrefix + "w "
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("remaining budget in the rebuilt namespace: %v, want %q", err, want)
	}
}
