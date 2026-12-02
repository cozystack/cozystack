// SPDX-License-Identifier: Apache-2.0

package driver

import (
	"context"
	"reflect"
	"strings"
	"testing"

	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/cozystack/cozystack/pkg/encryptionkey"
)

func tenantKeyClass() *storagev1.StorageClass {
	return &storagev1.StorageClass{
		ObjectMeta:  metav1.ObjectMeta{Name: "replicated-tenant-key"},
		Provisioner: BlockstorCSIProvisioner,
		Parameters: map[string]string{
			"linstor.csi.linbit.com/storagePool":             "data",
			"linstor.csi.linbit.com/layerList":               "drbd storage",
			BlockstorEncryptionParam:                         "tenant-key",
			"csi.storage.k8s.io/node-stage-secret-name":      encryptionkey.SecretName,
			"csi.storage.k8s.io/node-stage-secret-namespace": "${pvc.namespace}",
		},
	}
}

func TestBlockstorCSIClaimsOnlyTheFullOption(t *testing.T) {
	d := &BlockstorCSI{}
	if ok, reason := d.ClaimsClass(tenantKeyClass()); !ok {
		t.Fatalf("full option not claimed: %s", reason)
	}

	plain := tenantKeyClass()
	delete(plain.Parameters, BlockstorEncryptionParam)
	if ok, reason := d.ClaimsClass(plain); ok || reason != "" {
		t.Errorf("plain class: claimed %v, reason %q", ok, reason)
	}

	raw := tenantKeyClass()
	raw.Parameters[BlockstorEncryptionParam] = "raw-ciphertext"
	if ok, reason := d.ClaimsClass(raw); ok || reason != "" || !d.RawCiphertextClass(raw) || d.RawCiphertextClass(tenantKeyClass()) {
		t.Errorf("raw-ciphertext class: claimed %v, reason %q", ok, reason)
	}
	if Mode([]Driver{d}, raw) != encryptionkey.ModeRawCiphertext || Mode([]Driver{d}, tenantKeyClass()) != encryptionkey.ModeTenantKey || Mode([]Driver{d}, plain) != "" {
		t.Error("modes")
	}

	// A raw-ciphertext class blockstor-csi would refuse is no
	// raw-ciphertext class, and says why.
	badRaw := tenantKeyClass()
	badRaw.Parameters[BlockstorEncryptionParam] = "raw-ciphertext"
	badRaw.Parameters["blockstor.cozystack.io/mode"] = "raw"
	if ok, reason := d.ClaimsClass(badRaw); ok || !strings.Contains(reason, "unknown parameter blockstor.cozystack.io/mode") || d.RawCiphertextClass(badRaw) {
		t.Errorf("refused raw-ciphertext class: claimed %v, reason %q", ok, reason)
	}
	if Mode([]Driver{d}, badRaw) != "" {
		t.Error("a refused class has a mode")
	}

	// linstor-csi's own option keeps its boolean meaning and is not ours.
	upstream := tenantKeyClass()
	delete(upstream.Parameters, BlockstorEncryptionParam)
	upstream.Parameters["linstor.csi.linbit.com/encryption"] = "true"
	if ok, reason := d.ClaimsClass(upstream); ok || reason != "" {
		t.Errorf("upstream encryption: claimed %v, reason %q", ok, reason)
	}

	// LUKS goes straight above the storage device in a class without DRBD.
	noDRBD := tenantKeyClass()
	noDRBD.Parameters["linstor.csi.linbit.com/layerList"] = "storage"
	if ok, reason := d.ClaimsClass(noDRBD); !ok {
		t.Errorf("class without DRBD not claimed: %s", reason)
	}

	foreign := tenantKeyClass()
	foreign.Provisioner = "rbd.csi.ceph.com"
	if ok, reason := d.ClaimsClass(foreign); ok || reason != "" {
		t.Errorf("foreign class: claimed %v, reason %q", ok, reason)
	}

	for name, mutate := range map[string]func(*storagev1.StorageClass){
		"fixed namespace": func(sc *storagev1.StorageClass) {
			sc.Parameters["csi.storage.k8s.io/node-stage-secret-namespace"] = "tenant-acme"
		},
		"no node-stage name": func(sc *storagev1.StorageClass) { delete(sc.Parameters, "csi.storage.k8s.io/node-stage-secret-name") },
		"another Secret":     func(sc *storagev1.StorageClass) { sc.Parameters["csi.storage.k8s.io/node-stage-secret-name"] = "mine" },
		"luks below DRBD": func(sc *storagev1.StorageClass) {
			sc.Parameters["linstor.csi.linbit.com/layerList"] = "drbd luks storage"
		},
		"another encryption":         func(sc *storagev1.StorageClass) { sc.Parameters[BlockstorEncryptionParam] = "master-key" },
		"another option of ours":     func(sc *storagev1.StorageClass) { sc.Parameters["blockstor.cozystack.io/keyring"] = "x" },
		"the option in another case": func(sc *storagev1.StorageClass) { sc.Parameters[BlockstorEncryptionParam] = "Tenant-Key" },
	} {
		sc := tenantKeyClass()
		mutate(sc)
		if ok, reason := d.ClaimsClass(sc); ok || reason == "" {
			t.Errorf("%s: claimed %v, reason %q", name, ok, reason)
		}
	}
}

