package application

import (
	"context"
	"errors"
	"strings"
	"testing"

	appsv1alpha1 "github.com/cozystack/cozystack/pkg/apis/apps/v1alpha1"
	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	apiextv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/endpoints/request"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func gpuReservation(namespace, name, kind, raw string) *helmv2.HelmRelease {
	return &helmv2.HelmRelease{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name,
		Labels: map[string]string{ApplicationGroupLabel: appsv1alpha1.GroupName, ApplicationKindLabel: kind}},
		Spec: helmv2.HelmReleaseSpec{Values: &apiextv1.JSON{Raw: []byte(raw)}}}
}

func gpuApplication(namespace, name, raw string) *appsv1alpha1.Application {
	return &appsv1alpha1.Application{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}, Spec: &apiextv1.JSON{Raw: []byte(raw)}}
}

func TestTenantOrdinaryAndGPUBudgetsAreIndependentConjunctions(t *testing.T) {
	for _, tc := range []struct {
		name, cpu, gpu string
		denied         bool
	}{
		{name: "both fit", cpu: "1", gpu: "1"},
		{name: "ordinary cannot compensate GPU", cpu: "1", gpu: "3", denied: true},
		{name: "GPU cannot compensate ordinary", cpu: "3", gpu: "1", denied: true},
		{name: "both exceed", cpu: "3", gpu: "3", denied: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{"cpu": "2", "gpuclass.cozystack.io/devices": "2"})
			writes := 0
			r := quotaWriteREST(t, interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				writes++
				return c.Create(ctx, obj, opts...)
			}}, root)
			app := childApplication(t, "example", rootTenantNamespace, map[string]string{"cpu": tc.cpu, "gpuclass.cozystack.io/devices": tc.gpu})
			_, err := r.Create(request.WithNamespace(context.Background(), rootTenantNamespace), app, nil, &metav1.CreateOptions{})
			if tc.denied {
				if !apierrors.IsInvalid(err) || writes != 0 {
					t.Fatalf("err=%v writes=%d, want independent denial before write", err, writes)
				}
			} else if err != nil || writes != 1 {
				t.Fatalf("fit err=%v writes=%d", err, writes)
			}
		})
	}
}

func TestGPUCreateCrossKeyClosureAndChargeOnce(t *testing.T) {
	for _, tc := range []struct {
		name, namespace, class, count string
		root, child                   map[string]string
		existing, want                string
		denied, deep, sibling         bool
	}{
		{name: "exact inherited fit", namespace: "tenant-child", class: "a", count: "2", root: map[string]string{"gpuclass.cozystack.io/devices": "2"}},
		{name: "first inherited excess", namespace: "tenant-child", class: "a", count: "3", root: map[string]string{"gpuclass.cozystack.io/devices": "2"}, denied: true, want: "GPU budget \"gpuclass.cozystack.io/devices\" of tenant pool tenant-root is 2 and 0 is already reserved; this application needs 3"},
		{name: "explicit zero is bounded", namespace: "tenant-child", class: "a", count: "1", root: map[string]string{"gpuclass.cozystack.io/devices": "0"}, denied: true, want: "GPU budget \"gpuclass.cozystack.io/devices\" of tenant pool tenant-root is 0 and 0 is already reserved; this application needs 1"},
		{name: "omitted GPU coordinate stays unbounded", namespace: "tenant-child", class: "a", count: "2", root: map[string]string{"cpu": "1"}},
		{name: "class guarantee consumes total", namespace: "tenant-root", class: "b", count: "1", root: map[string]string{"gpuclass.cozystack.io/devices": "2"}, child: map[string]string{"a.gpuclass.cozystack.io/devices": "2"}, denied: true, want: "GPU budget \"gpuclass.cozystack.io/devices\" of tenant pool tenant-root is 2 and 2 is already reserved; this application needs 1"},
		{name: "total cannot spend another class guarantee", namespace: "tenant-child", class: "b", count: "1", root: map[string]string{"gpuclass.cozystack.io/devices": "2", "a.gpuclass.cozystack.io/devices": "2"}, child: map[string]string{"gpuclass.cozystack.io/devices": "2"}, denied: true, want: "GPU budget \"gpuclass.cozystack.io/devices\" of tenant pool tenant-root is 2 and 2 is already reserved; this application needs 1"},
		{name: "covered child demand charged once", namespace: "tenant-child", class: "a", count: "1", root: map[string]string{"gpuclass.cozystack.io/devices": "2"}, child: map[string]string{"a.gpuclass.cozystack.io/devices": "2"}, existing: `{"gpus":[{"className":"a"}]}`},
		{name: "covered child first excess", namespace: "tenant-child", class: "a", count: "2", root: map[string]string{"gpuclass.cozystack.io/devices": "2"}, child: map[string]string{"a.gpuclass.cozystack.io/devices": "2"}, existing: `{"gpus":[{"className":"a"}]}`, denied: true, want: "GPU budget \"a.gpuclass.cozystack.io/devices\" of tenant pool tenant-child is 2 and 1 is already reserved; this application needs 2"},
		{name: "deep omitted coordinate inherits", namespace: "tenant-child-deep", class: "a", count: "2", root: map[string]string{"gpuclass.cozystack.io/devices": "2"}, child: map[string]string{"cpu": "1"}, deep: true},
		{name: "deep explicit zero remains bounded", namespace: "tenant-child-deep", class: "a", count: "1", root: map[string]string{"gpuclass.cozystack.io/devices": "2"}, child: map[string]string{"a.gpuclass.cozystack.io/devices": "0"}, deep: true, denied: true, want: "GPU budget \"a.gpuclass.cozystack.io/devices\" of tenant pool tenant-child is 0 and 0 is already reserved; this application needs 1"},
		{name: "deep and sibling exact fit", namespace: "tenant-child-deep", class: "a", count: "1", root: map[string]string{"gpuclass.cozystack.io/devices": "2"}, child: map[string]string{"memory": "1Gi"}, deep: true, sibling: true},
		{name: "deep and sibling first excess", namespace: "tenant-child-deep", class: "a", count: "2", root: map[string]string{"gpuclass.cozystack.io/devices": "2"}, child: map[string]string{"memory": "1Gi"}, deep: true, sibling: true, denied: true, want: "GPU budget \"gpuclass.cozystack.io/devices\" of tenant pool tenant-root is 2 and 1 is already reserved; this application needs 2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := tenantHelmRelease(t, "root", rootTenantNamespace, tc.root)
			child := tenantHelmRelease(t, "child", rootTenantNamespace, tc.child)
			objects := []client.Object{root, child}
			if tc.deep {
				objects = append(objects, tenantHelmRelease(t, "deep", "tenant-child", nil))
			}
			if tc.sibling {
				objects = append(objects, tenantHelmRelease(t, "sibling", rootTenantNamespace, nil), gpuReservation("tenant-sibling", "vm-instance-sibling", vmInstanceKind, `{"gpus":[{"className":"a"}]}`))
			}
			if tc.existing != "" {
				objects = append(objects, gpuReservation("tenant-child", "vm-instance-existing", vmInstanceKind, tc.existing))
			}
			writes := 0
			r := gpuProducerREST(t, vmInstanceKind, &writes, append(objects, gpuClass("a"), gpuClass("b"))...)
			app := gpuApplication(tc.namespace, "example", `{"gpus":[{"className":"`+tc.class+`","count":`+tc.count+`}]}`)
			_, err := r.Create(request.WithNamespace(context.Background(), tc.namespace), app, nil, &metav1.CreateOptions{})
			if tc.denied {
				if !apierrors.IsInvalid(err) || writes != 0 || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("err=%v writes=%d, want proven GPU denial", err, writes)
				}
			} else if err != nil || writes != 1 {
				t.Fatalf("fit err=%v writes=%d", err, writes)
			}
		})
	}
}

