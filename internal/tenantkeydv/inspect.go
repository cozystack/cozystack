// SPDX-License-Identifier: Apache-2.0

// Package tenantkeydv finds whether a CDI DataVolume copies a volume's
// blocks, LUKS header included, from under one tenant key to under another.
// A key is that of the claim's namespace in a class a key driver claims, or
// none in any other class. The DataVolume webhooks of
// lineage-controller-webhook decide on it at admission, and cozystack-
// controller reports on DataVolumes whose source appears only later.
package tenantkeydv

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/cozystack/cozystack/pkg/encryptionkey/driver"
)

const (
	defaultClassAnnotation     = "storageclass.kubernetes.io/is-default-class"
	defaultVirtClassAnnotation = "storageclass.kubevirt.io/is-default-virt-class"

	// SourcePVC and SourceSnapshot are the kinds of source a crossing has.
	SourcePVC      = "pvc"
	SourceSnapshot = "snapshot"
)

var (
	// DataVolume is CDI's DataVolume.
	DataVolume        = schema.GroupVersionKind{Group: "cdi.kubevirt.io", Version: "v1beta1", Kind: "DataVolume"}
	gvkDataSource     = schema.GroupVersionKind{Group: "cdi.kubevirt.io", Version: "v1beta1", Kind: "DataSource"}
	gvkVolumeSnapshot = schema.GroupVersionKind{Group: "snapshot.storage.k8s.io", Version: "v1", Kind: "VolumeSnapshot"}
)

// Key is the namespace whose key a volume is under, "" for none.
type Key string

func (k Key) String() string {
	if k == "" {
		return "no tenant key"
	}
	return "the key of namespace " + string(k)
}

func (k Key) namespaceOr(fallback string) string {
	if k == "" {
		return fallback
	}
	return string(k)
}

// Crossing is a copy from under one key to under another.
type Crossing struct {
	// Kind is SourcePVC or SourceSnapshot.
	Kind string
	// Source names the claim or snapshot copied.
	Source    string
	SourceKey Key
	TargetKey Key
	// TargetClass is the class of the DataVolume's claim.
	TargetClass string
	// SourceClass is the class of the source claim, or of the claim a
	// snapshot was taken of.
	SourceClass string
}

// Finding is what Inspect found.
type Finding struct {
	// Crossing is set when the DataVolume copies across keys.
	Crossing *Crossing
	// Unchecked says why the keys could not be compared, such as a source
	// that does not exist yet. Empty when they were, or when the
	// DataVolume copies no claim or snapshot.
	Unchecked string
	// MissingSnapshot is the VolumeSnapshot, as namespace/name, the
	// DataVolume restores and that does not exist yet.
	MissingSnapshot string
}

// Inspector reads what Inspect needs.
type Inspector struct {
	Reader  client.Reader
	Drivers []driver.Driver
}

func (i *Inspector) keyOf(namespace string, sc *storagev1.StorageClass) Key {
	if sc != nil && driver.Claiming(i.Drivers, sc) != nil {
		return Key(namespace)
	}
	return ""
}

// Inspect finds whether dv, in namespace, copies across keys.
func (i *Inspector) Inspect(ctx context.Context, namespace string, dv *unstructured.Unstructured) (Finding, error) {
	kind, srcNS, srcName, unchecked, err := i.source(ctx, namespace, dv)
	if err != nil || kind == "" {
		return Finding{Unchecked: unchecked}, err
	}
	var className *string
	for _, field := range []string{"storage", "pvc"} {
		if n, ok, _ := unstructured.NestedString(dv.Object, "spec", field, "storageClassName"); ok {
			className = &n
			break
		}
	}
	target, err := i.claimClass(ctx, className)
	if err != nil {
		return Finding{}, err
	}
	var claimNS, claimName, what string
	switch kind {
	case SourcePVC:
		claimNS, claimName, what = srcNS, srcName, "PersistentVolumeClaim "+srcNS+"/"+srcName
	case SourceSnapshot:
		what = "VolumeSnapshot " + srcNS + "/" + srcName
		snap := &unstructured.Unstructured{}
		snap.SetGroupVersionKind(gvkVolumeSnapshot)
		if err := i.Reader.Get(ctx, types.NamespacedName{Namespace: srcNS, Name: srcName}, snap); err != nil {
			if apierrors.IsNotFound(err) {
				return Finding{
					MissingSnapshot: srcNS + "/" + srcName,
					Unchecked:       what + " does not exist yet; CDI waits for it, and blockstor-csi refuses the restore then if it crosses a tenant key",
				}, nil
			}
			return Finding{}, err
		}
		claimName, _, _ = unstructured.NestedString(snap.Object, "spec", "source", "persistentVolumeClaimName")
		claimNS = srcNS
		if claimName == "" {
			return Finding{Unchecked: what + " names no source claim, so its key is not known here; blockstor-csi refuses a restore that crosses a tenant key"}, nil
		}
	}
	srcClass, found, err := i.claimSourceClass(ctx, claimNS, claimName)
	if err != nil {
		return Finding{}, err
	}
	if !found {
		return Finding{Unchecked: fmt.Sprintf("PersistentVolumeClaim %s/%s behind %s does not exist, so its key is not known here; blockstor-csi refuses a copy that crosses a tenant key", claimNS, claimName, what)}, nil
	}
	sk, tk := i.keyOf(claimNS, srcClass), i.keyOf(namespace, target)
	if sk == tk {
		return Finding{}, nil
	}
	targetName, srcClassName := "<none>", "<none>"
	if target != nil {
		targetName = target.Name
	}
	if srcClass != nil {
		srcClassName = srcClass.Name
	}
	return Finding{Crossing: &Crossing{Kind: kind, Source: what, SourceKey: sk, TargetKey: tk, TargetClass: targetName, SourceClass: srcClassName}}, nil
}

