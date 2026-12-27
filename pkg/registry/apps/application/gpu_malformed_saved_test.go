package application

import (
	"context"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apiserver/pkg/endpoints/request"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// A write's own malformed saved values count nothing, so the incoming values
// are judged on their own: over budget is a refusal, not an unavailable
// computation.
func TestGPUMalformedSavedValuesAreJudgedStrictly(t *testing.T) {
	for _, tc := range malformedSavedCases {
		t.Run(tc.name, func(t *testing.T) {
			root := tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{"gpuclass.cozystack.io/devices": "1"})
			own := gpuRelease(rootTenantNamespace, "vm-instance-example", vmInstanceKind, `{"gpus":[{"className":"a","count":"invalid"}]}`)
			own.UID, own.ResourceVersion = "original", "7"
			objects := []client.Object{root, own, gpuClass("a")}
			if tc.overBudget {
				objects = append(objects,
					gpuRelease(rootTenantNamespace, "vm-instance-first", vmInstanceKind, `{"gpus":[{"className":"a"}]}`),
					gpuRelease(rootTenantNamespace, "vm-instance-second", vmInstanceKind, `{"gpus":[{"className":"a"}]}`))
			}
			creates := 0
			r := gpuProducerREST(t, vmInstanceKind, &creates, objects...)
			writes := 0
			wrapped := interceptor.NewClient(r.w, interceptor.Funcs{Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				writes++
				return c.Update(ctx, obj, opts...)
			}})
			r.c, r.w = wrapped, wrapped
			app := gpuApplication(rootTenantNamespace, "example", tc.next)
			info := concurrencyObjectInfo{transform: func(context.Context, runtime.Object) (runtime.Object, error) { return app.DeepCopy(), nil }}
			_, _, err := r.Update(request.WithNamespace(context.Background(), rootTenantNamespace), "example", info, nil, nil, false, &metav1.UpdateOptions{})
			if tc.denied {
				if !apierrors.IsInvalid(err) || writes != 0 {
					t.Fatalf("err=%v writes=%d, want proven denial", err, writes)
				}
				return
			}
			if err != nil || writes != 1 {
				t.Fatalf("err=%v writes=%d", err, writes)
			}
		})
	}
}

var malformedSavedCases = []struct {
	name, next         string
	overBudget, denied bool
}{
	{name: "repair within budget", next: `{"gpus":[{"className":"a"}]}`},
	{name: "repair over budget", next: `{"gpus":[{"className":"a","count":2}]}`, denied: true},
	{name: "drop the GPUs of a pool over its budget", next: `{"memory":"1Gi"}`, overBudget: true},
	{name: "take a GPU in a pool over its budget", next: `{"gpus":[{"className":"a"}]}`, overBudget: true, denied: true},
}
