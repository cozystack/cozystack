package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"k8s.io/apimachinery/pkg/api/equality"
	"os"
	"strings"
	"testing"

	cozyv1alpha1 "github.com/cozystack/cozystack/api/workers/v1alpha1"
	"github.com/cozystack/cozystack/internal/kubernetesworker/config"
	appsv1alpha1 "github.com/cozystack/cozystack/pkg/apis/apps/v1alpha1"
	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	"github.com/fluxcd/pkg/apis/meta"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const migratedPool = "kubernetes-nodes-k-md0"

// legacyValues is what the API stored for a pool before WorkerClass: every
// Talos default of that schema, here an older release than the chart ships.
func legacyValues() map[string]any {
	return map[string]any{"cluster": "k", "version": "v1.35", "maxReplicas": 3, "talos": map[string]any{
		"version": "v1.13.6", "schematicID": "ce4c980550dd2ab1b17bbf2b08801c7eb59418eafe8f279833297925d67c7515",
		"imageFactoryURL": "https://factory.talos.dev", "installerRepository": "factory.talos.dev/installer",
		"registryMirrors": map[string]any{}, "sysctls": map[string]any{}, "imageFactoryCA": "",
	}, "osImage": map[string]any{}}
}

func legacyRelease(values map[string]any, labels, annotations map[string]string) *helmv2.HelmRelease {
	raw, _ := json.Marshal(values)
	l := map[string]string{appsv1alpha1.ApplicationKindLabel: "KubernetesNodes"}
	for k, v := range labels {
		l[k] = v
	}
	return &helmv2.HelmRelease{
		ObjectMeta: metav1.ObjectMeta{Name: migratedPool, Namespace: "tenant-a", Labels: l, Annotations: annotations, Generation: 2},
		Spec: helmv2.HelmReleaseSpec{Values: &apiextensionsv1.JSON{Raw: raw}, ChartRef: &helmv2.CrossNamespaceSourceReference{
			Kind: "ExternalArtifact", Name: applicationPoolArtifact, Namespace: "cozy-system",
		}},
		Status: helmv2.HelmReleaseStatus{
			ObservedGeneration: 2, LastAttemptedRevisionDigest: "latest@" + servedChartDigest,
			History: helmv2.Snapshots{{Version: 1, Status: "deployed"}},
			Conditions: []metav1.Condition{{
				Type: meta.ReadyCondition, Status: metav1.ConditionTrue, Reason: "Succeeded", LastTransitionTime: metav1.Now(),
			}},
		},
	}
}

const servedChartDigest = "sha256:2222222222222222222222222222222222222222222222222222222222222222"

// servedChart is the pool chart artifact at the revision legacyRelease has
// applied.
func servedChart() *sourcev1.ExternalArtifact {
	ea := &sourcev1.ExternalArtifact{ObjectMeta: metav1.ObjectMeta{Name: applicationPoolArtifact, Namespace: "cozy-system"}}
	ea.Status.Artifact = &meta.Artifact{Revision: "latest@" + servedChartDigest}
	return ea
}

func machineDeployment(marked bool) client.Object {
	md := &unstructured.Unstructured{}
	md.SetGroupVersionKind(schema.GroupVersionKind{Group: "cluster.x-k8s.io", Version: "v1beta1", Kind: "MachineDeployment"})
	md.SetName("kubernetes-k-md0")
	md.SetNamespace("tenant-a")
	md.SetLabels(map[string]string{RenderedByLabel: migratedPool})
	if marked {
		md.SetAnnotations(map[string]string{RendererAnnotation: "class-aware", config.DefaultsAnnotation: config.DefaultsDigest()})
	}
	return md
}

type migration struct {
	m      *Migrator
	c      client.Client
	events *events.FakeRecorder
}

func newMigration(t *testing.T, funcs interceptor.Funcs, objs ...client.Object) *migration {
	t.Helper()
	objs = append(objs, servedChart())
	_, c := newReconcilerWith(t, funcs, objs...)
	// The fake client does not run the class reconciler, so a class the
	// migration creates is protected here the way the leader would.
	protecting := interceptor.Funcs{Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
		if class, ok := obj.(*cozyv1alpha1.WorkerClass); ok {
			class.Finalizers = append(class.Finalizers, Finalizer)
		}
		return cl.Create(ctx, obj, opts...)
	}}
	if funcs.Create == nil {
		_, c = newReconcilerWith(t, mergeFuncs(funcs, protecting), objs...)
	}
	name, spec, err := config.PlatformClass(nil)
	if err != nil {
		t.Fatal(err)
	}
	events := events.NewFakeRecorder(16)
	return &migration{m: &Migrator{Client: c, Reader: c, Recorder: events, Platform: name, PlatformSpec: spec}, c: c, events: events}
}

func mergeFuncs(a, b interceptor.Funcs) interceptor.Funcs {
	if a.Get != nil {
		b.Get = a.Get
	}
	if a.Patch != nil {
		b.Patch = a.Patch
	}
	return b
}

func (mg *migration) run(t *testing.T) (reconcile.Result, error) {
	t.Helper()
	return mg.m.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "tenant-a", Name: migratedPool}})
}

func (mg *migration) values(t *testing.T) map[string]any {
	t.Helper()
	hr := &helmv2.HelmRelease{}
	if err := mg.c.Get(context.Background(), types.NamespacedName{Namespace: "tenant-a", Name: migratedPool}, hr); err != nil {
		t.Fatal(err)
	}
	values := map[string]any{}
	if err := json.Unmarshal(hr.Spec.Values.Raw, &values); err != nil {
		t.Fatal(err)
	}
	return values
}

func TestAPoolTheClassAwareChartRendersIsMovedOntoItsLegacyClass(t *testing.T) {
	mg := newMigration(t, interceptor.Funcs{}, legacyRelease(legacyValues(), nil, nil), machineDeployment(true))
	if _, err := mg.run(t); err != nil {
		t.Fatal(err)
	}
	values := mg.values(t)
	name, spec, _, err := config.LegacyClass(legacyValues())
	if err != nil {
		t.Fatal(err)
	}
	if values[config.ClassField] != name || !strings.HasPrefix(name, config.LegacyClassPrefix) {
		t.Fatalf("workerClassName = %v, want %s", values[config.ClassField], name)
	}
	if left := config.OSSettings(values); len(left) > 0 {
		t.Fatalf("OS settings left on the pool: %v", left)
	}
	if values["maxReplicas"] != float64(3) || values["version"] != "v1.35" {
		t.Fatalf("other values changed: %v", values)
	}
	class := &cozyv1alpha1.WorkerClass{}
	if err = mg.c.Get(context.Background(), types.NamespacedName{Name: name}, class); err != nil || !equality.Semantic.DeepEqual(class.Spec, *spec) {
		t.Fatalf("class %+v, err %v", class.Spec, err)
	}
	// Moved, the pool is skipped from then on.
	if _, err = mg.run(t); err != nil || mg.values(t)[config.ClassField] != name {
		t.Fatalf("second pass: %v, %v", err, mg.values(t))
	}
}

func TestAPoolAnEarlierChartRendersIsNotMoved(t *testing.T) {
	for name, objs := range map[string][]client.Object{
		"unmarked MachineDeployment": {legacyRelease(legacyValues(), nil, nil), machineDeployment(false)},
		"no MachineDeployment yet":   {legacyRelease(legacyValues(), nil, nil)},
	} {
		t.Run(name, func(t *testing.T) {
			mg := newMigration(t, interceptor.Funcs{}, objs...)
			if _, err := mg.run(t); err != nil {
				t.Fatal(err)
			}
			if _, set := mg.values(t)[config.ClassField]; set {
				t.Fatalf("pool moved: %v", mg.values(t))
			}
		})
	}
}

