package application

import (
	"context"
	"testing"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apiserver/pkg/endpoints/request"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// A release deleted between the update's snapshot and the GPU reservation
// list is a change to the record being written, not an unavailable source:
// the attempt restarts and reports the deletion.
func TestGPUUpdateOfAConcurrentlyDeletedReleaseIsNotFound(t *testing.T) {
	root := tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{"gpuclass.cozystack.io/devices": "4"})
	own := gpuReservation(rootTenantNamespace, "vm-instance-example", vmInstanceKind, `{"gpus":[{"className":"a"}]}`)
	own.UID, own.ResourceVersion = "original", "7"
	creates := 0
	r := gpuProducerREST(t, vmInstanceKind, &creates, root, own, gpuClass("a"))
	deleted, writes := false, 0
	wrapped := interceptor.NewClient(r.w, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, obj client.ObjectList, opts ...client.ListOption) error {
			if _, ok := obj.(*helmv2.HelmReleaseList); ok && !deleted {
				deleted = true
				if err := c.Delete(ctx, own.DeepCopy()); err != nil {
					return err
				}
			}
			return c.List(ctx, obj, opts...)
		},
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			writes++
			return c.Update(ctx, obj, opts...)
		},
	})
	r.c, r.w = wrapped, wrapped
	app := gpuApplication(rootTenantNamespace, "example", `{"gpus":[{"className":"a","count":2}]}`)
	info := concurrencyObjectInfo{transform: func(context.Context, runtime.Object) (runtime.Object, error) { return app.DeepCopy(), nil }}
	_, _, err := r.Update(request.WithNamespace(context.Background(), rootTenantNamespace), "example", info, nil, nil, false, &metav1.UpdateOptions{})
	if !deleted || !apierrors.IsNotFound(err) || writes != 0 {
		t.Fatalf("deleted=%v err=%v writes=%d, want NotFound after the restarted attempt", deleted, err, writes)
	}
}
