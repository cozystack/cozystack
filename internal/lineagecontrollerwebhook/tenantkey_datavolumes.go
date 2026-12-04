package lineagecontrollerwebhook

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/cozystack/cozystack/pkg/encryptionkey/driver"
)

// The tenant-key DataVolume webhooks are served at these paths; the chart's
// webhook configurations point at them.
const (
	TenantKeyCloneMutatorPath     = "/mutate-tenant-key-clone"
	TenantKeyRestoreValidatorPath = "/validate-tenant-key-restore"
)

const (
	// cloneTypeAnnotation is CDI's per-claim clone strategy. CDI copies a
	// DataVolume's annotations onto its claim once, when it creates it
	// (controller-base.go:1149-1152 at v1.66.1), and the clone populator
	// takes the claim's value before it asks the planner, which is where
	// the CDI object's cloneStrategyOverride is read
	// (clone-populator.go:348-350).
	cloneTypeAnnotation = "cdi.kubevirt.io/cloneType"
	cloneTypeCopy       = "copy"

	defaultClassAnnotation     = "storageclass.kubernetes.io/is-default-class"
	defaultVirtClassAnnotation = "storageclass.kubevirt.io/is-default-virt-class"
)

var (
	gvkDataSource     = schema.GroupVersionKind{Group: "cdi.kubevirt.io", Version: "v1beta1", Kind: "DataSource"}
	gvkVolumeSnapshot = schema.GroupVersionKind{Group: "snapshot.storage.k8s.io", Version: "v1", Kind: "VolumeSnapshot"}
)

// TenantKeyDataVolumes keeps a DataVolume from copying a volume's blocks,
// LUKS header included, from under one key to under another. A key is that
// of the claim's namespace in a class a key driver claims, or none in any
// other class.
//
// A clone of a claim across keys is turned into CDI's host-assisted copy,
// which kubelet runs with each side opened with its own key, by setting the
// DataVolume's clone type to copy. A clone under one key is left alone and
// stays a fast CSI clone. Only copy is ever written: a pre-set strategy skips
// the planner's compatibility checks, which copy does not need.
//
// A restore of a snapshot across keys is refused instead. CDI's host-assisted
// restore first restores the snapshot into a temporary claim in a class it
// picks by name among those of the snapshot's driver (planner.go:843-861),
// which may be a plain class, so the message names the way that works: a
// restore under the snapshot's own key, then a clone with copy.
//
// It reads the source claim, snapshot, DataSource and StorageClasses, which a
// ValidatingAdmissionPolicy cannot.
type TenantKeyDataVolumes struct {
	reader  client.Reader
	drivers []driver.Driver
}

// NewTenantKeyDataVolumes builds the webhooks over reader, normally the
// manager's uncached reader: a claim is read once per admission, and an
// informer on every claim of the cluster costs more than that.
func NewTenantKeyDataVolumes(reader client.Reader, drivers []driver.Driver) *TenantKeyDataVolumes {
	return &TenantKeyDataVolumes{reader: reader, drivers: drivers}
}

// Mutator is the clone half, served at TenantKeyCloneMutatorPath.
func (t *TenantKeyDataVolumes) Mutator() admission.Handler {
	return admission.HandlerFunc(t.mutate)
}

// Validator is the restore half, served at TenantKeyRestoreValidatorPath.
func (t *TenantKeyDataVolumes) Validator() admission.Handler {
	return admission.HandlerFunc(t.validate)
}

// volumeKey is the namespace whose key a volume is under, "" for none.
type volumeKey string

func (k volumeKey) String() string {
	if k == "" {
		return "no tenant key"
	}
	return "the key of namespace " + string(k)
}

func (t *TenantKeyDataVolumes) keyOf(namespace string, sc *storagev1.StorageClass) volumeKey {
	if sc != nil && driver.Claiming(t.drivers, sc) != nil {
		return volumeKey(namespace)
	}
	return ""
}