func object(kind, name string, spec map[string]any) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{"spec": spec}}
	u.SetAPIVersion("blockstor.org/v1alpha1")
	u.SetKind(kind)
	u.SetName(name)
	return u
}

// rd is a resource definition as blockstor-csi leaves it.
func rd(name, namespace, mode string) *unstructured.Unstructured {
	return rdUnder(name, namespace, mode, "g1-0123456789abcdef")
}

func rdUnder(name, namespace, mode, kekID string) *unstructured.Unstructured {
	props := map[string]any{}
	if namespace != "" {
		props[BlockstorOwnerProp] = namespace
		props[BlockstorModeProp] = mode
		props[BlockstorKEKIDProp] = kekID
	}
	return object("ResourceDefinition", name, map[string]any{"extraProps": props})
}

// rdInPhase is a tenant-key resource definition of tenant-acme whose KEK ID
// is unset, as blockstor-csi leaves it until the first stage records one.
func rdInPhase(name, phase string) *unstructured.Unstructured {
	u := rdUnder(name, "tenant-acme", "tenant-key", BlockstorUnset)
	props := u.Object["spec"].(map[string]any)["extraProps"].(map[string]any)
	props[BlockstorPhaseProp] = phase
	return u
}

// snapshot is a snapshot of parent carrying props, given as key, value
// pairs.
func snapshot(name, parent string, props ...string) *unstructured.Unstructured {
	spec := map[string]any{"resourceDefinitionName": parent, "snapshotName": name}
	if len(props) > 0 {
		m := map[string]any{}
		for i := 0; i+1 < len(props); i += 2 {
			m[props[i]] = props[i+1]
		}
		spec["extraProps"] = m
	}
	return object("Snapshot", parent+"."+name, spec)
}

func usage(t *testing.T, objs ...client.Object) (Usage, error) {
	t.Helper()
	c := fake.NewClientBuilder().WithScheme(runtime.NewScheme()).WithObjects(objs...).Build()
	return (&BlockstorCSI{Reader: c}).Usage(context.Background(), "tenant-acme")
}

// Usage counts the namespace's tenant-key volumes and their snapshots, and
// the KEK IDs they record: a snapshot's own when it has one, its
// definition's otherwise.
func TestBlockstorCSIUsageCountsTheNamespaceVolumesSnapshotsAndKEKIDs(t *testing.T) {
	u, err := usage(t,
		rd("pvc-a", "tenant-acme", "tenant-key"),
		rdUnder("pvc-b", "tenant-acme", "tenant-key", "g2-ff"),
		rd("pvc-backup", "tenant-acme", "raw-ciphertext"),
		rd("pvc-odd", "tenant-acme", "-"),
		rd("pvc-other", "tenant-other", "tenant-key"),
		rd("pvc-plain", "", ""),
		snapshot("s1", "pvc-a"),
		snapshot("s2", "pvc-b", BlockstorKEKIDProp, "g1-old"),
		snapshot("s3", "pvc-backup"),
		snapshot("s4", "pvc-other"),
		snapshot("s5", "pvc-plain"),
	)
	if err != nil {
		t.Fatal(err)
	}
	want := Usage{Volumes: 2, Snapshots: 2, KEKIDs: map[string]int{"g1-0123456789abcdef": 2, "g2-ff": 1, "g1-old": 1}}
	if !reflect.DeepEqual(u, want) {
		t.Fatalf("usage %+v, want %+v", u, want)
	}
}