func TestAPoolNotReconciledYetIsNotMoved(t *testing.T) {
	notReady := legacyRelease(legacyValues(), nil, nil)
	notReady.Status.Conditions[0].Status = metav1.ConditionFalse
	stale := legacyRelease(legacyValues(), nil, nil)
	stale.Generation = 3
	for name, hr := range map[string]*helmv2.HelmRelease{"not Ready": notReady, "older generation observed": stale} {
		t.Run(name, func(t *testing.T) {
			mg := newMigration(t, interceptor.Funcs{}, hr, machineDeployment(true))
			if _, err := mg.run(t); err != nil {
				t.Fatal(err)
			}
			if _, set := mg.values(t)[config.ClassField]; set {
				t.Fatalf("pool moved: %v", mg.values(t))
			}
		})
	}
}

// A pool a parent HelmRelease renders stays as it is, with or without OS
// settings, since the parent's next upgrade would drop a class written here.
func TestPoolsAParentRendersAreNotMoved(t *testing.T) {
	for _, tc := range []struct {
		name   string
		values map[string]any
		labels map[string]string
	}{
		{"no OS setting, rendered by a parent", map[string]any{"cluster": "k", "version": "v1.35"}, map[string]string{RenderedByLabel: "computeplane"}},
		{"OS settings, rendered by a parent", legacyValues(), map[string]string{RenderedByLabel: "computeplane"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			creates, patches := 0, 0
			funcs := interceptor.Funcs{
				Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					creates++
					return cl.Create(ctx, obj, opts...)
				},
				Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					patches++
					return cl.Patch(ctx, obj, patch, opts...)
				},
			}
			mg := newMigration(t, funcs, legacyRelease(tc.values, tc.labels, nil), machineDeployment(true))
			result, err := mg.run(t)
			if err != nil || result.RequeueAfter != 0 {
				t.Fatalf("result %+v, err %v", result, err)
			}
			if creates != 0 || patches != 0 {
				t.Fatalf("created %d, patched %d", creates, patches)
			}
		})
	}
}

// A pool that stores no OS setting is moved onto the class of the chart
// defaults it renders, which is the platform class when they are equal, and
// gets the version and substrate it rendered written; nothing in its render
// changes.
func TestAPoolThatStoresNoOSSettingIsMovedOntoTheClassItRenders(t *testing.T) {
	name, spec, err := config.PlatformClass(nil)
	if err != nil {
		t.Fatal(err)
	}
	platform := &cozyv1alpha1.WorkerClass{ObjectMeta: metav1.ObjectMeta{Name: name, Finalizers: []string{Finalizer}}, Spec: *spec}
	mg := newMigration(t, interceptor.Funcs{}, legacyRelease(map[string]any{"cluster": "k"}, nil, nil), machineDeployment(true), platform)
	if _, err = mg.run(t); err != nil {
		t.Fatal(err)
	}
	values := mg.values(t)
	if values[config.ClassField] != name || values["version"] != config.DefaultKubernetesVersion() || values["substrate"] != "kubevirt" {
		t.Fatalf("values after the move: %v", values)
	}
	class := &cozyv1alpha1.WorkerClass{}
	if err = mg.c.Get(context.Background(), types.NamespacedName{Name: name}, class); err != nil || !equality.Semantic.DeepEqual(class.Spec, *spec) {
		t.Fatalf("class %+v, err %v", class.Spec, err)
	}
}

// Platform settings the chart defaults do not carry make another class than
// the one the pool renders, so the pool moves onto the class of the defaults
// and keeps rendering them.
func TestAPoolThatStoresNoOSSettingIgnoresPlatformSettingsItDoesNotRender(t *testing.T) {
	name, spec, err := config.PlatformClass(map[string]any{"registryMirrors": map[string]any{"docker.io": map[string]any{"endpoints": []any{"https://mirror.example.com"}}}})
	if err != nil {
		t.Fatal(err)
	}
	platform := &cozyv1alpha1.WorkerClass{ObjectMeta: metav1.ObjectMeta{Name: name, Finalizers: []string{Finalizer}}, Spec: *spec}
	mg := newMigration(t, interceptor.Funcs{}, legacyRelease(map[string]any{"cluster": "k"}, nil, nil), machineDeployment(true), platform)
	mg.m.Platform, mg.m.PlatformSpec = name, spec
	if _, err = mg.run(t); err != nil {
		t.Fatal(err)
	}
	legacyName, legacySpec, _, err := config.LegacyClass(map[string]any{"cluster": "k"})
	if err != nil {
		t.Fatal(err)
	}
	values := mg.values(t)
	if legacyName == name || values[config.ClassField] != legacyName || values["version"] != config.DefaultKubernetesVersion() || values["substrate"] != "kubevirt" {
		t.Fatalf("values after the move: %v, platform class %s", values, name)
	}
	class := &cozyv1alpha1.WorkerClass{}
	if err = mg.c.Get(context.Background(), types.NamespacedName{Name: legacyName}, class); err != nil || !equality.Semantic.DeepEqual(class.Spec, *legacySpec) || len(class.Spec.Talos.RegistryMirrors) != 0 {
		t.Fatalf("class %+v, err %v", class.Spec, err)
	}
}

// A chart revision whose defaults differ from the controller's rendered the
// pool from values the class would not carry; the move waits for both.
func TestAPoolRenderedFromOtherDefaultsWaits(t *testing.T) {
	md := machineDeployment(true).(*unstructured.Unstructured)
	md.SetAnnotations(map[string]string{RendererAnnotation: "class-aware", config.DefaultsAnnotation: "0000"})
	mg := newMigration(t, interceptor.Funcs{}, legacyRelease(legacyValues(), nil, nil), md)
	result, err := mg.run(t)
	if err != nil || result.RequeueAfter == 0 {
		t.Fatalf("result %+v, err %v; want a requeue", result, err)
	}
	if _, moved := mg.values(t)[config.ClassField]; moved {
		t.Fatal("pool moved while its chart revision rendered other defaults")
	}
}

// Settings equal to the platform class's go onto that class, after checking
// the live class: a foreign class under the platform name is not reused.
func TestEqualSettingsReuseTheLivePlatformClass(t *testing.T) {
	name, spec, _ := config.PlatformClass(nil)
	values := map[string]any{"cluster": "k", "version": "v1.35", "talos": map[string]any{"version": spec.Talos.Version}}
	live := &cozyv1alpha1.WorkerClass{ObjectMeta: metav1.ObjectMeta{Name: name, Finalizers: []string{Finalizer}}, Spec: *spec}
	mg := newMigration(t, interceptor.Funcs{}, legacyRelease(values, nil, nil), machineDeployment(true), live)
	if _, err := mg.run(t); err != nil {
		t.Fatal(err)
	}
	if got := mg.values(t)[config.ClassField]; got != name {
		t.Fatalf("workerClassName = %v, want the platform class %s", got, name)
	}

	foreign := live.DeepCopy()
	foreign.Spec.Talos.InstallerRepository = "registry.example.com/other"
	mg = newMigration(t, interceptor.Funcs{}, legacyRelease(values, nil, nil), machineDeployment(true), foreign)
	if _, err := mg.run(t); err != nil {
		t.Fatal(err)
	}
	assertRefused(t, mg, "PlatformClassCollision")
}

