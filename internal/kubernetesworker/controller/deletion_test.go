package controller

import (
	"context"
	"testing"

	cozyv1alpha1 "github.com/cozystack/cozystack/api/workers/v1alpha1"
	"github.com/cozystack/cozystack/internal/kubernetesworker/config"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

func TestDeletingClassNeverLosesItsFinalizerOrReadsPools(t *testing.T) {
	r, c := newReconcilerWith(t, interceptor.Funcs{List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
		t.Fatal("class deletion must not depend on a snapshot of pool references")
		return nil
	}}, terminating(class("unused", Finalizer)))
	result, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: "unused"}})
	if err != nil || result != (reconcile.Result{}) {
		t.Fatalf("unexpected retry: %v %v", result, err)
	}
	if got := finalizers(t, c, "unused"); len(got) != 1 || got[0] != Finalizer {
		t.Fatalf("finalizers: %v", got)
	}
}

func TestDeletingPlatformClassStaysAvailableWithoutRetryAndNewSettingsChooseAnother(t *testing.T) {
	name, spec, err := config.PlatformClass(nil)
	if err != nil {
		t.Fatal(err)
	}
	held := terminating(class(name, Finalizer))
	held.Spec = *spec
	r, c, fatal := platformReconciler(t, held)
	result, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: name}})
	if err != nil || *fatal != nil || result != (reconcile.Result{}) {
		t.Fatalf("unexpected retry/fatal: %v %v %v", result, err, *fatal)
	}
	got := &cozyv1alpha1.WorkerClass{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: name}, got); err != nil || got.DeletionTimestamp.IsZero() {
		t.Fatalf("platform class not retained: %v", err)
	}
	next, changed, err := config.PlatformClass(map[string]any{"installerRepository": "registry.example.com/installer"})
	if err != nil {
		t.Fatal(err)
	}
	if next == name {
		t.Fatal("new settings reused deleting class name")
	}
	if err := EnsureClass(context.Background(), c, next, changed); err != nil {
		t.Fatal(err)
	}
}
