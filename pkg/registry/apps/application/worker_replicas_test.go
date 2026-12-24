package application

import (
	"context"
	"fmt"
	"strings"
	"testing"

	cozyv1alpha1 "github.com/cozystack/cozystack/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apiserver/pkg/endpoints/request"
)

// CAPI starts a new pool at its min-size annotation without comparing it with
// the max, so a pool with class entries whose minReplicas is above maxReplicas
// would start more class GPUs than the budget charges for. Pools without class
// entries are charged to no budget and keep rendering and admitting min above max.
func TestWorkerMinReplicasAboveMaxIsRefused(t *testing.T) {
	for _, tc := range workerMinReplicasCases {
		t.Run(tc.name, func(t *testing.T) {
			writes := 0
			r := gpuProducerREST(t, kubernetesNodesKind, &writes, tenantHelmRelease(t, "root", rootTenantNamespace, nil))
			if err := r.w.Create(context.Background(), passthroughClassA()); err != nil {
				t.Fatal(err)
			}
			writes = 0
			ctx := request.WithNamespace(context.Background(), rootTenantNamespace)
			_, err := r.Create(ctx, gpuApplication(rootTenantNamespace, "example", tc.raw), nil, &metav1.CreateOptions{})
			if tc.refused {
				if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "minReplicas") || writes != 0 {
					t.Fatalf("err=%v writes=%d, want a minReplicas refusal before write", err, writes)
				}
				return
			}
			if err != nil || writes != 1 {
				t.Fatalf("err=%v writes=%d", err, writes)
			}
		})
	}
}

var workerMinReplicasCases = []struct {
	name, raw string
	refused   bool
}{
	{name: "class pool min above max", raw: `{"minReplicas":50,"maxReplicas":1,"gpus":[{"className":"a"}]}`, refused: true},
	{name: "class pool min above default max", raw: `{"minReplicas":11,"gpus":[{"className":"a"}]}`, refused: true},
	{name: "pool without GPUs keeps min above max", raw: `{"minReplicas":3,"maxReplicas":2}`},
	{name: "raw-name pool keeps min above max", raw: `{"minReplicas":3,"maxReplicas":2,"gpus":[{"name":"nvidia.com/AD102GL_L40S"}]}`},
	{name: "whole-valued float min above max", raw: `{"minReplicas":5.0,"maxReplicas":1,"gpus":[{"className":"a"}]}`, refused: true},
	{name: "string min above max", raw: `{"minReplicas":"5","maxReplicas":1,"gpus":[{"className":"a"}]}`, refused: true},
	{name: "fractional min", raw: `{"minReplicas":4.5,"maxReplicas":10,"gpus":[{"className":"a"}]}`, refused: true},
	{name: "non-numeric min", raw: `{"minReplicas":"x","maxReplicas":10,"gpus":[{"className":"a"}]}`, refused: true},
	{name: "whole-valued float min equal max", raw: `{"minReplicas":3.0,"maxReplicas":3,"gpus":[{"className":"a"}]}`},
	{name: "string min below max", raw: `{"minReplicas":"1","maxReplicas":3,"gpus":[{"className":"a"}]}`, refused: true},
	{name: "null min reads as unset", raw: `{"minReplicas":null,"maxReplicas":1,"gpus":[{"className":"a"}]}`},
	{name: "min equal max", raw: `{"minReplicas":2,"maxReplicas":2,"gpus":[{"className":"a"}]}`},
	{name: "min below max", raw: `{"minReplicas":1,"maxReplicas":2,"gpus":[{"className":"a"}]}`},
	{name: "defaults", raw: `{"gpus":[{"className":"a"}]}`},
}