func TestAPoolIsMovedOnlyOntoAProtectedClass(t *testing.T) {
	name, spec, _, _ := config.LegacyClass(legacyValues())
	unprotected := &cozyv1alpha1.WorkerClass{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: *spec}
	mg := newMigration(t, interceptor.Funcs{}, legacyRelease(legacyValues(), nil, nil), machineDeployment(true), unprotected)
	result, err := mg.run(t)
	if err != nil || result.RequeueAfter == 0 {
		t.Fatalf("result %+v, err %v", result, err)
	}
	if _, set := mg.values(t)[config.ClassField]; set {
		t.Fatalf("pool moved onto an unprotected class: %v", mg.values(t))
	}
}

func TestACollidingLegacyClassLeavesThePoolAndSaysWhy(t *testing.T) {
	name, spec, _, _ := config.LegacyClass(legacyValues())
	other := spec.DeepCopy()
	other.Talos.InstallerRepository = "registry.example.com/other"
	taken := &cozyv1alpha1.WorkerClass{ObjectMeta: metav1.ObjectMeta{Name: name, Finalizers: []string{Finalizer}}, Spec: *other}
	mg := newMigration(t, interceptor.Funcs{}, legacyRelease(legacyValues(), nil, nil), machineDeployment(true), taken)
	if _, err := mg.run(t); err != nil {
		t.Fatal(err)
	}
	assertRefused(t, mg, "ClassCollision")
}

func TestAPoolTheResolverRefusesIsLeftAndOthersMove(t *testing.T) {
	broken := legacyValues()
	broken["talos"].(map[string]any)["version"] = "v1.13"
	mg := newMigration(t, interceptor.Funcs{}, legacyRelease(broken, nil, nil), machineDeployment(true))
	if _, err := mg.run(t); err != nil {
		t.Fatal(err)
	}
	assertRefused(t, mg, "Unresolvable")
	healthy := legacyRelease(legacyValues(), nil, nil)
	healthy.Name = "kubernetes-nodes-k-md1"
	if err := mg.c.Create(context.Background(), healthy); err != nil {
		t.Fatal(err)
	}
	md := machineDeployment(true)
	md.SetName("kubernetes-k-md1")
	md.SetLabels(map[string]string{RenderedByLabel: healthy.Name})
	if err := mg.c.Create(context.Background(), md); err != nil {
		t.Fatal(err)
	}
	if _, err := mg.m.Reconcile(context.Background(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(healthy)}); err != nil {
		t.Fatal(err)
	}
	if err := mg.c.Get(context.Background(), client.ObjectKeyFromObject(healthy), healthy); err != nil {
		t.Fatal(err)
	}
	if name := inlineClass(healthy); name == "" {
		t.Fatal("the healthy pool was not moved after the other pool was refused")
	}
}

func assertRefused(t *testing.T, mg *migration, reason string) {
	t.Helper()
	if _, set := mg.values(t)[config.ClassField]; set {
		t.Fatalf("pool moved: %v", mg.values(t))
	}
	hr := &helmv2.HelmRelease{}
	if err := mg.c.Get(context.Background(), types.NamespacedName{Namespace: "tenant-a", Name: migratedPool}, hr); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(hr.Annotations[MigrationAnnotation], reason+": ") {
		t.Fatalf("annotation %q, want reason %s", hr.Annotations[MigrationAnnotation], reason)
	}
	select {
	case event := <-mg.events.Events:
		if !strings.Contains(event, "MigrationRefused") || !strings.Contains(event, reason) {
			t.Fatalf("event %q", event)
		}
	default:
		t.Fatal("no event recorded")
	}
}

// A tenant update between the read and the patch fails the patch, and the
// retry moves the pool from what it stores then.
func TestAConflictingUpdateIsRetriedFromTheFreshPool(t *testing.T) {
	conflicts := 1
	funcs := interceptor.Funcs{Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
		if hr, ok := obj.(*helmv2.HelmRelease); ok && conflicts > 0 {
			conflicts--
			fresh := &helmv2.HelmRelease{}
			if err := cl.Get(ctx, client.ObjectKeyFromObject(hr), fresh); err != nil {
				return err
			}
			values := legacyValues()
			values["maxReplicas"] = 5
			raw, _ := json.Marshal(values)
			fresh.Spec.Values = &apiextensionsv1.JSON{Raw: raw}
			if err := cl.Update(ctx, fresh); err != nil {
				return err
			}
		}
		return cl.Patch(ctx, obj, patch, opts...)
	}}
	mg := newMigration(t, funcs, legacyRelease(legacyValues(), nil, nil), machineDeployment(true))
	if _, err := mg.run(t); !apierrors.IsConflict(err) {
		t.Fatalf("err = %v, want a conflict", err)
	}
	if _, err := mg.run(t); err != nil {
		t.Fatal(err)
	}
	values := mg.values(t)
	if _, set := values[config.ClassField]; !set || values["maxReplicas"] != float64(5) {
		t.Fatalf("values %v, want the tenant's update kept and the pool moved", values)
	}
}

func TestReferencedOSSettingsAreLeftForTheOperator(t *testing.T) {
	for name, fields := range map[string]map[string]any{
		"Talos settings": {"talos": map[string]any{"version": "v1.13.6"}},
		"image":          {"osImage": map[string]any{}},
		"modules":        {"kernelModules": []any{}},
		"template":       {"proxmox": map[string]any{"templateTags": []any{"t"}}},
	} {
		t.Run(name, func(t *testing.T) {
			raw, _ := json.Marshal(fields)
			cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "pool-settings", Namespace: "tenant-a"}, Data: map[string]string{"values.yaml": string(raw)}}
			hr := legacyRelease(legacyValues(), nil, nil)
			hr.Spec.ValuesFrom = []helmv2.ValuesReference{{Kind: "ConfigMap", Name: cm.Name}}
			mg := newMigration(t, interceptor.Funcs{}, hr, cm, machineDeployment(true))
			if _, err := mg.run(t); err != nil {
				t.Fatal(err)
			}
			assertRefused(t, mg, "ReferencedOSSettings")
		})
	}
}

func TestResolverInputsFromReferencesRefuseMigration(t *testing.T) {
	for _, field := range []string{"substrate", "gpus", "version", "sshKeys"} {
		t.Run(field, func(t *testing.T) {
			values := map[string]any{"substrate": "proxmox", "gpus": []any{map[string]any{"name": "nvidia.com/A10"}}, "version": "v1.35", "sshKeys": []any{}}
			raw, _ := json.Marshal(map[string]any{field: values[field]})
			cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "pool-settings", Namespace: "tenant-a"}, Data: map[string]string{"values.yaml": string(raw)}}
			hr := legacyRelease(legacyValues(), nil, nil)
			hr.Spec.ValuesFrom = []helmv2.ValuesReference{{Kind: "ConfigMap", Name: cm.Name}}
			mg := newMigration(t, interceptor.Funcs{}, hr, cm, machineDeployment(true))
			if _, err := mg.run(t); err != nil {
				t.Fatal(err)
			}
			assertRefused(t, mg, "ReferencedOSSettings")
		})
	}
}

func TestTargetPathIntoAResolverInputRefusesMigration(t *testing.T) {
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "factory", Namespace: "tenant-a"}, Data: map[string]string{"values.yaml": "https://factory.example.com"}}
	hr := legacyRelease(legacyValues(), nil, nil)
	hr.Spec.ValuesFrom = []helmv2.ValuesReference{{Kind: "ConfigMap", Name: cm.Name, TargetPath: "talos.imageFactoryURL"}}
	mg := newMigration(t, interceptor.Funcs{}, hr, cm, machineDeployment(true))
	if _, err := mg.run(t); err != nil {
		t.Fatal(err)
	}
	assertRefused(t, mg, "ReferencedOSSettings")
}