func TestGPURelevantUnavailableIsSanitizedBeforeWrite(t *testing.T) {
	for _, scenario := range []string{"read failure", "partial list", "missing root", "malformed relevant reservation", "malformed irrelevant reservation", "malformed ordinary coordinate"} {
		t.Run(scenario, func(t *testing.T) {
			root := tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{"gpuclass.cozystack.io/devices": "2"})
			child := tenantHelmRelease(t, "child", rootTenantNamespace, nil)
			objects := []client.Object{root, child}
			if strings.Contains(scenario, "reservation") {
				ns := rootTenantNamespace
				if scenario == "malformed irrelevant reservation" {
					ns = "unrelated"
				}
				objects = append(objects, gpuReservation(ns, "vm-instance-other", vmInstanceKind, `{"gpus":[{"className":"a","count":0}]}`))
			}
			if scenario == "malformed ordinary coordinate" {
				root.Spec.Values = &apiextv1.JSON{Raw: []byte(`{"resourceQuotas":{"cpu":"invalid-quantity","gpuclass.cozystack.io/devices":"2"}}`)}
			}
			writes, lists := 0, 0
			r := gpuProducerREST(t, vmInstanceKind, &writes, append(objects, gpuClass("a"))...)
			wrapped := interceptor.NewClient(r.w, interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, out client.ObjectList, opts ...client.ListOption) error {
				list, ok := out.(*helmv2.HelmReleaseList)
				if !ok {
					return c.List(ctx, out, opts...)
				}
				lists++
				if scenario == "read failure" {
					return errors.New("private backing source identifier")
				}
				if err := c.List(ctx, out, opts...); err != nil {
					return err
				}
				if scenario == "partial list" {
					list.Continue = "private backing source identifier"
				}
				if scenario == "missing root" {
					var kept []helmv2.HelmRelease
					for _, hr := range list.Items {
						if hr.Name != "tenant-root" {
							kept = append(kept, hr)
						}
					}
					list.Items = kept
				}
				return nil
			}})
			r.c, r.w = wrapped, wrapped
			app := gpuApplication("tenant-child", "example", `{"gpus":[{"className":"a"}]}`)
			_, err := r.Create(request.WithNamespace(context.Background(), "tenant-child"), app, nil, &metav1.CreateOptions{})
			if scenario == "malformed irrelevant reservation" || scenario == "malformed ordinary coordinate" {
				if err != nil || writes != 1 {
					t.Fatalf("irrelevant source err=%v writes=%d", err, writes)
				}
				return
			}
			if !apierrors.IsInternalError(err) || writes != 0 || lists != 1 || strings.Contains(err.Error(), "private backing") {
				t.Fatalf("unavailable err=%v writes=%d lists=%d", err, writes, lists)
			}
		})
	}
}
