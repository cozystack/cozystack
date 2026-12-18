package application

import (
	"context"
	"testing"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	cozyv1alpha1 "github.com/cozystack/cozystack/api/v1alpha1"
	appsv1alpha1 "github.com/cozystack/cozystack/pkg/apis/apps/v1alpha1"
	"github.com/cozystack/cozystack/pkg/config"
)

// withCanonicalRoot adds the root tenant release unless the fixture has one.
func withCanonicalRoot(t *testing.T, objects ...client.Object) []client.Object {
	t.Helper()
	for _, obj := range objects {
		if hr, ok := obj.(*helmv2.HelmRelease); ok && hr.Namespace == rootTenantNamespace && hr.Name == testTenantPrefix+"root" {
			return objects
		}
	}
	return append(objects, tenantHelmRelease(t, "root", rootTenantNamespace, nil))
}

// newTenantRESTExact keeps the fixture as given, without a root release.
func newTenantRESTExact(t *testing.T, objects ...client.Object) *REST {
	t.Helper()
	return newTenantREST(t, objects...)
}

// quotaWriteREST serves Tenant writes through funcs on top of the fixture.
func quotaWriteREST(t *testing.T, funcs interceptor.Funcs, objects ...client.Object) *REST {
	t.Helper()
	base := newTenantREST(t, withCanonicalRoot(t, objects...)...)
	c := interceptor.NewClient(base.w, funcs)
	return NewREST(c, c, nil, &config.Resource{Application: config.ApplicationConfig{Kind: "Tenant", Plural: "tenants", Singular: "tenant"}, Release: config.ReleaseConfig{Prefix: testTenantPrefix}})
}

// gpuClass is a passthrough class that a fixture names; a VM or a worker pool
// can add a class entry only for a class that exists.
func gpuClass(name string) *cozyv1alpha1.GPUClass {
	return &cozyv1alpha1.GPUClass{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: cozyv1alpha1.GPUClassSpec{Mode: cozyv1alpha1.GPUModePassthrough}}
}

// storeGPUClasses writes classes past any counting interceptor built on c.
func storeGPUClasses(t *testing.T, c client.Client, classes ...*cozyv1alpha1.GPUClass) {
	t.Helper()
	if err := cozyv1alpha1.AddToScheme(c.Scheme()); err != nil {
		t.Fatal(err)
	}
	for _, class := range classes {
		if err := c.Create(context.Background(), class); err != nil {
			t.Fatal(err)
		}
	}
}

// gpuProducerREST stores GPUClass objects among objects directly, so they are
// not counted as writes.
func gpuProducerREST(t *testing.T, kind string, writes *int, objects ...client.Object) *REST {
	t.Helper()
	var classes []*cozyv1alpha1.GPUClass
	var others []client.Object
	for _, obj := range objects {
		if class, ok := obj.(*cozyv1alpha1.GPUClass); ok {
			classes = append(classes, class)
			continue
		}
		others = append(others, obj)
	}
	base := newTenantREST(t, withCanonicalRoot(t, others...)...)
	storeGPUClasses(t, base.w, classes...)
	c := interceptor.NewClient(base.w, interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
		*writes++
		return c.Create(ctx, obj, opts...)
	}})
	prefix, plural := "vm-instance-", "vminstances"
	switch kind {
	case kubernetesNodesKind:
		prefix, plural = "kubernetes-nodes-", "kubernetesnodes"
	case "Tenant":
		prefix, plural = "tenant-", "tenants"
	}
	r := NewREST(c, c, c, &config.Resource{Application: config.ApplicationConfig{Kind: kind, Plural: plural, Singular: plural}, Release: config.ReleaseConfig{Prefix: prefix}})
	r.gvk = schema.GroupVersionKind{Group: appsv1alpha1.GroupName, Version: "v1alpha1", Kind: kind}
	return r
}
