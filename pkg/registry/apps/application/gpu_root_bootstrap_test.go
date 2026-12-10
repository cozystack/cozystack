package application

import (
	"context"
	"testing"

	"github.com/cozystack/cozystack/pkg/config"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/endpoints/request"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// The ordinary quota path admits a write in tenant-root when the root
// HelmRelease is absent and nothing shows a hierarchy; the GPU path must
// agree, and must refuse once such evidence exists.
func TestGPURootWithoutReleaseFollowsOwnerEvidence(t *testing.T) {
	for _, scenario := range []string{"bootstrap", "child tenant record", "root quota enforcement"} {
		t.Run(scenario, func(t *testing.T) {
			writes := 0
			base := newTenantRESTExact(t)
			storeGPUClasses(t, base.w, gpuClass("a"))
			counted := interceptor.NewClient(base.w, interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				writes++
				return c.Create(ctx, obj, opts...)
			}})
			r := NewREST(counted, counted, counted, &config.Resource{Application: config.ApplicationConfig{Kind: vmInstanceKind, Plural: "vminstances", Singular: "vminstance"}, Release: config.ReleaseConfig{Prefix: "vm-instance-"}})
			switch scenario {
			case "child tenant record":
				if err := r.w.Create(context.Background(), tenantHelmRelease(t, "child", rootTenantNamespace, nil)); err != nil {
					t.Fatal(err)
				}
			case "root quota enforcement":
				rq := &corev1.ResourceQuota{ObjectMeta: metav1.ObjectMeta{Namespace: rootTenantNamespace, Name: tenantChartQuotaName},
					Spec: corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("0")}}}
				if err := r.w.Create(context.Background(), rq); err != nil {
					t.Fatal(err)
				}
			}
			writes = 0
			ctx := request.WithNamespace(context.Background(), rootTenantNamespace)
			_, err := r.Create(ctx, gpuApplication(rootTenantNamespace, "example", `{"gpus":[{"className":"a"}]}`), nil, &metav1.CreateOptions{})
			if scenario == "bootstrap" {
				if err != nil || writes != 1 {
					t.Fatalf("bootstrap err=%v writes=%d", err, writes)
				}
				return
			}
			if !apierrors.IsInternalError(err) || writes != 0 {
				t.Fatalf("missing root with evidence err=%v writes=%d", err, writes)
			}
		})
	}
}