// The refusal repeats on every requeue; only a new reason is announced again.
func TestAnUnchangedRefusalIsAnnouncedOnce(t *testing.T) {
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "factory", Namespace: "tenant-a"}, Data: map[string]string{"values.yaml": "https://factory.example.com"}}
	hr := legacyRelease(legacyValues(), nil, nil)
	hr.Spec.ValuesFrom = []helmv2.ValuesReference{{Kind: "ConfigMap", Name: cm.Name, TargetPath: "talos.imageFactoryURL"}}
	mg := newMigration(t, interceptor.Funcs{}, hr, cm, machineDeployment(true))
	for range 2 {
		if _, err := mg.run(t); err != nil {
			t.Fatal(err)
		}
	}
	assertRefused(t, mg, "ReferencedOSSettings")
	select {
	case event := <-mg.events.Events:
		t.Fatalf("the same refusal was announced again: %q", event)
	default:
	}
}

func TestClusterMetadataReferencesDoNotPreventMigration(t *testing.T) {
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "metadata", Namespace: "tenant-a"}, Data: map[string]string{"values.yaml": "_cluster:\n  image-registry: registry.example.com\n_namespace:\n  host: tenant.example.com\n"}}
	hr := legacyRelease(legacyValues(), nil, nil)
	hr.Spec.ValuesFrom = []helmv2.ValuesReference{{Kind: "ConfigMap", Name: cm.Name}, {Kind: "Secret", Name: "absent", Optional: true}}
	mg := newMigration(t, interceptor.Funcs{}, hr, cm, machineDeployment(true))
	if _, err := mg.run(t); err != nil {
		t.Fatal(err)
	}
	if _, set := mg.values(t)[config.ClassField]; !set {
		t.Fatal("pool was not migrated")
	}
}

func TestAChangedReferenceIsRetriedWithoutPatchingThePool(t *testing.T) {
	gets := 0
	funcs := interceptor.Funcs{Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if key.Name == "metadata" {
			gets++
			if gets == 4 {
				cm := &corev1.ConfigMap{}
				if err := cl.Get(ctx, key, cm); err != nil {
					return err
				}
				cm.Data["values.yaml"] = "_cluster: {host: new.example.com}"
				if err := cl.Update(ctx, cm); err != nil {
					return err
				}
			}
		}
		return cl.Get(ctx, key, obj, opts...)
	}}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "metadata", Namespace: "tenant-a", UID: "original"}, Data: map[string]string{"values.yaml": "_cluster: {}"}}
	hr := legacyRelease(legacyValues(), nil, nil)
	hr.Spec.ValuesFrom = []helmv2.ValuesReference{{Kind: "ConfigMap", Name: cm.Name}}
	mg := newMigration(t, funcs, hr, cm, machineDeployment(true))
	result, err := mg.run(t)
	if err != nil || result.RequeueAfter == 0 {
		t.Fatalf("result %+v, err %v", result, err)
	}
	if _, set := mg.values(t)[config.ClassField]; set {
		t.Fatal("a reference changed before the patch but the pool was patched")
	}
	if _, err = mg.run(t); err != nil {
		t.Fatal(err)
	}
	if _, set := mg.values(t)[config.ClassField]; !set {
		t.Fatal("the stable reference prevented the next pass from migrating the pool")
	}
}

func TestRestoredPoolsStayWithoutAClassUntilTheHoldIsRemoved(t *testing.T) {
	hr := legacyRelease(legacyValues(), nil, map[string]string{config.RollbackHoldAnnotation: config.RestoredForRollback})
	mg := newMigration(t, interceptor.Funcs{}, hr, machineDeployment(true))
	if _, err := mg.run(t); err != nil {
		t.Fatal(err)
	}
	if _, moved := mg.values(t)[config.ClassField]; moved {
		t.Fatal("a pool restored for rollback was classed again")
	}
	current := &helmv2.HelmRelease{}
	if err := mg.c.Get(context.Background(), client.ObjectKeyFromObject(hr), current); err != nil {
		t.Fatal(err)
	}
	delete(current.Annotations, config.RollbackHoldAnnotation)
	if err := mg.c.Update(context.Background(), current); err != nil {
		t.Fatal(err)
	}
	if _, err := mg.run(t); err != nil {
		t.Fatal(err)
	}
	if _, moved := mg.values(t)[config.ClassField]; !moved {
		t.Fatal("removing the hold did not resume migration")
	}
}

// The restore tool skips a pool carrying the hold whatever its value, so the
// migration holds it the same way.
func TestAHoldOfAnyValueKeepsThePoolWithoutAClass(t *testing.T) {
	hr := legacyRelease(legacyValues(), nil, map[string]string{config.RollbackHoldAnnotation: "manual"})
	mg := newMigration(t, interceptor.Funcs{}, hr, machineDeployment(true))
	if _, err := mg.run(t); err != nil {
		t.Fatal(err)
	}
	if _, moved := mg.values(t)[config.ClassField]; moved {
		t.Fatal("a pool carrying a migration hold was classed")
	}
}

func TestARestoreAfterPlanningConflictsAndTheMigrationThenSkips(t *testing.T) {
	restored := false
	funcs := interceptor.Funcs{Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
		if hr, ok := obj.(*helmv2.HelmRelease); ok && !restored {
			restored = true
			current := &helmv2.HelmRelease{}
			if err := cl.Get(ctx, client.ObjectKeyFromObject(hr), current); err != nil {
				return err
			}
			current.Annotations = map[string]string{config.RollbackHoldAnnotation: config.RestoredForRollback}
			if err := cl.Update(ctx, current); err != nil {
				return err
			}
		}
		return cl.Patch(ctx, obj, patch, opts...)
	}}
	mg := newMigration(t, funcs, legacyRelease(legacyValues(), nil, nil), machineDeployment(true))
	if _, err := mg.run(t); !apierrors.IsConflict(err) {
		t.Fatalf("err %v, want a conflict with restore", err)
	}
	if _, err := mg.run(t); err != nil {
		t.Fatal(err)
	}
	if _, moved := mg.values(t)[config.ClassField]; moved {
		t.Fatal("restored pool was classed after retry")
	}
}

func TestAnExplicitFactoryAndAnAbsentSourceDoNotCollide(t *testing.T) {
	mg := newMigration(t, interceptor.Funcs{})
	first, firstSpec, _, err := config.LegacyClass(map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	second, secondSpec, _, err := config.LegacyClass(map[string]any{"osImage": map[string]any{"factory": map[string]any{}}})
	if err != nil {
		t.Fatal(err)
	}
	mg.m.Platform = ""
	if _, err = mg.m.classFor(context.Background(), first, firstSpec); err != nil {
		t.Fatal(err)
	}
	if _, err = mg.m.classFor(context.Background(), second, secondSpec); err != nil {
		t.Fatalf("factory presence caused a false collision: %v", err)
	}
	if first == second {
		t.Fatalf("different explicit specs share a name: %s", first)
	}
}

// A new chart artifact revision does not change the HelmRelease generation,
// so a pool can be Ready with its generation observed while its
// MachineDeployment still comes from the previous revision.
func TestAPoolIsNotMovedUntilItAppliedTheServedChart(t *testing.T) {
	for _, tc := range []struct {
		name  string
		edit  func(*helmv2.HelmRelease)
		moved bool
	}{
		{"the served revision applied and deployed", func(*helmv2.HelmRelease) {}, true},
		{"an earlier revision applied", func(hr *helmv2.HelmRelease) {
			hr.Status.LastAttemptedRevisionDigest = "latest@sha256:1111111111111111111111111111111111111111111111111111111111111111"
		}, false},
		{"the served revision attempted but not deployed", func(hr *helmv2.HelmRelease) { hr.Status.History[0].Status = "failed" }, false},
		{"no release history", func(hr *helmv2.HelmRelease) { hr.Status.History = nil }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hr := legacyRelease(legacyValues(), nil, nil)
			tc.edit(hr)
			mg := newMigration(t, interceptor.Funcs{}, hr, machineDeployment(true))
			if _, err := mg.run(t); err != nil {
				t.Fatal(err)
			}
			if _, moved := mg.values(t)[config.ClassField]; moved != tc.moved {
				t.Fatalf("moved = %v, want %v", moved, tc.moved)
			}
		})
	}
}