// crossing is a copy from under one key to under another.
type crossing struct {
	kind              string // "pvc" or "snapshot"
	source            string
	sourceKey         volumeKey
	targetKey         volumeKey
	targetClass       string
	sourceClassOfSnap string
}

func (t *TenantKeyDataVolumes) mutate(ctx context.Context, req admission.Request) admission.Response {
	dv, c, err := t.inspect(ctx, req)
	if err != nil {
		return admission.Allowed("").WithWarnings(fmt.Sprintf("tenant key of the clone was not checked: %v", err))
	}
	if c == nil || c.kind != "pvc" || dv.GetAnnotations()[cloneTypeAnnotation] == cloneTypeCopy {
		return admission.Allowed("")
	}
	ann := dv.GetAnnotations()
	if ann == nil {
		ann = map[string]string{}
	}
	ann[cloneTypeAnnotation] = cloneTypeCopy
	dv.SetAnnotations(ann)
	raw, err := json.Marshal(dv.Object)
	if err != nil {
		return admission.Errored(http.StatusInternalServerError, err)
	}
	return admission.PatchResponseFromRaw(req.Object.Raw, raw)
}

func (t *TenantKeyDataVolumes) validate(ctx context.Context, req admission.Request) admission.Response {
	_, c, err := t.inspect(ctx, req)
	if err != nil {
		return admission.Allowed("").WithWarnings(fmt.Sprintf("tenant key of the restore was not checked: %v", err))
	}
	if c == nil || c.kind != "snapshot" {
		return admission.Allowed("")
	}
	return admission.Denied(fmt.Sprintf(
		"DataVolume %s/%s would restore %s, which is under %s, into StorageClass %s under %s. "+
			"Across keys CDI first restores a snapshot into a temporary volume of a class it picks itself, which need not be under either key. "+
			"Restore it into a DataVolume of StorageClass %s in namespace %s instead, then clone that DataVolume into StorageClass %s: a clone across keys is copied with each side opened with its own key",
		req.Namespace, dvName(req), c.source, c.sourceKey, c.targetClass, c.targetKey, c.sourceClassOfSnap, c.sourceKey.namespaceOr(req.Namespace), c.targetClass))
}

func (k volumeKey) namespaceOr(fallback string) string {
	if k == "" {
		return fallback
	}
	return string(k)
}

func dvName(req admission.Request) string {
	if req.Name != "" {
		return req.Name
	}
	obj := &unstructured.Unstructured{}
	if err := obj.UnmarshalJSON(req.Object.Raw); err == nil {
		if n := obj.GetName(); n != "" {
			return n
		}
		return obj.GetGenerateName()
	}
	return ""
}

// inspect decodes the DataVolume and finds whether it copies across keys.
// The crossing is nil when it does not, or when it has no claim or snapshot
// for a source.
func (t *TenantKeyDataVolumes) inspect(ctx context.Context, req admission.Request) (*unstructured.Unstructured, *crossing, error) {
	dv := &unstructured.Unstructured{}
	if err := dv.UnmarshalJSON(req.Object.Raw); err != nil {
		return nil, nil, err
	}
	kind, srcNS, srcName, err := t.source(ctx, req.Namespace, dv)
	if err != nil || kind == "" {
		return dv, nil, err
	}
	var className *string
	for _, field := range []string{"storage", "pvc"} {
		if n, ok, _ := unstructured.NestedString(dv.Object, "spec", field, "storageClassName"); ok {
			className = &n
			break
		}
	}
	target, err := t.claimClass(ctx, className)
	if err != nil {
		return dv, nil, err
	}
	var claimNS, claimName, what string
	switch kind {
	case "pvc":
		claimNS, claimName, what = srcNS, srcName, "PersistentVolumeClaim "+srcNS+"/"+srcName
	case "snapshot":
		snap := &unstructured.Unstructured{}
		snap.SetGroupVersionKind(gvkVolumeSnapshot)
		if err := t.reader.Get(ctx, types.NamespacedName{Namespace: srcNS, Name: srcName}, snap); err != nil {
			return dv, nil, client.IgnoreNotFound(err)
		}
		// Once the claim a snapshot was taken of is gone, which key it is
		// under is not known here; blockstor-csi still refuses a restore
		// of a tenant-key snapshot into another namespace or a plain class.
		claimName, _, _ = unstructured.NestedString(snap.Object, "spec", "source", "persistentVolumeClaimName")
		claimNS, what = srcNS, "VolumeSnapshot "+srcNS+"/"+srcName
	}
	if claimName == "" {
		return dv, nil, nil
	}
	srcClass, err := t.claimSourceClass(ctx, claimNS, claimName)
	if err != nil || srcClass == nil {
		return dv, nil, err
	}
	sk, tk := t.keyOf(claimNS, srcClass), t.keyOf(req.Namespace, target)
	if sk == tk {
		return dv, nil, nil
	}
	targetName := "<none>"
	if target != nil {
		targetName = target.Name
	}
	return dv, &crossing{kind: kind, source: what, sourceKey: sk, targetKey: tk, targetClass: targetName, sourceClassOfSnap: srcClass.Name}, nil
}

