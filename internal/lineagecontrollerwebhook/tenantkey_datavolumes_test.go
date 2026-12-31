package lineagecontrollerwebhook

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/cozystack/cozystack/pkg/encryptionkey/driver"
)

func storageClass(name string, params, ann map[string]string) *storagev1.StorageClass {
	return &storagev1.StorageClass{
		ObjectMeta:  metav1.ObjectMeta{Name: name, Annotations: ann},
		Provisioner: driver.BlockstorCSIProvisioner,
		Parameters:  params,
	}
}

func tenantKeyParams() map[string]string {
	return map[string]string{
		"linstor.csi.linbit.com/layerList":               "drbd storage",
		driver.BlockstorEncryptionParam:                  "tenant-key",
		"csi.storage.k8s.io/node-stage-secret-name":      "default.encryption-key",
		"csi.storage.k8s.io/node-stage-secret-namespace": "${pvc.namespace}",
	}
}

func claimIn(ns, name, sc string) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Spec:       corev1.PersistentVolumeClaimSpec{StorageClassName: ptr.To(sc)},
	}
}

func unstr(apiVersion, kind, ns, name string, obj map[string]any) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: obj}
	u.SetAPIVersion(apiVersion)
	u.SetKind(kind)
	u.SetNamespace(ns)
	u.SetName(name)
	return u
}

func newTenantKeyDataVolumes(t *testing.T) *TenantKeyDataVolumes {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := storagev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	objs := []client.Object{
		storageClass("replicated", nil, map[string]string{"storageclass.kubevirt.io/is-default-virt-class": "true"}),
		storageClass("replicated-tenant-key", tenantKeyParams(), nil),
		claimIn("tenant-a", "secret-disk", "replicated-tenant-key"),
		claimIn("tenant-a", "secret-disk-2", "replicated-tenant-key"),
		claimIn("tenant-a", "plain-disk", "replicated"),
		claimIn("cozy-public", "golden", "replicated"),
		unstr("snapshot.storage.k8s.io/v1", "VolumeSnapshot", "tenant-a", "secret-snap", map[string]any{"spec": map[string]any{"source": map[string]any{"persistentVolumeClaimName": "secret-disk"}}}),
		unstr("snapshot.storage.k8s.io/v1", "VolumeSnapshot", "tenant-a", "plain-snap", map[string]any{"spec": map[string]any{"source": map[string]any{"persistentVolumeClaimName": "plain-disk"}}}),
		unstr("snapshot.storage.k8s.io/v1", "VolumeSnapshot", "tenant-a", "orphan-snap", map[string]any{"spec": map[string]any{"source": map[string]any{"persistentVolumeClaimName": "gone"}}}),
		unstr("cdi.kubevirt.io/v1beta1", "DataSource", "cozy-public", "ubuntu", map[string]any{"spec": map[string]any{"source": map[string]any{"pvc": map[string]any{"name": "golden"}}}}),
		unstr("cdi.kubevirt.io/v1beta1", "DataSource", "tenant-a", "secret-source", map[string]any{"spec": map[string]any{"source": map[string]any{"snapshot": map[string]any{"name": "secret-snap"}}}}),
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
	return NewTenantKeyDataVolumes(c, []driver.Driver{&driver.BlockstorCSI{}})
}

// dataVolume builds a DataVolume; class "" leaves storageClassName out, so
// the default virtualization class applies.
func dataVolume(ns, class string, source, sourceRef map[string]any, ann map[string]any) map[string]any {
	spec := map[string]any{"storage": map[string]any{}}
	if class != "" {
		spec["storage"] = map[string]any{"storageClassName": class}
	}
	if source != nil {
		spec["source"] = source
	}
	if sourceRef != nil {
		spec["sourceRef"] = sourceRef
	}
	meta := map[string]any{"namespace": ns, "name": "disk"}
	if ann != nil {
		meta["annotations"] = ann
	}
	return map[string]any{"apiVersion": "cdi.kubevirt.io/v1beta1", "kind": "DataVolume", "metadata": meta, "spec": spec}
}

func dvRequest(t *testing.T, ns string, obj map[string]any) admission.Request {
	t.Helper()
	raw, err := json.Marshal(obj)
	if err != nil {
		t.Fatal(err)
	}
	return admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		Operation: admissionv1.Create,
		Namespace: ns,
		Name:      "disk",
		Kind:      metav1.GroupVersionKind{Group: "cdi.kubevirt.io", Version: "v1beta1", Kind: "DataVolume"},
		Object:    runtime.RawExtension{Raw: raw},
	}}
}

