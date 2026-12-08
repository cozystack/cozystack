package application

import (
	"context"
	"errors"
	"fmt"
	"testing"

	cozyv1alpha1 "github.com/cozystack/cozystack/api/v1alpha1"
	appsv1alpha1 "github.com/cozystack/cozystack/pkg/apis/apps/v1alpha1"
	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	apiextv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apiserver/pkg/endpoints/request"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func gpuUpdateValues(kind string, count int) string {
	if kind == "Tenant" {
		return fmt.Sprintf(`{"resourceQuotas":{"gpuclass.cozystack.io/devices":"%d"}}`, count)
	}
	if count == 0 {
		return `{}`
	}
	if kind == kubernetesNodesKind {
		return fmt.Sprintf(`{"maxReplicas":1,"gpus":[{"className":"a","count":%d}]}`, count)
	}
	return fmt.Sprintf(`{"gpus":[{"className":"a","count":%d}]}`, count)
}

func TestGPUOwnSourceChangeRechecksTheWholeAttempt(t *testing.T) {
	for _, kind := range []string{vmInstanceKind, kubernetesNodesKind, "Tenant"} {
		for _, change := range []string{"resource version", "UID at the same version"} {
			for _, limit := range []string{"0", "1"} {
				t.Run(kind+"/"+change+"/limit="+limit, func(t *testing.T) {
					root := tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{"gpuclass.cozystack.io/devices": limit})
					prefix := map[string]string{vmInstanceKind: "vm-instance-", kubernetesNodesKind: "kubernetes-nodes-", "Tenant": "tenant-"}[kind]
					own := gpuReservation(rootTenantNamespace, prefix+"example", kind, gpuUpdateValues(kind, 2))
					own.UID, own.ResourceVersion = "original", "7"
					creates := 0
					r := gpuProducerREST(t, kind, &creates, root, own)
					if kind == kubernetesNodesKind {
						class := &cozyv1alpha1.GPUClass{ObjectMeta: metav1.ObjectMeta{Name: "a"}, Spec: cozyv1alpha1.GPUClassSpec{Mode: cozyv1alpha1.GPUModePassthrough}}
						if err := r.w.Create(context.Background(), class); err != nil {
							t.Fatal(err)
						}
					}
					fresh := false
					writes, callbacks, admissions := 0, 0, 0
					freshUID := change == "UID at the same version"
					projectFresh := func(hr *helmv2.HelmRelease) {
						if fresh && freshUID && client.ObjectKeyFromObject(hr) == client.ObjectKeyFromObject(own) {
							hr.UID = "replacement"
							hr.Spec.Values = &apiextv1.JSON{Raw: []byte(gpuUpdateValues(kind, 0))}
						}
					}
					wrapped := interceptor.NewClient(r.w, interceptor.Funcs{
						Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
							if err := c.Get(ctx, key, obj, opts...); err != nil {
								return err
							}
							if hr, ok := obj.(*helmv2.HelmRelease); ok {
								projectFresh(hr)
							}
							return nil
						},
						List: func(ctx context.Context, c client.WithWatch, obj client.ObjectList, opts ...client.ListOption) error {
							list, ok := obj.(*helmv2.HelmReleaseList)
							if !ok {
								return c.List(ctx, obj, opts...)
							}
							if !fresh {
								if !freshUID {
									live := &helmv2.HelmRelease{}
									if err := c.Get(ctx, client.ObjectKeyFromObject(own), live); err != nil {
										return err
									}
									live.Spec.Values = &apiextv1.JSON{Raw: []byte(gpuUpdateValues(kind, 0))}
									if err := c.Update(ctx, live); err != nil {
										return err
									}
								}
								fresh = true
							}
							if err := c.List(ctx, obj, opts...); err != nil {
								return err
							}
							for i := range list.Items {
								projectFresh(&list.Items[i])
							}
							return nil
						},
						Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
							writes++
							return c.Update(ctx, obj, opts...)
						},
					})
					r.c, r.w = wrapped, wrapped
					expectOld := func(old runtime.Object) {
						t.Helper()
						want := "2"
						if callbacks > 1 {
							want = "0"
						}
						raw := specRaw(old.(*appsv1alpha1.Application))
						demand, err := gpuDemand(kind, raw)
						if kind == "Tenant" {
							demand, err = gpuDeclarations(raw)
						}
						q := demand["gpuclass.cozystack.io/devices"]
						if err != nil || q.Cmp(resource.MustParse(want)) != 0 {
							t.Fatalf("callback%d old=%s want=%s err=%v", callbacks, q.String(), want, err)
						}
					}
					app := gpuApplication(rootTenantNamespace, "example", gpuUpdateValues(kind, 1))
					info := concurrencyObjectInfo{transform: func(_ context.Context, old runtime.Object) (runtime.Object, error) {
						callbacks++
						expectOld(old)
						old.(*appsv1alpha1.Application).Spec.Raw = []byte(`{}`)
						return app.DeepCopy(), nil
					}}
					_, _, err := r.Update(request.WithNamespace(context.Background(), rootTenantNamespace), "example", info, nil, func(_ context.Context, _, old runtime.Object) error {
						admissions++
						expectOld(old)
						return nil
					}, false, &metav1.UpdateOptions{})
					if callbacks != 2 || admissions != 2 || !fresh {
						t.Fatalf("callbacks=%d admissions=%d fresh=%v err=%v", callbacks, admissions, fresh, err)
					}
					if limit == "0" {
						if !apierrors.IsInvalid(err) || writes != 0 {
							t.Fatalf("fresh zero budget err=%v writes=%d", err, writes)
						}
					} else if err != nil || writes != 1 {
						t.Fatalf("fresh fitting budget err=%v writes=%d", err, writes)
					}
				})
			}
		}
	}
}