// A volume no node has staged records the KEK ID as BlockstorUnset. In phase
// new or formatting it holds no data, so it is a volume under no key; in any
// other phase it may hold data under a key nobody recorded. A snapshot that
// records no KEK ID is read by its own phase, not by what its definition
// records since.
func TestBlockstorCSIUsageReadsAnUnsetKEKIDByPhase(t *testing.T) {
	u, err := usage(t,
		rdInPhase("pvc-new", "new"),
		rdInPhase("pvc-formatting", "formatting"),
		rdInPhase("pvc-restoring", "raw-restore"),
		rdInPhase("pvc-unknown", BlockstorUnset),
		rd("pvc-a", "tenant-acme", "tenant-key"),
		snapshot("early", "pvc-a", BlockstorKEKIDProp, BlockstorUnset, BlockstorPhaseProp, "new"),
		snapshot("mid-restore", "pvc-a", BlockstorKEKIDProp, BlockstorUnset, BlockstorPhaseProp, "raw-restore"),
		snapshot("bare", "pvc-new"),
	)
	if err != nil {
		t.Fatal(err)
	}
	want := Usage{Volumes: 5, Snapshots: 3, KEKIDs: map[string]int{"g1-0123456789abcdef": 1}, Unrecorded: 3}
	if !reflect.DeepEqual(u, want) {
		t.Fatalf("usage %+v, want %+v", u, want)
	}
}

func TestBlockstorCSIUsageOfANamespaceWithNothing(t *testing.T) {
	u, err := usage(t, rd("pvc-other", "tenant-other", "tenant-key"))
	if err != nil || u.Volumes != 0 || u.Snapshots != 0 || len(u.KEKIDs) != 0 {
		t.Fatalf("usage %+v, %v", u, err)
	}
}

func TestBlockstorCSIUsageFailsWithoutAReader(t *testing.T) {
	if _, err := (&BlockstorCSI{}).Usage(context.Background(), "tenant-acme"); err == nil || !strings.Contains(err.Error(), "reader") {
		t.Fatalf("got %v", err)
	}
}

func TestNewRefusesAnUnknownDriver(t *testing.T) {
	ds, err := New([]string{"blockstor-csi", " blockstor-csi", ""}, nil)
	if err != nil || len(ds) != 1 || ds[0].Name() != BlockstorCSIName {
		t.Fatalf("drivers %v, %v", ds, err)
	}
	if _, err := New([]string{"ceph-rbd"}, nil); err == nil || !strings.Contains(err.Error(), "blockstor-csi") {
		t.Fatalf("unknown driver: %v", err)
	}
	if Claiming(ds, tenantKeyClass()) == nil || Lookup(ds, "ceph-rbd") != nil {
		t.Fatal("lookup")
	}
}

// Where blockstor's resources are not served, as before the linstor package
// installs its definitions, Usage says so instead of counting nothing, so the
// key controller decides nothing on records it could not read.
func TestBlockstorCSIUsageFailsWhereBlockstorIsNotServed(t *testing.T) {
	c := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		List: func(_ context.Context, _ client.WithWatch, list client.ObjectList, _ ...client.ListOption) error {
			gvk := list.GetObjectKind().GroupVersionKind()
			return &meta.NoKindMatchError{GroupKind: gvk.GroupKind(), SearchedVersions: []string{gvk.Version}}
		},
	}).Build()
	_, err := (&BlockstorCSI{Reader: c}).Usage(context.Background(), "tenant-acme")
	if err == nil || !meta.IsNoMatchError(err) || !strings.Contains(err.Error(), "not served") {
		t.Fatalf("got %v", err)
	}
}