func pvcSource(ns, name string) map[string]any {
	src := map[string]any{"name": name}
	if ns != "" {
		src["namespace"] = ns
	}
	return map[string]any{"pvc": src}
}

func snapSource(ns, name string) map[string]any {
	src := map[string]any{"name": name}
	if ns != "" {
		src["namespace"] = ns
	}
	return map[string]any{"snapshot": src}
}

// copies reports whether the mutator set the clone type to copy.
func copies(t *testing.T, res admission.Response) bool {
	t.Helper()
	if !res.Allowed {
		t.Fatalf("the mutator refused: %v", res.Result)
	}
	for _, p := range res.Patches {
		if strings.Contains(p.Path, "annotations") {
			raw, _ := json.Marshal(p.Value)
			if strings.Contains(string(raw), `"copy"`) {
				return true
			}
		}
	}
	return false
}

func TestTenantKeyClonesAcrossKeysAreCopied(t *testing.T) {
	for _, tc := range []struct {
		name string
		ns   string
		dv   map[string]any
		copy bool
	}{
		{"golden image into a tenant-key class", "tenant-a",
			dataVolume("tenant-a", "replicated-tenant-key", pvcSource("cozy-public", "golden"), nil, nil), true},
		{"golden image through a DataSource into a tenant-key class", "tenant-a",
			dataVolume("tenant-a", "replicated-tenant-key", nil, map[string]any{"kind": "DataSource", "namespace": "cozy-public", "name": "ubuntu"}, nil), true},
		{"tenant-key disk into a plain class, which the validator refuses", "tenant-a",
			dataVolume("tenant-a", "replicated", pvcSource("", "secret-disk"), nil, nil), false},
		{"tenant-key disk into another tenant's key", "tenant-b",
			dataVolume("tenant-b", "replicated-tenant-key", pvcSource("tenant-a", "secret-disk"), nil, nil), true},
		{"tenant-key disk under its own key", "tenant-a",
			dataVolume("tenant-a", "replicated-tenant-key", pvcSource("", "secret-disk-2"), nil, nil), false},
		{"golden image into a plain class", "tenant-a",
			dataVolume("tenant-a", "replicated", pvcSource("cozy-public", "golden"), nil, nil), false},
		{"golden image through a DataSource into a plain class", "tenant-a",
			dataVolume("tenant-a", "replicated", nil, map[string]any{"kind": "DataSource", "namespace": "cozy-public", "name": "ubuntu"}, nil), false},
		{"source claim that does not exist", "tenant-a",
			dataVolume("tenant-a", "replicated-tenant-key", pvcSource("", "missing"), nil, nil), false},
		{"import over HTTP", "tenant-a",
			dataVolume("tenant-a", "replicated-tenant-key", map[string]any{"http": map[string]any{"url": "https://example.org/disk.img"}}, nil, nil), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := newTenantKeyDataVolumes(t).Mutator().Handle(context.Background(), dvRequest(t, tc.ns, tc.dv))
			if got := copies(t, res); got != tc.copy {
				t.Fatalf("set copy %v, want %v (patches %v)", got, tc.copy, res.Patches)
			}
		})
	}
}

