// SPDX-License-Identifier: Apache-2.0

package driver

import (
	"context"
	"strings"
	"testing"

	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/cozystack/cozystack/pkg/encryptionkey"
)

func tenantKeyClass() *storagev1.StorageClass {
	return &storagev1.StorageClass{
		ObjectMeta:  metav1.ObjectMeta{Name: "replicated-tenant-key"},
		Provisioner: BlockstorCSIProvisioner,
		Parameters: map[string]string{
			"linstor.csi.linbit.com/storagePool":             "data",
			"linstor.csi.linbit.com/layerList":               "drbd storage",
			"linstor.csi.linbit.com/encryption":              "tenant-key",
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
	delete(plain.Parameters, "linstor.csi.linbit.com/encryption")
	if ok, reason := d.ClaimsClass(plain); ok || reason != "" {
		t.Errorf("plain class: claimed %v, reason %q", ok, reason)
	}

	raw := tenantKeyClass()
	raw.Parameters["linstor.csi.linbit.com/encryption"] = "raw-ciphertext"
	if ok, reason := d.ClaimsClass(raw); ok || reason != "" {
		t.Errorf("raw-ciphertext class: claimed %v, reason %q", ok, reason)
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
		"another encryption": func(sc *storagev1.StorageClass) { sc.Parameters["linstor.csi.linbit.com/encryption"] = "master-key" },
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

// rd is a resource definition as blockstor-csi leaves it: every property
// written, "-" for no value.
func rd(name, namespace, phase, versions string) *unstructured.Unstructured {
	props := map[string]any{}
	if namespace != "" {
		props[BlockstorOwnerProp] = namespace
		props[BlockstorPhaseProp] = phase
		props[BlockstorKeyVersionsProp] = versions
	}
	return object("ResourceDefinition", name, map[string]any{"extraProps": props})
}

func snapshot(name, parent, versions string) *unstructured.Unstructured {
	spec := map[string]any{"resourceDefinitionName": parent, "snapshotName": name}
	if versions != "" {
		spec["props"] = map[string]any{BlockstorPhaseProp: "ready", BlockstorKeyVersionsProp: versions}
	}
	return object("Snapshot", parent+"."+name, spec)
}

func usage(t *testing.T, objs ...client.Object) (Usage, error) {
	t.Helper()
	c := fake.NewClientBuilder().WithScheme(runtime.NewScheme()).WithObjects(objs...).Build()
	return (&BlockstorCSI{Reader: c}).Usage(context.Background(), "tenant-acme")
}

func TestBlockstorCSIUsageCountsTheNamespaceVolumesAndSnapshots(t *testing.T) {
	u, err := usage(t,
		rd("pvc-a", "tenant-acme", "ready", "new"),
		rd("pvc-b", "tenant-acme", "ready", "new,old"),
		rd("pvc-fresh", "tenant-acme", "new", "-"),
		rd("pvc-golden", "tenant-acme", "encrypt-pending", "-"),
		rd("pvc-other", "tenant-other", "ready", "theirs"),
		rd("pvc-plain", "", "", ""),
		snapshot("s1", "pvc-a", "older"),
		snapshot("s3", "pvc-other", "theirs"),
	)
	if err != nil {
		t.Fatal(err)
	}
	if u.Volumes != 5 || !u.Complete {
		t.Fatalf("usage %+v, want 5 volumes, complete", u)
	}
	if len(u.InUse) != 3 || !u.InUse["new"] || !u.InUse["old"] || !u.InUse["older"] {
		t.Fatalf("in use %v, want new, old and older", u.InUse)
	}
}

// A volume that may hold a version it cannot name keeps every earlier one:
// a header written while the Secret had no key-id, or one whose format
// began and recorded nothing yet.
func TestBlockstorCSIUsageIsIncompleteWhileAVersionIsUnknown(t *testing.T) {
	for name, vol := range map[string]*unstructured.Unstructured{
		"unknown version":   rd("pvc-a", "tenant-acme", "ready", "new,unknown"),
		"formatting":        rd("pvc-a", "tenant-acme", "formatting", "-"),
		"restored raw":      rd("pvc-a", "tenant-acme", "raw-restore", "-"),
		"snapshot of a raw": nil,
	} {
		t.Run(name, func(t *testing.T) {
			objs := []client.Object{rd("pvc-b", "tenant-acme", "ready", "new")}
			if vol != nil {
				objs = append(objs, vol)
			} else {
				objs = append(objs, object("Snapshot", "pvc-b.s1", map[string]any{"resourceDefinitionName": "pvc-b", "props": map[string]any{BlockstorPhaseProp: "raw-restore"}}))
			}
			u, err := usage(t, objs...)
			if err != nil {
				t.Fatal(err)
			}
			if u.Complete {
				t.Fatalf("usage %+v, want incomplete", u)
			}
		})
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