// A chart from spec.chart has no served revision to compare with, so the
// pool is left to the operator rather than retried silently.
func TestAPoolWithAnUntracedChartIsRefused(t *testing.T) {
	hr := legacyRelease(legacyValues(), nil, nil)
	hr.Spec.ChartRef = nil
	hr.Spec.Chart = &helmv2.HelmChartTemplate{Spec: helmv2.HelmChartTemplateSpec{Chart: "kubernetes-nodes"}}
	mg := newMigration(t, interceptor.Funcs{}, hr, machineDeployment(true))
	if _, err := mg.run(t); err != nil {
		t.Fatal(err)
	}
	assertRefused(t, mg, "UntracedChart")
}

// The artifact can move between planning and the patch, so the check repeats
// right before writing. The class is read only after the first check, so a
// revision served on that read reaches only the second.
func TestAChartRevisionServedDuringPlanningStopsThePatch(t *testing.T) {
	funcs := interceptor.Funcs{Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if err := cl.Get(ctx, key, obj, opts...); err != nil {
			return err
		}
		if _, ok := obj.(*cozyv1alpha1.WorkerClass); !ok {
			return nil
		}
		ea := &sourcev1.ExternalArtifact{}
		if err := cl.Get(ctx, client.ObjectKey{Namespace: "cozy-system", Name: applicationPoolArtifact}, ea); err != nil {
			return err
		}
		ea.Status.Artifact.Revision = "latest@sha256:3333333333333333333333333333333333333333333333333333333333333333"
		return cl.Update(ctx, ea)
	}}
	mg := newMigration(t, funcs, legacyRelease(legacyValues(), nil, nil), machineDeployment(true))
	if _, err := mg.run(t); err != nil {
		t.Fatal(err)
	}
	if _, moved := mg.values(t)[config.ClassField]; moved {
		t.Fatal("pool moved although a new chart revision was served before the patch")
	}
}

// A revision without a digest is never what the platform serves, and the
// controller does not guess what helm-controller recorded for it.
func TestARevisionWithoutADigestIsRefused(t *testing.T) {
	mg := newMigration(t, interceptor.Funcs{}, legacyRelease(legacyValues(), nil, nil), machineDeployment(true))
	ea := &sourcev1.ExternalArtifact{}
	key := client.ObjectKey{Namespace: "cozy-system", Name: applicationPoolArtifact}
	if err := mg.c.Get(context.Background(), key, ea); err != nil {
		t.Fatal(err)
	}
	ea.Status.Artifact.Revision = "1.2.0"
	if err := mg.c.Update(context.Background(), ea); err != nil {
		t.Fatal(err)
	}
	if _, err := mg.run(t); err != nil {
		t.Fatal(err)
	}
	assertRefused(t, mg, "UntracedChart")
}

// helm-controller strips the tag of a digest revision only when the tag is a
// semantic version; the platform's artifacts are tagged latest.
func TestADigestRevisionIsComparedTheWayHelmControllerRecordsIt(t *testing.T) {
	digest := "sha256:4444444444444444444444444444444444444444444444444444444444444444"
	for _, tc := range []struct {
		served, recorded string
		applied          bool
	}{
		{"latest@" + digest, "latest@" + digest, true},
		{"latest@" + digest, digest, false},
		{"1.2.0@" + digest, digest, true},
		{"1.2.0@" + digest, "1.2.0@" + digest, false},
		{digest, digest, true},
	} {
		hr := legacyRelease(legacyValues(), nil, nil)
		hr.Status.LastAttemptedRevisionDigest = tc.recorded
		mg := newMigration(t, interceptor.Funcs{}, hr)
		ea := &sourcev1.ExternalArtifact{}
		key := client.ObjectKey{Namespace: "cozy-system", Name: applicationPoolArtifact}
		if err := mg.c.Get(context.Background(), key, ea); err != nil {
			t.Fatal(err)
		}
		ea.Status.Artifact.Revision = tc.served
		if err := mg.c.Update(context.Background(), ea); err != nil {
			t.Fatal(err)
		}
		applied, err := mg.m.appliedServedChart(context.Background(), hr)
		if err != nil || applied != tc.applied {
			t.Fatalf("served %s, recorded %s: applied = %v, %v; want %v", tc.served, tc.recorded, applied, err, tc.applied)
		}
	}
}

// A class spec the API server refuses is refused on every retry, so the pool
// is left to the operator rather than retried with backoff.
func TestAClassTheAPIServerRefusesLeavesThePoolRefused(t *testing.T) {
	funcs := interceptor.Funcs{Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
		if _, ok := obj.(*cozyv1alpha1.WorkerClass); ok {
			return apierrors.NewInvalid(schema.GroupKind{Group: "cozystack.io", Kind: "WorkerClass"}, obj.GetName(), field.ErrorList{field.TooMany(field.NewPath("spec", "talos", "sysctls"), 129, 128)})
		}
		return cl.Create(ctx, obj, opts...)
	}}
	mg := newMigration(t, funcs, legacyRelease(legacyValues(), nil, nil), machineDeployment(true))
	if _, err := mg.run(t); err != nil {
		t.Fatal(err)
	}
	assertRefused(t, mg, "InvalidClass")
}

func TestLossyLegacySettingsCreateNoClassAndPatchNoPool(t *testing.T) {
	raw, err := os.ReadFile("../config/testdata/legacy-roundtrip.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Name   string         `json:"name"`
		Values map[string]any `json:"values"`
		Accept bool           `json:"accept"`
	}
	if err = json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	for _, tc := range cases {
		if tc.Accept {
			continue
		}
		t.Run(tc.Name, func(t *testing.T) {
			creates := 0
			funcs := interceptor.Funcs{Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				creates++
				return cl.Create(ctx, obj, opts...)
			}}
			mg := newMigration(t, funcs, legacyRelease(tc.Values, nil, nil), machineDeployment(true))
			if _, err := mg.run(t); err != nil {
				t.Fatal(err)
			}
			assertRefused(t, mg, "Unresolvable")
			if creates != 0 {
				t.Fatalf("created %d objects", creates)
			}
			got := mg.values(t)
			wantRaw, _ := json.Marshal(tc.Values)
			gotRaw, _ := json.Marshal(got)
			if string(gotRaw) != string(wantRaw) {
				t.Fatal("migration changed the pool values")
			}
		})
	}
}