// source returns "pvc" or "snapshot" with where it is, following a
// sourceRef to its DataSource; "" for any other source.
func (t *TenantKeyDataVolumes) source(ctx context.Context, namespace string, dv *unstructured.Unstructured) (string, string, string, error) {
	obj, ns := dv.Object, namespace
	if kind, ok, _ := unstructured.NestedString(dv.Object, "spec", "sourceRef", "kind"); ok && kind == gvkDataSource.Kind {
		name, _, _ := unstructured.NestedString(dv.Object, "spec", "sourceRef", "name")
		if refNS, ok, _ := unstructured.NestedString(dv.Object, "spec", "sourceRef", "namespace"); ok && refNS != "" {
			ns = refNS
		}
		ds := &unstructured.Unstructured{}
		ds.SetGroupVersionKind(gvkDataSource)
		if err := t.reader.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, ds); err != nil {
			return "", "", "", client.IgnoreNotFound(err)
		}
		obj = ds.Object
	}
	for _, kind := range []string{"pvc", "snapshot"} {
		name, ok, _ := unstructured.NestedString(obj, "spec", "source", kind, "name")
		if !ok || name == "" {
			continue
		}
		srcNS := ns
		if n, ok, _ := unstructured.NestedString(obj, "spec", "source", kind, "namespace"); ok && n != "" {
			srcNS = n
		}
		return kind, srcNS, name, nil
	}
	return "", "", "", nil
}

func (t *TenantKeyDataVolumes) storageClass(ctx context.Context, name string) (*storagev1.StorageClass, error) {
	sc := &storagev1.StorageClass{}
	if err := t.reader.Get(ctx, types.NamespacedName{Name: name}, sc); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return sc, nil
}

// claimClass resolves the class of a DataVolume's claim as CDI does: the one
// it names, else the default virtualization class, else the default class.
func (t *TenantKeyDataVolumes) claimClass(ctx context.Context, name *string) (*storagev1.StorageClass, error) {
	if name != nil && *name != "" {
		return t.storageClass(ctx, *name)
	}
	classes := &storagev1.StorageClassList{}
	if err := t.reader.List(ctx, classes); err != nil {
		return nil, err
	}
	for _, a := range []string{defaultVirtClassAnnotation, defaultClassAnnotation} {
		for i := range classes.Items {
			if classes.Items[i].Annotations[a] == "true" {
				return &classes.Items[i], nil
			}
		}
	}
	return nil, nil
}

func (t *TenantKeyDataVolumes) claimSourceClass(ctx context.Context, namespace, name string) (*storagev1.StorageClass, error) {
	pvc := &corev1.PersistentVolumeClaim{}
	if err := t.reader.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, pvc); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if pvc.Spec.StorageClassName == nil || *pvc.Spec.StorageClassName == "" {
		return nil, nil
	}
	return t.storageClass(ctx, *pvc.Spec.StorageClassName)
}