// A clone type already set to copy needs nothing; one set to anything else
// across keys is overwritten, since csi-clone or snapshot would copy blocks.
func TestTenantKeyCloneTypeIsOnlyEverCopy(t *testing.T) {
	w := newTenantKeyDataVolumes(t)
	dv := dataVolume("tenant-b", "replicated-tenant-key", pvcSource("tenant-a", "secret-disk"), nil, map[string]any{cloneTypeAnnotation: "copy"})
	if res := w.Mutator().Handle(context.Background(), dvRequest(t, "tenant-b", dv)); !res.Allowed || len(res.Patches) != 0 {
		t.Fatalf("patched a DataVolume that already copies: %v", res.Patches)
	}
	dv = dataVolume("tenant-b", "replicated-tenant-key", pvcSource("tenant-a", "secret-disk"), nil, map[string]any{cloneTypeAnnotation: "csi-clone", "keep": "me"})
	res := w.Mutator().Handle(context.Background(), dvRequest(t, "tenant-b", dv))
	if !copies(t, res) {
		t.Fatalf("left csi-clone across keys: %v", res.Patches)
	}
	for _, p := range res.Patches {
		if strings.Contains(p.Path, "keep") {
			t.Fatalf("touched another annotation: %v", res.Patches)
		}
	}
}

// A clone of a tenant-key volume into a class under no key is refused,
// whatever clone type it asks for: the copy would hold the data in
// plaintext.
func TestTenantKeyClonesIntoAPlainClassAreRefused(t *testing.T) {
	for _, tc := range []struct {
		name    string
		ns      string
		dv      map[string]any
		refused bool
	}{
		{"tenant-key disk into a plain class", "tenant-a",
			dataVolume("tenant-a", "replicated", pvcSource("", "secret-disk"), nil, nil), true},
		{"tenant-key disk into the default class", "tenant-a",
			dataVolume("tenant-a", "", pvcSource("", "secret-disk"), nil, nil), true},
		{"tenant-key disk into a plain class as a copy", "tenant-a",
			dataVolume("tenant-a", "replicated", pvcSource("", "secret-disk"), nil, map[string]any{cloneTypeAnnotation: "copy"}), true},
		{"another tenant's disk into a plain class", "tenant-b",
			dataVolume("tenant-b", "replicated", pvcSource("tenant-a", "secret-disk"), nil, nil), true},
		{"plain disk into a plain class", "tenant-a",
			dataVolume("tenant-a", "replicated", pvcSource("", "plain-disk"), nil, nil), false},
		{"golden image into a tenant-key class", "tenant-a",
			dataVolume("tenant-a", "replicated-tenant-key", pvcSource("cozy-public", "golden"), nil, nil), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newTenantKeyDataVolumes(t)
			res := w.Validator().Handle(context.Background(), dvRequest(t, tc.ns, tc.dv))
			if res.Allowed == tc.refused {
				t.Fatalf("allowed %v: %v", res.Allowed, res.Result)
			}
			if !tc.refused {
				return
			}
			if d := res.Result.Details; d == nil || len(d.Causes) != 1 || string(d.Causes[0].Type) != "TenantKeyToPlainClass" {
				t.Errorf("details %+v, want the reason TenantKeyToPlainClass", d)
			}
			if !strings.Contains(res.Result.Message, "plaintext") || !strings.Contains(res.Result.Message, "replicated-tenant-key") {
				t.Errorf("message does not say why or what to use: %s", res.Result.Message)
			}
			if m := w.Mutator().Handle(context.Background(), dvRequest(t, tc.ns, tc.dv)); !m.Allowed || len(m.Patches) != 0 {
				t.Errorf("the mutator made a refused clone a copy: %v", m.Patches)
			}
		})
	}
}