// Until the pool referenced it nothing held the class, so one deleted just
// before the patch is created again rather than left named by the pool.
func TestAClassDeletedBeforeThePatchIsCreatedAgain(t *testing.T) {
	funcs := interceptor.Funcs{Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
		if _, ok := obj.(*helmv2.HelmRelease); ok {
			list := &cozyv1alpha1.WorkerClassList{}
			if err := cl.List(ctx, list); err != nil {
				return err
			}
			for i := range list.Items {
				class := &list.Items[i]
				class.Finalizers = nil
				if err := cl.Update(ctx, class); err != nil {
					return err
				}
				if err := cl.Delete(ctx, class); err != nil {
					return err
				}
			}
		}
		return cl.Patch(ctx, obj, patch, opts...)
	}}
	mg := newMigration(t, funcs, legacyRelease(legacyValues(), nil, nil), machineDeployment(true))
	if _, err := mg.run(t); err != nil {
		t.Fatal(err)
	}
	name, _ := mg.values(t)[config.ClassField].(string)
	if name == "" {
		t.Fatal("pool was not moved")
	}
	if err := mg.c.Get(context.Background(), types.NamespacedName{Name: name}, &cozyv1alpha1.WorkerClass{}); err != nil {
		t.Fatalf("class %s the pool names is gone: %v", name, err)
	}
}

func TestAClassGoneAfterPlanningRetriesWithoutPatching(t *testing.T) {
	reads := 0
	funcs := interceptor.Funcs{Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if _, ok := obj.(*cozyv1alpha1.WorkerClass); ok {
			reads++
			if reads == 2 {
				return apierrors.NewNotFound(schema.GroupResource{Group: "cozystack.io", Resource: "workerclasses"}, key.Name)
			}
		}
		return cl.Get(ctx, key, obj, opts...)
	}}
	mg := newMigration(t, funcs, legacyRelease(legacyValues(), nil, nil), machineDeployment(true))
	result, err := mg.run(t)
	if err != nil || result.RequeueAfter == 0 {
		t.Fatalf("result %+v, err %v; want a requeue", result, err)
	}
	if _, moved := mg.values(t)[config.ClassField]; moved {
		t.Fatal("pool moved onto a class that was gone")
	}
}

// A pool that stored no version or substrate rendered the chart defaults; the
// migration writes them, so a later default does not move a classed pool.
func TestTheMigrationKeepsTheVersionAndSubstrateThePoolRendered(t *testing.T) {
	stored := legacyValues()
	delete(stored, "version")
	delete(stored, "substrate")
	mg := newMigration(t, interceptor.Funcs{}, legacyRelease(stored, nil, nil), machineDeployment(true))
	if _, err := mg.run(t); err != nil {
		t.Fatal(err)
	}
	got := mg.values(t)
	if got["version"] != config.DefaultKubernetesVersion() || got["substrate"] != "kubevirt" {
		t.Fatalf("version %v, substrate %v", got["version"], got["substrate"])
	}

	pinned := legacyValues()
	pinned["version"] = "v1.34"
	mg = newMigration(t, interceptor.Funcs{}, legacyRelease(pinned, nil, nil), machineDeployment(true))
	if _, err := mg.run(t); err != nil {
		t.Fatal(err)
	}
	if got := mg.values(t)["version"]; got != "v1.34" {
		t.Fatalf("a stored version was replaced: %v", got)
	}
}

// A reference the controller cannot read is reported on the pool rather than
// retried as an error.
func TestAnUnreadableReferenceIsRefused(t *testing.T) {
	hr := legacyRelease(legacyValues(), nil, nil)
	hr.Spec.ValuesFrom = []helmv2.ValuesReference{{Kind: "Secret", Name: "private"}}
	funcs := interceptor.Funcs{Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if _, ok := obj.(*corev1.Secret); ok {
			return apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, key.Name, fmt.Errorf("denied"))
		}
		return cl.Get(ctx, key, obj, opts...)
	}}
	mg := newMigration(t, funcs, hr, machineDeployment(true))
	if _, err := mg.run(t); err != nil {
		t.Fatalf("an unreadable reference became an error: %v", err)
	}
	assertRefused(t, mg, "ValuesReferences")
}

func classedRelease(values map[string]any) *helmv2.HelmRelease {
	values["workerClassName"] = "hoster"
	return legacyRelease(values, nil, nil)
}

// A pool with a class that stores no version or substrate rendered the chart
// defaults; the controller writes them once the render is the controller's,
// so a later default does not move the pool under its fixed Talos release.
func TestAPoolWithAClassGetsTheVersionAndSubstrateItRendered(t *testing.T) {
	for _, tc := range []struct {
		name    string
		values  map[string]any
		md      client.Object
		refs    bool
		pinned  bool
		version any
	}{
		{"neither stored", map[string]any{"cluster": "k"}, machineDeployment(true), false, true, config.DefaultKubernetesVersion()},
		{"both stored", map[string]any{"cluster": "k", "version": "v1.34", "substrate": "kubevirt"}, machineDeployment(true), false, false, "v1.34"},
		{"version from a reference", map[string]any{"cluster": "k", "substrate": "kubevirt"}, machineDeployment(true), true, false, nil},
		{"rendered from other defaults", map[string]any{"cluster": "k"}, func() client.Object {
			md := machineDeployment(true).(*unstructured.Unstructured)
			md.SetAnnotations(map[string]string{RendererAnnotation: "class-aware", config.DefaultsAnnotation: "0000"})
			return md
		}(), false, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hr := classedRelease(tc.values)
			objects := []client.Object{hr, tc.md}
			if tc.refs {
				cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: "tenant-a"}, Data: map[string]string{"values.yaml": "version: v1.33\n"}}
				hr.Spec.ValuesFrom = []helmv2.ValuesReference{{Kind: "ConfigMap", Name: cm.Name}}
				objects = append(objects, cm)
			}
			mg := newMigration(t, interceptor.Funcs{}, objects...)
			if _, err := mg.run(t); err != nil {
				t.Fatal(err)
			}
			got := mg.values(t)
			if got["workerClassName"] != "hoster" {
				t.Fatalf("class changed: %v", got["workerClassName"])
			}
			if got["version"] != tc.version {
				t.Fatalf("inline version %v, want %v", got["version"], tc.version)
			}
			if _, substrate := got["substrate"]; substrate != (tc.pinned || tc.values["substrate"] != nil) {
				t.Fatalf("inline substrate present %v", substrate)
			}
			select {
			case event := <-mg.events.Events:
				if !tc.pinned || !strings.Contains(event, "wrote version "+config.DefaultKubernetesVersion()+" and substrate kubevirt, which the pool rendered from the chart defaults") {
					t.Fatalf("event %q", event)
				}
			default:
				if tc.pinned {
					t.Fatal("no event")
				}
			}
		})
	}
}

func TestArtifactNamespaceDefaultsForMigrationAndPinning(t *testing.T) {
	for _, pinning := range []bool{false, true} {
		for _, tc := range []struct {
			name, reference, artifactNamespace string
			missing                            bool
		}{
			{name: "local artifact", artifactNamespace: "tenant-a"},
			{name: "explicit other namespace", reference: "chart-source", artifactNamespace: "chart-source"},
			{name: "missing local artifact", artifactNamespace: "tenant-a", missing: true},
		} {
			t.Run(fmt.Sprintf("%s/pinning=%v", tc.name, pinning), func(t *testing.T) {
				hr := legacyRelease(legacyValues(), nil, nil)
				if pinning {
					hr = classedRelease(map[string]any{"cluster": "k"})
				}
				hr.Spec.ChartRef.Namespace = tc.reference
				objects := []client.Object{hr, machineDeployment(true)}
				if !tc.missing {
					ea := servedChart()
					ea.Namespace = tc.artifactNamespace
					objects = append(objects, ea)
				}
				mg := newMigration(t, interceptor.Funcs{}, objects...)
				result, err := mg.run(t)
				if err != nil {
					t.Fatal(err)
				}
				values := mg.values(t)
				if tc.missing {
					if result.RequeueAfter == 0 || values["substrate"] != nil {
						t.Fatalf("missing artifact should wait without changing values: %v %v", result, values)
					}
					if !pinning && values[config.ClassField] != nil {
						t.Fatalf("pool migrated without its local artifact: %v", values)
					}
					return
				}
				if pinning {
					if values["workerClassName"] != "hoster" || values["version"] != config.DefaultKubernetesVersion() || values["substrate"] != "kubevirt" {
						t.Fatalf("classed pool defaults not pinned: %v", values)
					}
				} else if name, ok := values[config.ClassField].(string); !ok || name == "" {
					t.Fatalf("ready pool did not migrate: %v", values)
				}
			})
		}
	}
}

