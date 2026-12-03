package controller

import (
	"context"
	"strings"
	"testing"

	cozyv1alpha1 "github.com/cozystack/cozystack/api/workers/v1alpha1"
	"github.com/cozystack/cozystack/internal/kubernetesworker/config"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

func TestEnsureClassIsIdempotent(t *testing.T) {
	name, spec, err := config.PlatformClass(nil)
	if err != nil {
		t.Fatal(err)
	}
	_, c := newReconciler(t)
	for start := 0; start < 2; start++ {
		if err = EnsureClass(context.Background(), c, name, spec); err != nil {
			t.Fatalf("start %d: %v", start, err)
		}
	}
	got := &cozyv1alpha1.WorkerClass{}
	if err = c.Get(context.Background(), types.NamespacedName{Name: name}, got); err != nil || got.Spec.Talos.Version != spec.Talos.Version {
		t.Fatalf("class %+v, err %v", got, err)
	}
}

// Changed platform settings make a new class; the old one stays for the
// pools that use it.
func TestNewPlatformSettingsMakeANewClass(t *testing.T) {
	_, c := newReconciler(t)
	first, firstSpec, _ := config.PlatformClass(nil)
	second, secondSpec, _ := config.PlatformClass(map[string]any{"installerRepository": "registry.example.com/installer"})
	for _, class := range []struct {
		name string
		spec *cozyv1alpha1.WorkerClassSpec
	}{{first, firstSpec}, {second, secondSpec}} {
		if err := EnsureClass(context.Background(), c, class.name, class.spec); err != nil {
			t.Fatal(err)
		}
	}
	list := &cozyv1alpha1.WorkerClassList{}
	if err := c.List(context.Background(), list); err != nil || len(list.Items) != 2 {
		t.Fatalf("classes %d, err %v", len(list.Items), err)
	}
}

func TestEnsureClassStopsOnAnotherSpecUnderItsName(t *testing.T) {
	name, spec, _ := config.PlatformClass(nil)
	other := spec.DeepCopy()
	other.Talos.Version = "v1.13.6"
	_, c := newReconciler(t, &cozyv1alpha1.WorkerClass{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: *other})
	err := EnsureClass(context.Background(), c, name, spec)
	if err == nil || !strings.Contains(err.Error(), "exists with another spec") {
		t.Fatalf("err = %v", err)
	}
}

// A spec past the CRD limits is refused on every retry, so the start fails
// instead of polling forever.
func TestEnsureClassStopsWhenTheAPIServerRefusesTheSpec(t *testing.T) {
	name, spec, _ := config.PlatformClass(nil)
	_, c := newReconcilerWith(t, interceptor.Funcs{Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
		return apierrors.NewInvalid(schema.GroupKind{Group: "cozystack.io", Kind: "WorkerClass"}, name, field.ErrorList{field.TooMany(field.NewPath("spec", "talos", "registryMirrors"), 65, 64)})
	}})
	err := EnsureClass(context.Background(), c, name, spec)
	if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "correct platform.talos") {
		t.Fatalf("err = %v", err)
	}
}

func platformReconciler(t *testing.T, objs ...client.Object) (*Reconciler, client.Client, *error) {
	t.Helper()
	name, spec, err := config.PlatformClass(nil)
	if err != nil {
		t.Fatal(err)
	}
	r, c := newReconciler(t, objs...)
	var fatal error
	r.Platform, r.PlatformSpec, r.Fatal = name, spec, func(err error) { fatal = err }
	return r, c, &fatal
}

// A hoster deleting the unused platform class must not leave the alias
// pointing at nothing until the next restart.
func TestADeletedPlatformClassIsCreatedAgain(t *testing.T) {
	r, c, fatal := platformReconciler(t)
	reconcileClass(t, r, r.Platform)
	got := &cozyv1alpha1.WorkerClass{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: r.Platform}, got); err != nil || *fatal != nil {
		t.Fatalf("class not created: %v, fatal %v", err, *fatal)
	}
}

func TestAForeignSpecUnderThePlatformNameStopsTheController(t *testing.T) {
	name, spec, _ := config.PlatformClass(nil)
	other := spec.DeepCopy()
	other.Talos.Version = "v1.13.6"
	r, _, fatal := platformReconciler(t, &cozyv1alpha1.WorkerClass{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: *other})
	if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: name}}); err == nil || *fatal == nil || !strings.Contains((*fatal).Error(), "exists with another spec") {
		t.Fatalf("err %v, fatal %v", err, *fatal)
	}
}

func TestAnEmptySysctlProfileGetsANewClassAtTheNextStart(t *testing.T) {
	_, c := newReconciler(t)
	first, firstSpec, err := config.PlatformClass(nil)
	if err != nil {
		t.Fatal(err)
	}
	second, secondSpec, err := config.PlatformClass(map[string]any{"sysctls": map[string]any{"net.ipv4.ip_local_reserved_ports": ""}})
	if err != nil {
		t.Fatal(err)
	}
	if err = EnsureClass(context.Background(), c, first, firstSpec); err != nil {
		t.Fatal(err)
	}
	if err = EnsureClass(context.Background(), c, second, secondSpec); err != nil {
		t.Fatalf("new platform settings did not create their own class: %v", err)
	}
	if first == second {
		t.Fatalf("the profiles share a name: %s", first)
	}
}

func TestOmittedAndEmptyOptionalMapsReuseThePlatformClass(t *testing.T) {
	name, spec, err := config.PlatformClass(nil)
	if err != nil {
		t.Fatal(err)
	}
	stored := spec.DeepCopy()
	stored.Talos.RegistryMirrors, stored.Talos.Sysctls = nil, nil
	_, c := newReconciler(t, &cozyv1alpha1.WorkerClass{ObjectMeta: metav1.ObjectMeta{Name: name, Finalizers: []string{Finalizer}}, Spec: *stored})
	if err = EnsureClass(context.Background(), c, name, spec); err != nil {
		t.Fatalf("omitted optional maps caused a startup conflict: %v", err)
	}
	m := &Migrator{Client: c, Reader: c, Platform: name, PlatformSpec: spec}
	legacy, wanted, _, err := config.LegacyClass(map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	got, err := m.classFor(context.Background(), legacy, wanted)
	if err != nil || got != name {
		t.Fatalf("omitted optional maps caused a migration conflict: %q, %v", got, err)
	}
}

func TestOmittedAndEmptyModuleParametersReuseALegacyClass(t *testing.T) {
	pool := map[string]any{"kernelModules": []any{map[string]any{"name": "nvme_tcp"}}}
	name, spec, _, err := config.LegacyClass(pool)
	if err != nil {
		t.Fatal(err)
	}
	stored := spec.DeepCopy()
	(*stored.KernelModules)[0].Parameters = []string{}
	_, c := newReconciler(t, &cozyv1alpha1.WorkerClass{ObjectMeta: metav1.ObjectMeta{Name: name, Finalizers: []string{Finalizer}}, Spec: *stored})
	if err = EnsureClass(context.Background(), c, name, spec); err != nil {
		t.Fatalf("empty parameters caused a startup conflict: %v", err)
	}
	m := &Migrator{Client: c, Reader: c}
	got, err := m.classFor(context.Background(), name, spec)
	if err != nil || got != name {
		t.Fatalf("empty parameters caused a migration conflict: %q, %v", got, err)
	}
}
