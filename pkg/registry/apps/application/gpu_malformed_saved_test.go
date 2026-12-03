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

// A write's own malformed saved values carry no prior debt to repair, so
// the incoming values are judged on their own: over budget is a proven
// denial, not an unavailable computation.
func TestGPUMalformedSavedValuesAreJudgedStrictly(t *testing.T) {
	for _, tc := range []struct {
		name, next string
		denied     bool
	}{
		{name: "repair within budget", next: `{"gpus":[{"className":"a"}]}`},
		{name: "repair over budget", next: `{"gpus":[{"className":"a","count":2}]}`, denied: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{"gpuclass.cozystack.io/devices": "1"})
			own := gpuReservation(rootTenantNamespace, "vm-instance-example", vmInstanceKind, `{"gpus":[{"className":"a","count":"invalid"}]}`)
			own.UID, own.ResourceVersion = "original", "7"
			creates := 0
			r := gpuProducerREST(t, vmInstanceKind, &creates, root, own, gpuClass("a"))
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