// A class that is deleting is retained only for the pools already on it; the
// migration does not move another pool onto it, whether it is the class the
// pool's settings name or the platform class.
func TestAPoolIsNotMovedOntoADeletingClass(t *testing.T) {
	legacyName, legacySpec, _, err := config.LegacyClass(legacyValues())
	if err != nil {
		t.Fatal(err)
	}
	deletingLegacy := terminating(&cozyv1alpha1.WorkerClass{ObjectMeta: metav1.ObjectMeta{Name: legacyName, Finalizers: []string{Finalizer}}, Spec: *legacySpec})
	mg := newMigration(t, interceptor.Funcs{}, legacyRelease(legacyValues(), nil, nil), machineDeployment(true), deletingLegacy)
	if _, err = mg.run(t); err != nil {
		t.Fatal(err)
	}
	assertRefused(t, mg, "ClassDeleting")

	platformName, platformSpec, err := config.PlatformClass(nil)
	if err != nil {
		t.Fatal(err)
	}
	deletingPlatform := terminating(&cozyv1alpha1.WorkerClass{ObjectMeta: metav1.ObjectMeta{Name: platformName, Finalizers: []string{Finalizer}}, Spec: *platformSpec})
	mg = newMigration(t, interceptor.Funcs{}, legacyRelease(map[string]any{"cluster": "k"}, nil, nil), machineDeployment(true), deletingPlatform)
	if _, err = mg.run(t); err != nil {
		t.Fatal(err)
	}
	assertRefused(t, mg, "PlatformClassDeleting")
	hr := &helmv2.HelmRelease{}
	if err = mg.c.Get(context.Background(), types.NamespacedName{Namespace: "tenant-a", Name: migratedPool}, hr); err != nil {
		t.Fatal(err)
	}
	// defaultWorkerClass picks classes for new pools; it does not unblock this one.
	if reason := hr.Annotations[MigrationAnnotation]; !strings.Contains(reason, "change platform.talos") || strings.Contains(reason, "defaultWorkerClass") {
		t.Fatalf("remedy %q", reason)
	}
}

// A class changed or deleted between planning and the patch is not the class
// planned; the pool is refused and retried, not moved onto it.
func TestAClassChangedAfterPlanningIsRefused(t *testing.T) {
	for _, change := range []string{"spec", "deletion"} {
		t.Run(change, func(t *testing.T) {
			reads := 0
			funcs := interceptor.Funcs{Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if err := cl.Get(ctx, key, obj, opts...); err != nil {
					return err
				}
				if class, ok := obj.(*cozyv1alpha1.WorkerClass); ok {
					// The first class read that succeeds is the one after planning
					// created the class.
					reads++
					if reads == 1 {
						if change == "spec" {
							class.Spec.Talos.InstallerRepository = "registry.example.com/changed"
						} else {
							now := metav1.Now()
							class.DeletionTimestamp = &now
						}
					}
				}
				return nil
			}}
			mg := newMigration(t, funcs, legacyRelease(legacyValues(), nil, nil), machineDeployment(true))
			if _, err := mg.run(t); err != nil {
				t.Fatal(err)
			}
			assertRefused(t, mg, "ClassChanged")
		})
	}
}

// A reference the controller cannot read is refused even before the release
// is Ready, and so is one that fails on any later read before the patch.
func TestAReferenceReadThatFailsAtAnyStepIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name   string
		failOn int
		ready  bool
	}{
		{"before readiness", 1, false},
		{"reading the references alone", 2, true},
		{"reading the effective values", 3, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hr := legacyRelease(legacyValues(), nil, nil)
			hr.Spec.ValuesFrom = []helmv2.ValuesReference{{Kind: "Secret", Name: "pool-values"}}
			if !tc.ready {
				hr.Status.Conditions[0].Status = metav1.ConditionFalse
			}
			secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "pool-values", Namespace: hr.Namespace}, Data: map[string][]byte{"values.yaml": []byte("maxReplicas: 3\n")}}
			reads := 0
			funcs := interceptor.Funcs{Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*corev1.Secret); ok {
					reads++
					if reads == tc.failOn {
						return apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, key.Name, fmt.Errorf("denied"))
					}
				}
				return cl.Get(ctx, key, obj, opts...)
			}}
			mg := newMigration(t, funcs, hr, machineDeployment(true), secret)
			if _, err := mg.run(t); err != nil {
				t.Fatalf("an unreadable reference became an error: %v", err)
			}
			assertRefused(t, mg, "ValuesReferences")
		})
	}
}

// Without a live platform class, a pool whose settings equal the platform
// settings moves onto the legacy class of the same settings: the migration
// does not create the platform class, the controller start does.
func TestAPoolEqualToAnAbsentPlatformClassMovesOntoItsLegacyClass(t *testing.T) {
	platformName, platformSpec, err := config.PlatformClass(nil)
	if err != nil {
		t.Fatal(err)
	}
	mg := newMigration(t, interceptor.Funcs{}, legacyRelease(map[string]any{"cluster": "k"}, nil, nil), machineDeployment(true))
	if mg.m.Platform != platformName {
		t.Fatalf("migration platform %q, want %q", mg.m.Platform, platformName)
	}
	if _, err = mg.run(t); err != nil {
		t.Fatal(err)
	}
	legacyName, _, _, err := config.LegacyClass(map[string]any{"cluster": "k"})
	if err != nil {
		t.Fatal(err)
	}
	if got := mg.values(t)[config.ClassField]; got != legacyName {
		t.Fatalf("workerClassName %v, want %s", got, legacyName)
	}
	class := &cozyv1alpha1.WorkerClass{}
	if err = mg.c.Get(context.Background(), types.NamespacedName{Name: legacyName}, class); err != nil || !equality.Semantic.DeepEqual(class.Spec, *platformSpec) {
		t.Fatalf("class %+v, err %v", class.Spec, err)
	}
	if err = mg.c.Get(context.Background(), types.NamespacedName{Name: platformName}, &cozyv1alpha1.WorkerClass{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the migration created the platform class: %v", err)
	}
}

// A pool already on a class has nothing to migrate: an unreadable reference
// does not mark it refused, since only the migration patch would clear that.
func TestAClassedPoolWithAnUnreadableReferenceIsNotMarkedRefused(t *testing.T) {
	hr := classedRelease(map[string]any{"cluster": "k"})
	hr.Spec.ValuesFrom = []helmv2.ValuesReference{{Kind: "Secret", Name: "private"}}
	funcs := interceptor.Funcs{Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if _, ok := obj.(*corev1.Secret); ok {
			return apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, key.Name, fmt.Errorf("denied"))
		}
		return cl.Get(ctx, key, obj, opts...)
	}}
	mg := newMigration(t, funcs, hr, machineDeployment(true))
	if _, err := mg.run(t); err != nil {
		t.Fatal(err)
	}
	got := &helmv2.HelmRelease{}
	if err := mg.c.Get(context.Background(), types.NamespacedName{Namespace: "tenant-a", Name: migratedPool}, got); err != nil {
		t.Fatal(err)
	}
	if reason, set := got.Annotations[MigrationAnnotation]; set {
		t.Fatalf("classed pool marked refused: %q", reason)
	}
	select {
	case event := <-mg.events.Events:
		t.Fatalf("event %q", event)
	default:
	}
}