// ReasonSnapshotRestoreAcrossKeys is the stable reason a restore of a
// snapshot into another key is refused with, in the admission status's
// details.causes[].reason.
const ReasonSnapshotRestoreAcrossKeys = "SnapshotRestoreAcrossKeys"

// ReasonTenantKeyToPlainClass is the stable reason a clone of a tenant-key
// volume into a class under no key is refused with: a copy there would hold
// the tenant's data in plaintext.
const ReasonTenantKeyToPlainClass = "TenantKeyToPlainClass"

// PlainClassMessage explains why a clone of a tenant-key volume into a class
// under no key is refused.
func PlainClassMessage(namespace, name string, c *Crossing) string {
	return fmt.Sprintf(
		"DataVolume %s/%s would clone %s, which is under %s, into StorageClass %s, which encrypts under no tenant key, so the copy would hold the data in plaintext. "+
			"Clone it into a tenant-key StorageClass such as %s instead",
		namespace, name, c.Source, c.SourceKey, c.TargetClass, c.SourceClass)
}

// ToPlainClass tells a clone of a tenant-key volume into a class under no key.
func (c *Crossing) ToPlainClass() bool {
	return c != nil && c.Kind == SourcePVC && c.SourceKey != "" && c.TargetKey == ""
}

// RestoreMessage explains why a restore across keys is refused and names the
// way that works: a restore under the snapshot's own key, then a clone,
// which is copied with each side opened with its own key.
func RestoreMessage(namespace, name string, c *Crossing) string {
	return fmt.Sprintf(
		"DataVolume %s/%s would restore %s, which is under %s, into StorageClass %s under %s. "+
			"Across keys CDI first restores a snapshot into a temporary volume of a class it picks itself, which need not be under either key. "+
			"Restore it into a DataVolume of StorageClass %s in namespace %s instead, then clone that DataVolume into StorageClass %s: a clone across keys is copied with each side opened with its own key",
		namespace, name, c.Source, c.SourceKey, c.TargetClass, c.TargetKey, c.SourceClass, c.SourceKey.namespaceOr(namespace), c.TargetClass)
}

// source returns SourcePVC or SourceSnapshot with where it is, following a
// sourceRef to its DataSource; "" for any other source.
func (i *Inspector) source(ctx context.Context, namespace string, dv *unstructured.Unstructured) (kind, srcNS, srcName, unchecked string, err error) {
	obj, ns := dv.Object, namespace
	if k, ok, _ := unstructured.NestedString(dv.Object, "spec", "sourceRef", "kind"); ok && k == gvkDataSource.Kind {
		name, _, _ := unstructured.NestedString(dv.Object, "spec", "sourceRef", "name")
		if refNS, ok, _ := unstructured.NestedString(dv.Object, "spec", "sourceRef", "namespace"); ok && refNS != "" {
			ns = refNS
		}
		ds := &unstructured.Unstructured{}
		ds.SetGroupVersionKind(gvkDataSource)
		if err := i.Reader.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, ds); err != nil {
			if apierrors.IsNotFound(err) {
				return "", "", "", "DataSource " + ns + "/" + name + " does not exist yet; blockstor-csi refuses a copy that crosses a tenant key", nil
			}
			return "", "", "", "", err
		}
		obj = ds.Object
	}
	for _, k := range []string{SourcePVC, SourceSnapshot} {
		name, ok, _ := unstructured.NestedString(obj, "spec", "source", k, "name")
		if !ok || name == "" {
			continue
		}
		srcNS := ns
		if n, ok, _ := unstructured.NestedString(obj, "spec", "source", k, "namespace"); ok && n != "" {
			srcNS = n
		}
		return k, srcNS, name, "", nil
	}
	return "", "", "", "", nil
}

func (i *Inspector) storageClass(ctx context.Context, name string) (*storagev1.StorageClass, error) {
	sc := &storagev1.StorageClass{}
	if err := i.Reader.Get(ctx, types.NamespacedName{Name: name}, sc); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return sc, nil
}

// claimClass resolves the class of a DataVolume's claim as CDI does: the one
// it names, else the default virtualization class, else the default class.
func (i *Inspector) claimClass(ctx context.Context, name *string) (*storagev1.StorageClass, error) {
	if name != nil && *name != "" {
		return i.storageClass(ctx, *name)
	}
	classes := &storagev1.StorageClassList{}
	if err := i.Reader.List(ctx, classes); err != nil {
		return nil, err
	}
	for _, a := range []string{defaultVirtClassAnnotation, defaultClassAnnotation} {
		for j := range classes.Items {
			if classes.Items[j].Annotations[a] == "true" {
				return &classes.Items[j], nil
			}
		}
	}
	return nil, nil
}

// claimSourceClass is the class of a claim; found is false when the claim
// does not exist. A claim without a class, or of a class that does not
// exist, is under no key.
func (i *Inspector) claimSourceClass(ctx context.Context, namespace, name string) (*storagev1.StorageClass, bool, error) {
	pvc := &corev1.PersistentVolumeClaim{}
	if err := i.Reader.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, pvc); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if pvc.Spec.StorageClassName == nil || *pvc.Spec.StorageClassName == "" {
		return nil, true, nil
	}
	sc, err := i.storageClass(ctx, *pvc.Spec.StorageClassName)
	return sc, true, err
}