func TestTenantKeyRestoresAcrossKeysAreRefused(t *testing.T) {
	for _, tc := range []struct {
		name    string
		ns      string
		dv      map[string]any
		refused bool
	}{
		{"tenant-key snapshot into a plain class", "tenant-a",
			dataVolume("tenant-a", "replicated", snapSource("", "secret-snap"), nil, nil), true},
		{"tenant-key snapshot into another tenant's key", "tenant-b",
			dataVolume("tenant-b", "replicated-tenant-key", snapSource("tenant-a", "secret-snap"), nil, nil), true},
		{"tenant-key snapshot through a DataSource into another tenant", "tenant-b",
			dataVolume("tenant-b", "replicated-tenant-key", nil, map[string]any{"kind": "DataSource", "namespace": "tenant-a", "name": "secret-source"}, nil), true},
		{"plain snapshot into a tenant-key class", "tenant-a",
			dataVolume("tenant-a", "replicated-tenant-key", snapSource("", "plain-snap"), nil, nil), true},
		{"tenant-key snapshot under its own key", "tenant-a",
			dataVolume("tenant-a", "replicated-tenant-key", snapSource("", "secret-snap"), nil, nil), false},
		{"plain snapshot into a plain class", "tenant-a",
			dataVolume("tenant-a", "replicated", snapSource("", "plain-snap"), nil, nil), false},
		{"snapshot whose claim is gone", "tenant-a",
			dataVolume("tenant-a", "replicated", snapSource("", "orphan-snap"), nil, nil), false},
		{"clone of a claim across keys, which the mutator handles", "tenant-b",
			dataVolume("tenant-b", "replicated-tenant-key", pvcSource("tenant-a", "secret-disk"), nil, nil), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := newTenantKeyDataVolumes(t).Validator().Handle(context.Background(), dvRequest(t, tc.ns, tc.dv))
			if res.Allowed == tc.refused {
				t.Fatalf("allowed %v: %v", res.Allowed, res.Result)
			}
			if !tc.refused {
				return
			}
			if !strings.Contains(res.Result.Message, "then clone that DataVolume") {
				t.Errorf("message does not name the way across keys: %s", res.Result.Message)
			}
			if d := res.Result.Details; d == nil || len(d.Causes) != 1 || string(d.Causes[0].Type) != "SnapshotRestoreAcrossKeys" {
				t.Errorf("details %+v, want the reason SnapshotRestoreAcrossKeys", d)
			}
		})
	}
}

// What cannot be checked at admission is admitted with a warning that says
// why, never silently.
func TestTenantKeyUncheckedDataVolumesAreAdmittedWithAWarning(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		dv         map[string]any
	}{
		{"snapshot that does not exist yet", "VolumeSnapshot tenant-a/later does not exist yet",
			dataVolume("tenant-a", "replicated-tenant-key", snapSource("", "later"), nil, nil)},
		{"DataSource that does not exist yet", "DataSource cozy-public/later does not exist yet",
			dataVolume("tenant-a", "replicated-tenant-key", nil, map[string]any{"kind": "DataSource", "namespace": "cozy-public", "name": "later"}, nil)},
		{"source claim that does not exist", "PersistentVolumeClaim tenant-a/missing",
			dataVolume("tenant-a", "replicated-tenant-key", pvcSource("", "missing"), nil, nil)},
		{"snapshot whose claim is gone", "PersistentVolumeClaim tenant-a/gone",
			dataVolume("tenant-a", "replicated", snapSource("", "orphan-snap"), nil, nil)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newTenantKeyDataVolumes(t)
			for name, h := range map[string]admission.Handler{"mutator": w.Mutator(), "validator": w.Validator()} {
				res := h.Handle(context.Background(), dvRequest(t, "tenant-a", tc.dv))
				if !res.Allowed || len(res.Patches) != 0 {
					t.Fatalf("%s: allowed %v, patches %v", name, res.Allowed, res.Patches)
				}
				if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], tc.want) {
					t.Fatalf("%s: warnings %q, want one naming %q", name, res.Warnings, tc.want)
				}
			}
		})
	}

	// Nothing to check is no reason to warn.
	w := newTenantKeyDataVolumes(t)
	dv := dataVolume("tenant-a", "replicated-tenant-key", map[string]any{"http": map[string]any{"url": "https://example.org/disk.img"}}, nil, nil)
	if res := w.Validator().Handle(context.Background(), dvRequest(t, "tenant-a", dv)); !res.Allowed || len(res.Warnings) != 0 {
		t.Fatalf("import: %v %q", res.Allowed, res.Warnings)
	}
}