func TestGPUUpdateKeepsRawSavedDebtAndDoesNotRetrySourceFailure(t *testing.T) {
	for _, failSource := range []bool{false, true} {
		t.Run(fmt.Sprint(failSource), func(t *testing.T) {
			root := tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{"gpuclass.cozystack.io/devices": "0"})
			own := gpuReservation(rootTenantNamespace, "vm-instance-example", vmInstanceKind, `{"gpus":[{"className":"a","count":2}]}`)
			own.UID, own.ResourceVersion = "original", "7"
			creates := 0
			r := gpuProducerREST(t, vmInstanceKind, &creates, root, own)
			writes, callbacks := 0, 0
			wrapped := interceptor.NewClient(r.w, interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, obj client.ObjectList, opts ...client.ListOption) error {
					if _, ok := obj.(*helmv2.HelmReleaseList); ok && failSource {
						return errors.New("private backing source identifier")
					}
					return c.List(ctx, obj, opts...)
				},
				Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					writes++
					return c.Update(ctx, obj, opts...)
				},
			})
			r.c, r.w = wrapped, wrapped
			app := gpuApplication(rootTenantNamespace, "example", `{"gpus":[{"className":"a"}]}`)
			info := concurrencyObjectInfo{transform: func(_ context.Context, old runtime.Object) (runtime.Object, error) {
				callbacks++
				old.(*appsv1alpha1.Application).Spec.Raw = []byte(`{}`)
				return app.DeepCopy(), nil
			}}
			_, _, err := r.Update(request.WithNamespace(context.Background(), rootTenantNamespace), "example", info, nil, nil, false, &metav1.UpdateOptions{})
			if callbacks != 1 {
				t.Fatalf("callbacks=%d, want one whole attempt", callbacks)
			}
			if failSource {
				if !apierrors.IsInternalError(err) || writes != 0 {
					t.Fatalf("source failure err=%v writes=%d", err, writes)
				}
			} else if err != nil || writes != 1 {
				t.Fatalf("saved raw shrink err=%v writes=%d", err, writes)
			}
		})
	}
}

