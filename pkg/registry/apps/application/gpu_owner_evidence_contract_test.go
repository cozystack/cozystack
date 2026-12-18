package application

import (
	"context"
	"errors"
	"testing"

	"github.com/cozystack/cozystack/internal/quota"
	"github.com/cozystack/cozystack/pkg/config"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/endpoints/request"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestGPUUnownedNamespaceRequiresCompleteOwnerEvidence(t *testing.T) {
	for _, scenario := range []string{"bootstrap", "foreign quota", "chart zero evidence", "allocated zero evidence", "evidence read failure", "partial evidence", "missing root canonical hierarchy", "missing owner child record", "missing root allocated elsewhere"} {
		t.Run(scenario, func(t *testing.T) {
			const namespace = "workload-space"
			writes, evidenceReads := 0, 0
			base := newTenantRESTExact(t)
			storeGPUClasses(t, base.w, gpuClass("a"))
			counted := interceptor.NewClient(base.w, interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				writes++
				return c.Create(ctx, obj, opts...)
			}})
			r := NewREST(counted, counted, counted, &config.Resource{Application: config.ApplicationConfig{Kind: vmInstanceKind, Plural: "vminstances", Singular: "vminstance"}, Release: config.ReleaseConfig{Prefix: "vm-instance-"}})
			if scenario == "missing owner child record" {
				if err := r.w.Create(context.Background(), tenantHelmRelease(t, "root", rootTenantNamespace, nil)); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "missing root canonical hierarchy" || scenario == "missing owner child record" {
				parent := rootTenantNamespace
				if scenario == "missing owner child record" {
					parent = namespace
				}
				if err := r.w.Create(context.Background(), tenantHelmRelease(t, "child", parent, nil)); err != nil {
					t.Fatal(err)
				}
			}
			rq := &corev1.ResourceQuota{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "foreign"}, Spec: corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("0")}}}
			switch scenario {
			case "chart zero evidence":
				rq.Name = tenantChartQuotaName
			case "allocated zero evidence", "missing root allocated elsewhere":
				rq.Labels = map[string]string{tenantQuotaManagedByLabel: tenantQuotaManagedByValue}
				if scenario == "missing root allocated elsewhere" {
					rq.Namespace = "another-space"
				}
			}
			if scenario != "bootstrap" {
				if err := r.w.Create(context.Background(), rq); err != nil {
					t.Fatal(err)
				}
			}
			writes = 0
			wrapped := interceptor.NewClient(r.w, interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, obj client.ObjectList, opts ...client.ListOption) error {
				list, ok := obj.(*corev1.ResourceQuotaList)
				if !ok {
					return c.List(ctx, obj, opts...)
				}
				evidenceReads++
				if scenario == "evidence read failure" {
					return errors.New("owner evidence unavailable")
				}
				if err := c.List(ctx, obj, opts...); err != nil {
					return err
				}
				if scenario == "partial evidence" {
					list.Continue = "remaining evidence"
				}
				return nil
			}})
			r.c, r.w = wrapped, wrapped
			ctx := request.WithNamespace(context.Background(), namespace)
			read, readErr := GPURemainingBudget(r.w)(ctx, namespace, []string{"a"})
			_, writeErr := r.Create(ctx, gpuApplication(namespace, "example", `{"gpus":[{"className":"a"}]}`), nil, &metav1.CreateOptions{})
			if scenario == "bootstrap" || scenario == "foreign quota" {
				if readErr != nil || writeErr != nil || writes != 1 {
					t.Fatalf("genuine unowned readErr=%v writeErr=%v writes=%d", readErr, writeErr, writes)
				}
				if _, finite, err := read("a"); err != nil || finite {
					t.Fatalf("unowned namespace got invented capacity finite=%v err=%v", finite, err)
				}
				if evidenceReads != 2 {
					t.Fatalf("evidence reads=%d, want one per session and write attempt", evidenceReads)
				}
				return
			}
			var unavailable *quota.UnavailableState
			if !errors.As(readErr, &unavailable) || !apierrors.IsInternalError(writeErr) || writes != 0 {
				t.Fatalf("missing owner readErr=%v writeErr=%v writes=%d", readErr, writeErr, writes)
			}
		})
	}
}