// A refusal says why a pool has no class, so it goes once the pool has one,
// whether the operator wrote the class into the HelmRelease or into the
// reference it reads, and even while that pool is not Ready.
func TestARefusalIsRemovedOnceThePoolHasAClass(t *testing.T) {
	denied := interceptor.Funcs{Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if _, ok := obj.(*corev1.Secret); ok {
			return apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, key.Name, fmt.Errorf("denied"))
		}
		return cl.Get(ctx, key, obj, opts...)
	}}
	for _, tc := range []struct {
		name  string
		funcs interceptor.Funcs
		pool  func() (*helmv2.HelmRelease, []client.Object)
	}{
		{"class written into the HelmRelease", interceptor.Funcs{}, func() (*helmv2.HelmRelease, []client.Object) {
			return classedRelease(map[string]any{"cluster": "k"}), nil
		}},
		{"class written into the HelmRelease, reference unreadable", denied, func() (*helmv2.HelmRelease, []client.Object) {
			hr := classedRelease(map[string]any{"cluster": "k"})
			hr.Spec.ValuesFrom = []helmv2.ValuesReference{{Kind: "Secret", Name: "private"}}
			return hr, nil
		}},
		{"class read from a reference", interceptor.Funcs{}, func() (*helmv2.HelmRelease, []client.Object) {
			cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "pool-class", Namespace: "tenant-a"}, Data: map[string]string{"values.yaml": "workerClassName: hoster\n"}}
			hr := legacyRelease(map[string]any{"cluster": "k"}, nil, nil)
			hr.Spec.ValuesFrom = []helmv2.ValuesReference{{Kind: "ConfigMap", Name: cm.Name}}
			return hr, []client.Object{cm}
		}},
		{"pool not Ready", interceptor.Funcs{}, func() (*helmv2.HelmRelease, []client.Object) {
			hr := classedRelease(map[string]any{"cluster": "k"})
			hr.Status.Conditions[0].Status = metav1.ConditionFalse
			return hr, nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hr, objs := tc.pool()
			hr.Annotations = map[string]string{MigrationAnnotation: "ValuesReferences: unreadable", "example.com/kept": "yes"}
			var patches []string
			tc.funcs.Patch = func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if data, err := patch.Data(obj); err == nil && strings.Contains(string(data), MigrationAnnotation) {
					patches = append(patches, string(data))
				}
				return cl.Patch(ctx, obj, patch, opts...)
			}
			mg := newMigration(t, tc.funcs, append(objs, hr, machineDeployment(true))...)
			if _, err := mg.run(t); err != nil {
				t.Fatal(err)
			}
			got := &helmv2.HelmRelease{}
			if err := mg.c.Get(context.Background(), types.NamespacedName{Namespace: "tenant-a", Name: migratedPool}, got); err != nil {
				t.Fatal(err)
			}
			if reason, set := got.Annotations[MigrationAnnotation]; set {
				t.Fatalf("refusal kept on a pool with a class: %q", reason)
			}
			if got.Annotations["example.com/kept"] != "yes" {
				t.Fatalf("annotations %v, want the other annotation kept", got.Annotations)
			}
			if len(patches) != 1 || !strings.Contains(patches[0], `"resourceVersion"`) || strings.Contains(patches[0], "example.com/kept") || strings.Contains(patches[0], `"spec"`) {
				t.Fatalf("patches %q, want one conditional patch of the refusal alone", patches)
			}
		})
	}
}

// A pool with a class and no refusal is not written to on every pass.
func TestAPoolWithAClassAndNoRefusalIsNotPatched(t *testing.T) {
	hr := classedRelease(map[string]any{"cluster": "k"})
	hr.Status.Conditions[0].Status = metav1.ConditionFalse
	patched := 0
	funcs := interceptor.Funcs{Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
		patched++
		return cl.Patch(ctx, obj, patch, opts...)
	}}
	mg := newMigration(t, funcs, hr, machineDeployment(true))
	if _, err := mg.run(t); err != nil {
		t.Fatal(err)
	}
	if patched != 0 {
		t.Fatalf("%d patches, want none", patched)
	}
}

// A class read through a reference the controller cannot read yet is not
// seen, so the pool is marked refused; the mark goes once the reference
// becomes readable.
func TestARefusalForAnUnreadableClassReferenceGoesOnceItIsRead(t *testing.T) {
	readable := false
	funcs := interceptor.Funcs{Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if _, ok := obj.(*corev1.ConfigMap); ok && !readable {
			return apierrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, key.Name, fmt.Errorf("denied"))
		}
		return cl.Get(ctx, key, obj, opts...)
	}}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "pool-class", Namespace: "tenant-a"}, Data: map[string]string{"values.yaml": "workerClassName: hoster\n"}}
	hr := legacyRelease(map[string]any{"cluster": "k"}, nil, nil)
	hr.Spec.ValuesFrom = []helmv2.ValuesReference{{Kind: "ConfigMap", Name: cm.Name}}
	mg := newMigration(t, funcs, hr, cm, machineDeployment(true))
	if _, err := mg.run(t); err != nil {
		t.Fatal(err)
	}
	assertRefused(t, mg, "ValuesReferences")
	readable = true
	if _, err := mg.run(t); err != nil {
		t.Fatal(err)
	}
	got := &helmv2.HelmRelease{}
	if err := mg.c.Get(context.Background(), types.NamespacedName{Namespace: "tenant-a", Name: migratedPool}, got); err != nil {
		t.Fatal(err)
	}
	if reason, set := got.Annotations[MigrationAnnotation]; set {
		t.Fatalf("refusal kept after the class became readable: %q", reason)
	}
}

// Only HelmReleases labelled as KubernetesNodes applications are pools the
// migration owns; one without the label is neither moved, pinned, refused nor
// announced, whether or not it stores OS settings.
func TestAHelmReleaseWithoutTheKindLabelIsLeftAlone(t *testing.T) {
	for _, tc := range []struct {
		name   string
		values map[string]any
	}{
		{"with OS settings", legacyValues()},
		{"without OS settings", map[string]any{"cluster": "k"}},
		{"with a class", map[string]any{"cluster": "k", "workerClassName": "hoster"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hr := legacyRelease(tc.values, nil, nil)
			delete(hr.Labels, appsv1alpha1.ApplicationKindLabel)
			creates, patches := 0, 0
			funcs := interceptor.Funcs{
				Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					creates++
					return cl.Create(ctx, obj, opts...)
				},
				Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					patches++
					return cl.Patch(ctx, obj, patch, opts...)
				},
			}
			mg := newMigration(t, funcs, hr, machineDeployment(true))
			if result, err := mg.run(t); err != nil || result.RequeueAfter != 0 {
				t.Fatalf("result %+v, err %v", result, err)
			}
			if creates != 0 || patches != 0 {
				t.Fatalf("created %d, patched %d", creates, patches)
			}
			select {
			case event := <-mg.events.Events:
				t.Fatalf("event %q", event)
			default:
			}
		})
	}
}
