package application

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	cozyv1alpha1 "github.com/cozystack/cozystack/api/v1alpha1"
	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apiserver/pkg/endpoints/request"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// A reservation read that fails or comes back partial at any point of a write
// is an unavailable source: a sanitized 500, never a quota refusal, with no
// write and no second attempt.
func TestGPUSourceFailureIsSanitizedOnEveryWritePath(t *testing.T) {
	for _, kind := range []string{vmInstanceKind, kubernetesNodesKind, "Tenant"} {
		for _, op := range []string{"create", "update"} {
			run := func(t *testing.T, failAt int, partial bool) (writes, lists, callbacks int, err error) {
				t.Helper()
				prefix := map[string]string{vmInstanceKind: "vm-instance-", kubernetesNodesKind: "kubernetes-nodes-", "Tenant": "tenant-"}[kind]
				objects := []client.Object{tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{"gpuclass.cozystack.io/devices": "2"})}
				if op == "update" {
					own := gpuReservation(rootTenantNamespace, prefix+"example", kind, gpuUpdateValues(kind, 1))
					own.UID, own.ResourceVersion = "original", "7"
					objects = append(objects, own)
				}
				creates := 0
				r := gpuProducerREST(t, kind, &creates, objects...)
				class := &cozyv1alpha1.GPUClass{ObjectMeta: metav1.ObjectMeta{Name: "a"}, Spec: cozyv1alpha1.GPUClassSpec{Mode: cozyv1alpha1.GPUModePassthrough}}
				if err := r.w.Create(context.Background(), class); err != nil {
					t.Fatal(err)
				}
				wrapped := interceptor.NewClient(r.w, interceptor.Funcs{
					List: func(ctx context.Context, c client.WithWatch, obj client.ObjectList, opts ...client.ListOption) error {
						list, ok := obj.(*helmv2.HelmReleaseList)
						if !ok {
							return c.List(ctx, obj, opts...)
						}
						lists++
						if lists == failAt && !partial {
							return errors.New("private backing source identifier")
						}
						if err := c.List(ctx, obj, opts...); err != nil {
							return err
						}
						if lists == failAt {
							list.Continue = "private backing source identifier"
						}
						return nil
					},
					Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
						writes++
						return c.Create(ctx, obj, opts...)
					},
					Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
						writes++
						return c.Update(ctx, obj, opts...)
					},
				})
				r.c, r.w = wrapped, wrapped
				ctx := request.WithNamespace(context.Background(), rootTenantNamespace)
				if op == "create" {
					_, err = r.Create(ctx, gpuApplication(rootTenantNamespace, "example", gpuUpdateValues(kind, 1)), nil, &metav1.CreateOptions{})
					return writes, lists, 0, err
				}
				app := gpuApplication(rootTenantNamespace, "example", gpuUpdateValues(kind, 2))
				info := concurrencyObjectInfo{transform: func(context.Context, runtime.Object) (runtime.Object, error) {
					callbacks++
					return app.DeepCopy(), nil
				}}
				_, _, err = r.Update(ctx, "example", info, nil, nil, false, &metav1.UpdateOptions{})
				return writes, lists, callbacks, err
			}
			t.Run(kind+"/"+op, func(t *testing.T) {
				writes, total, _, err := run(t, 0, false)
				if err != nil || writes != 1 || total == 0 {
					t.Fatalf("control err=%v writes=%d lists=%d, want one fitting write", err, writes, total)
				}
				for failAt := 1; failAt <= total; failAt++ {
					for _, partial := range []bool{false, true} {
						t.Run(fmt.Sprintf("list%d/partial=%v", failAt, partial), func(t *testing.T) {
							writes, lists, callbacks, err := run(t, failAt, partial)
							if !apierrors.IsInternalError(err) || strings.Contains(err.Error(), "private backing") {
								t.Fatalf("err=%v, want a sanitized internal error", err)
							}
							if writes != 0 || lists != failAt || op == "update" && callbacks != 1 {
								t.Fatalf("writes=%d lists=%d callbacks=%d, want no write and no second attempt", writes, lists, callbacks)
							}
						})
					}
				}
			})
		}
	}
}
