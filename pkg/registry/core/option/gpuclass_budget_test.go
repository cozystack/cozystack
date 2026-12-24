// SPDX-License-Identifier: Apache-2.0

package option

import (
	"context"
	"errors"
	"strings"
	"testing"

	applicationstorage "github.com/cozystack/cozystack/pkg/registry/apps/application"
	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	apiextv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apiserver/pkg/endpoints/request"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// The catalog reads the tenant tree once for every class it offers, and a
// class bounded only by the total is offered what the total has left.
func TestGPUCatalogReadsTheTenantTreeOnce(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := helmv2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	release := func(namespace, name, kind, raw string) *helmv2.HelmRelease {
		return &helmv2.HelmRelease{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name,
			Labels: map[string]string{applicationstorage.ApplicationGroupLabel: "apps.cozystack.io", applicationstorage.ApplicationKindLabel: kind}},
			Spec: helmv2.HelmReleaseSpec{Values: &apiextv1.JSON{Raw: []byte(raw)}}}
	}
	reads := 0
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		release("tenant-root", "tenant-root", "Tenant", `{"resourceQuotas":{"gpuclass.cozystack.io/devices":"4"}}`),
		release("tenant-root", "tenant-child", "Tenant", `{"resourceQuotas":{"a.gpuclass.cozystack.io/devices":"2"}}`),
		release("tenant-child", "vm-instance-child", "VMInstance", `{"gpus":[{"className":"a"}]}`),
		release("tenant-root", "kubernetes-nodes-root", "KubernetesNodes", `{"gpus":[{"className":"b"}],"maxReplicas":1}`),
	).WithInterceptorFuncs(interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, out client.ObjectList, opts ...client.ListOption) error {
		reads++
		return c.List(ctx, out, opts...)
	}}).Build()
	a := gpuCatalogClass("a", "example.com/shared", "passthrough")
	a.SetUID("recreated-a-uid")
	dyn := gpuCatalogClient(a, gpuCatalogClass("b", "example.com/shared", "passthrough"))
	items, err := GPUClassProvider(dyn, applicationstorage.GPURemainingBudget(reader))(context.Background(), "tenant-root")
	if err != nil || reads != 1 || len(items) != 2 {
		t.Fatalf("items=%v reads=%d err=%v", items, reads, err)
	}
	for _, item := range items {
		if item.RemainingBudget == nil || *item.RemainingBudget != 2 {
			t.Errorf("%s remainingBudget=%v, want the 2 the root's total has left after the child's VM and the root's pool", item.Value, item.RemainingBudget)
		}
	}
}

// A release list that fails or comes back partial makes the whole catalog
// unavailable: a sanitized 500 from one read, never a zero or unbounded offer.
func TestGPUCatalogSourceFailureIsSanitized(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := helmv2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	root := &helmv2.HelmRelease{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-root", Name: "tenant-root",
		Labels: map[string]string{applicationstorage.ApplicationGroupLabel: "apps.cozystack.io", applicationstorage.ApplicationKindLabel: "Tenant"}},
		Spec: helmv2.HelmReleaseSpec{Values: &apiextv1.JSON{Raw: []byte(`{"resourceQuotas":{"gpuclass.cozystack.io/devices":"4"}}`)}}}
	for _, partial := range []bool{false, true} {
		reads := 0
		reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(root).WithInterceptorFuncs(interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, out client.ObjectList, opts ...client.ListOption) error {
			reads++
			if !partial {
				return errors.New("private backing source identifier")
			}
			if err := c.List(ctx, out, opts...); err != nil {
				return err
			}
			out.(*helmv2.HelmReleaseList).Continue = "private backing source identifier"
			return nil
		}}).Build()
		dyn := gpuCatalogClient(gpuCatalogClass("a", "example.com/a", "passthrough"))
		r := NewREST(map[string]providerFunc{"gpuclass": GPUClassProvider(dyn, applicationstorage.GPURemainingBudget(reader))})
		obj, err := r.Get(request.WithNamespace(context.Background(), "tenant-root"), "gpuclass", &metav1.GetOptions{})
		if obj != nil || !apierrors.IsInternalError(err) || strings.Contains(err.Error(), "private backing") || reads != 1 {
			t.Fatalf("partial=%v object=%v err=%v reads=%d, want one sanitized 500", partial, obj, err, reads)
		}
	}
}
