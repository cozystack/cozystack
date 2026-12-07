package application

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/endpoints/request"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	cozyv1alpha1 "github.com/cozystack/cozystack/api/v1alpha1"
	appsv1alpha1 "github.com/cozystack/cozystack/pkg/apis/apps/v1alpha1"
	"github.com/cozystack/cozystack/pkg/config"
)

// Two creates that each fit a budget of one GPU must not both be admitted.
// Admission decides each write on its own read of the tenant tree, so only a
// lock that every write to the budget takes can order them. That lock is
// expected from the shared per-pool quota lock of cozystack/cozystack#5397;
// remove the skip when GPU budget writes take it.
func TestConcurrentGPUCreatesUnderOneBudget(t *testing.T) {
	t.Skip("GPU budget writes are not serialized yet; the shared quota lock of cozystack/cozystack#5397 is expected to order them")
	base := newTenantREST(t, withCanonicalRoot(t, tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{classAKey: "1", totalGPU: "1"}))...)
	if err := cozyv1alpha1.AddToScheme(base.w.Scheme()); err != nil {
		t.Fatal(err)
	}
	// Both writes reach storage only once both have decided, or after a
	// second if one is held back, as a lock would hold it.
	var arrivals atomic.Int32
	bothDecided := make(chan struct{})
	c := interceptor.NewClient(base.w, interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
		if _, ok := obj.(*helmv2.HelmRelease); ok {
			if arrivals.Add(1) == 2 {
				close(bothDecided)
			}
			select {
			case <-bothDecided:
			case <-time.After(time.Second):
			}
		}
		return c.Create(ctx, obj, opts...)
	}})
	r := NewREST(c, c, c, &config.Resource{Application: config.ApplicationConfig{Kind: vmInstanceKind, Plural: "vminstances", Singular: "vminstances"}, Release: config.ReleaseConfig{Prefix: "vm-instance-"}})
	r.gvk = schema.GroupVersionKind{Group: appsv1alpha1.GroupName, Version: "v1alpha1", Kind: vmInstanceKind}

	var admitted atomic.Int32
	var writers sync.WaitGroup
	for _, name := range []string{"first", "second"} {
		writers.Add(1)
		go func() {
			defer writers.Done()
			app := gpuApplication(rootTenantNamespace, name, `{"gpus":[{"className":"a","count":1}]}`)
			if _, err := r.Create(request.WithNamespace(context.Background(), rootTenantNamespace), app, nil, &metav1.CreateOptions{}); err == nil {
				admitted.Add(1)
			}
		}()
	}
	writers.Wait()
	if n := admitted.Load(); n > 1 {
		t.Fatalf("%d creates admitted under a budget of 1 GPU", n)
	}
}
