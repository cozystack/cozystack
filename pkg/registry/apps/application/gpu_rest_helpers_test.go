package application

import (
	"context"
	"testing"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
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

func gpuProducerREST(t *testing.T, kind string, writes *int, objects ...client.Object) *REST {
	t.Helper()
	base := newTenantREST(t, withCanonicalRoot(t, objects...)...)
	if err := cozyv1alpha1.AddToScheme(base.w.Scheme()); err != nil {
		t.Fatal(err)
	}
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