// Raising minReplicas above maxReplicas on a stored class pool is refused
// even though what the pool counts does not change.
func TestWorkerMinReplicasRaisedAboveMaxIsRefused(t *testing.T) {
	stored := `{"minReplicas":1,"maxReplicas":2,"gpus":[{"className":"a"}]}`
	own := gpuRelease(rootTenantNamespace, "kubernetes-nodes-pool", kubernetesNodesKind, stored)
	own.Labels[ApplicationNameLabel] = "pool"
	writes := 0
	r := gpuProducerREST(t, kubernetesNodesKind, &writes, tenantHelmRelease(t, "root", rootTenantNamespace, nil), own)
	if err := r.w.Create(context.Background(), passthroughClassA()); err != nil {
		t.Fatal(err)
	}
	app := gpuApplication(rootTenantNamespace, "pool", `{"minReplicas":50,"maxReplicas":2,"gpus":[{"className":"a"}]}`)
	info := concurrencyObjectInfo{transform: func(context.Context, runtime.Object) (runtime.Object, error) { return app.DeepCopy(), nil }}
	_, _, err := r.Update(request.WithNamespace(context.Background(), rootTenantNamespace), "pool", info, nil, nil, false, &metav1.UpdateOptions{})
	if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "minReplicas") {
		t.Fatalf("err=%v, want a minReplicas refusal", err)
	}
}

// The check reads the pool being written, so a stored pool whose minReplicas
// it would refuse still counts its demand against a VM written next to it.
func TestStoredPoolWithUnreadableMinReplicasStillCounts(t *testing.T) {
	stored := `{"minReplicas":"x","maxReplicas":3,"gpus":[{"className":"a"}]}`
	root := tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{"a.gpuclass.cozystack.io/devices": "4"})
	for _, tc := range []struct {
		count   int
		refused bool
	}{{2, true}, {1, false}} {
		writes := 0
		r := gpuProducerREST(t, vmInstanceKind, &writes, root, gpuRelease(rootTenantNamespace, "kubernetes-nodes-pool", kubernetesNodesKind, stored))
		if err := r.w.Create(context.Background(), passthroughClassA()); err != nil {
			t.Fatal(err)
		}
		writes = 0
		ctx := request.WithNamespace(context.Background(), rootTenantNamespace)
		_, err := r.Create(ctx, gpuApplication(rootTenantNamespace, "vm", fmt.Sprintf(`{"gpus":[{"className":"a","count":%d}]}`, tc.count)), nil, &metav1.CreateOptions{})
		if tc.refused {
			if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "3 in use by its VMs and worker pools") {
				t.Errorf("count %d: err=%v, want the stored pool's 3 counted", tc.count, err)
			}
			continue
		}
		if err != nil || writes != 1 {
			t.Errorf("count %d: err=%v writes=%d, want the VM admitted", tc.count, err, writes)
		}
	}
}

// A refused minReplicas does not lock a stored pool in: setting a whole
// number fixes it, and the pool can be deleted.
func TestStoredPoolWithUnreadableMinReplicasCanBeFixedOrDeleted(t *testing.T) {
	stored := `{"minReplicas":"x","maxReplicas":2,"gpus":[{"className":"a"}]}`
	newREST := func() *REST {
		own := gpuRelease(rootTenantNamespace, "kubernetes-nodes-pool", kubernetesNodesKind, stored)
		own.UID, own.ResourceVersion = "original", "7"
		own.Labels[ApplicationNameLabel] = "pool"
		r := gpuProducerREST(t, kubernetesNodesKind, new(int), tenantHelmRelease(t, "root", rootTenantNamespace, nil), own)
		if err := r.w.Create(context.Background(), passthroughClassA()); err != nil {
			t.Fatal(err)
		}
		return r
	}
	ctx := request.WithNamespace(context.Background(), rootTenantNamespace)
	app := gpuApplication(rootTenantNamespace, "pool", `{"minReplicas":1,"maxReplicas":2,"gpus":[{"className":"a"}]}`)
	info := concurrencyObjectInfo{transform: func(context.Context, runtime.Object) (runtime.Object, error) { return app.DeepCopy(), nil }}
	if _, _, err := newREST().Update(ctx, "pool", info, nil, nil, false, &metav1.UpdateOptions{}); err != nil {
		t.Errorf("fixing minReplicas: %v", err)
	}
	if _, _, err := newREST().Delete(ctx, "pool", nil, &metav1.DeleteOptions{}); err != nil {
		t.Errorf("deleting the pool: %v", err)
	}
}

func passthroughClassA() *cozyv1alpha1.GPUClass {
	return &cozyv1alpha1.GPUClass{ObjectMeta: metav1.ObjectMeta{Name: "a"}, Spec: cozyv1alpha1.GPUClassSpec{Mode: cozyv1alpha1.GPUModePassthrough}}
}