// A release whose stored GPU entries predate the selector rules keeps taking
// writes that leave those entries alone; editing them applies the rules.
func TestGPUUpdateKeepsUnchangedLegacyEntries(t *testing.T) {
	legacy := `{"gpus":[{"name":"nvidia.com/X","count":2}],"running":true}`
	r := gpuProducerREST(t, vmInstanceKind, new(int), tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{"gpuclass.cozystack.io/devices": "1"}))
	for _, tc := range []struct {
		name, next string
		refused    bool
	}{
		{name: "another field changes", next: `{"gpus":[{"name":"nvidia.com/X","count":2}],"running":false}`},
		{name: "the same entries in another key order", next: `{"running":false,"gpus":[{"count":2,"name":"nvidia.com/X"}]}`},
		{name: "the legacy entry is edited", next: `{"gpus":[{"name":"nvidia.com/Y","count":2}],"running":false}`, refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			errs, err := r.validateGPUBudget(context.Background(), gpuApplication(rootTenantNamespace, "example", tc.next), []byte(legacy))
			if refused := err != nil || len(errs) > 0; refused != tc.refused {
				t.Fatalf("errs=%v err=%v, want refused=%v", errs, err, tc.refused)
			}
		})
	}
}

// Only a list of raw names, which no GPU budget counts, is kept unchecked
// while it stays unchanged. Stored class entries that cannot be read are
// refused on any write, since their demand could have grown with it.
func TestGPUUpdateChecksUnreadableClassEntries(t *testing.T) {
	for _, tc := range []struct {
		name, kind, old, next string
		refused               bool
	}{
		{name: "worker pool with an unreadable class entry", kind: kubernetesNodesKind, old: `{"maxReplicas":1,"gpus":[{"className":"a","count":0}]}`, next: `{"maxReplicas":10,"gpus":[{"className":"a","count":0}]}`, refused: true},
		{name: "VM with an unreadable class entry", kind: vmInstanceKind, old: `{"running":true,"gpus":[{"className":"a","count":0}]}`, next: `{"running":false,"gpus":[{"className":"a","count":0}]}`, refused: true},
		{name: "worker pool with legacy raw entries", kind: kubernetesNodesKind, old: `{"maxReplicas":1,"gpus":[{"name":"nvidia.com/X","count":2}]}`, next: `{"maxReplicas":10,"gpus":[{"name":"nvidia.com/X","count":2}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := gpuProducerREST(t, tc.kind, new(int), tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{"gpuclass.cozystack.io/devices": "1"}))
			errs, err := r.validateGPUBudget(context.Background(), gpuApplication(rootTenantNamespace, "example", tc.next), []byte(tc.old))
			if refused := err != nil || len(errs) > 0; refused != tc.refused {
				t.Fatalf("errs=%v err=%v, want refused=%v", errs, err, tc.refused)
			}
		})
	}
}

// A neighbour whose stored gpus list holds raw names only reserves nothing
// under a GPU budget, so it does not stop other writes from being decided;
// an unreadable neighbour with a class entry still does.
func TestGPUSnapshotSkipsLegacyRawNeighbours(t *testing.T) {
	for _, tc := range []struct {
		name, neighbour string
		refused         bool
	}{
		{name: "legacy raw neighbour", neighbour: `{"gpus":[{"name":"nvidia.com/X","count":2}]}`},
		{name: "unreadable class neighbour", neighbour: `{"gpus":[{"className":"a","count":0}]}`, refused: true},
	} {
		for _, kind := range []string{vmInstanceKind, "Tenant"} {
			t.Run(tc.name+"/"+kind, func(t *testing.T) {
				objects := []client.Object{
					tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{"gpuclass.cozystack.io/devices": "4"}),
					tenantHelmRelease(t, "a", rootTenantNamespace, nil),
					tenantHelmRelease(t, "b", rootTenantNamespace, nil),
					gpuReservation("tenant-a", "vm-instance-legacy", vmInstanceKind, tc.neighbour),
				}
				creates := 0
				r := gpuProducerREST(t, kind, &creates, objects...)
				app := gpuApplication("tenant-b", "example", `{"gpus":[{"className":"a","count":1}]}`)
				namespace := "tenant-b"
				if kind == "Tenant" {
					app = gpuApplication(rootTenantNamespace, "c", `{"resourceQuotas":{"gpuclass.cozystack.io/devices":"2"}}`)
					namespace = rootTenantNamespace
				}
				_, err := r.Create(request.WithNamespace(context.Background(), namespace), app, nil, &metav1.CreateOptions{})
				if refused := err != nil; refused != tc.refused {
					t.Fatalf("err=%v creates=%d, want refused=%v", err, creates, tc.refused)
				}
			})
		}
	}
}
