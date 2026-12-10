package application

import (
	"context"
	"strings"
	"testing"

	cozyv1alpha1 "github.com/cozystack/cozystack/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/endpoints/request"
)

// CAPI starts a new pool at its min-size annotation without comparing it with
// the max, so a pool with class entries whose minReplicas is above maxReplicas
// would start more class GPUs than the budget charges for. Pools without class
// entries reserve no budget and keep rendering and admitting min above max.
func TestWorkerMinReplicasAboveMaxIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name, raw string
		refused   bool
	}{
		{name: "class pool min above max", raw: `{"minReplicas":50,"maxReplicas":1,"gpus":[{"className":"a"}]}`, refused: true},
		{name: "class pool min above default max", raw: `{"minReplicas":11,"gpus":[{"className":"a"}]}`, refused: true},
		{name: "pool without GPUs keeps min above max", raw: `{"minReplicas":3,"maxReplicas":2}`},
		{name: "raw-name pool keeps min above max", raw: `{"minReplicas":3,"maxReplicas":2,"gpus":[{"name":"nvidia.com/AD102GL_L40S"}]}`},
		{name: "min equal max", raw: `{"minReplicas":2,"maxReplicas":2,"gpus":[{"className":"a"}]}`},
		{name: "min below max", raw: `{"minReplicas":1,"maxReplicas":2,"gpus":[{"className":"a"}]}`},
		{name: "defaults", raw: `{"gpus":[{"className":"a"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writes := 0
			r := gpuProducerREST(t, kubernetesNodesKind, &writes, tenantHelmRelease(t, "root", rootTenantNamespace, nil))
			class := &cozyv1alpha1.GPUClass{ObjectMeta: metav1.ObjectMeta{Name: "a"}, Spec: cozyv1alpha1.GPUClassSpec{Mode: cozyv1alpha1.GPUModePassthrough}}
			if err := r.w.Create(context.Background(), class); err != nil {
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
