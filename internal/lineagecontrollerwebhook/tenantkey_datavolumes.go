package lineagecontrollerwebhook

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/cozystack/cozystack/internal/tenantkeydv"
	"github.com/cozystack/cozystack/pkg/encryptionkey/driver"
)

// The tenant-key DataVolume webhooks are served at these paths; the chart's
// webhook configurations point at them.
const (
	TenantKeyCloneMutatorPath     = "/mutate-tenant-key-clone"
	TenantKeyRestoreValidatorPath = "/validate-tenant-key-restore"
)

// cloneTypeAnnotation is CDI's per-claim clone strategy. CDI copies a
// DataVolume's annotations onto its claim once, when it creates it
// (controller-base.go:1149-1152 at v1.66.1), and the clone populator takes
// the claim's value before it asks the planner, which is where the CDI
// object's cloneStrategyOverride is read (clone-populator.go:348-350).
const (
	cloneTypeAnnotation = "cdi.kubevirt.io/cloneType"
	cloneTypeCopy       = "copy"
)

// TenantKeyDataVolumes keeps a DataVolume from copying a volume's blocks,
// LUKS header included, from under one key to under another, as
// tenantkeydv finds it.
//
// A clone of a claim across keys is turned into CDI's host-assisted copy,
// which kubelet runs with each side opened with its own key, by setting the
// DataVolume's clone type to copy. A clone under one key is left alone and
// stays a fast CSI clone. Only copy is ever written: a pre-set strategy skips
// the planner's compatibility checks, which copy does not need.
//
// A clone of a tenant-key claim into a class under no key is refused, with
// the reason TenantKeyToPlainClass in the status's details.causes: the copy
// would hold the tenant's data in plaintext, whoever asked for it.
//
// A restore of a snapshot across keys is refused too, with the reason
// SnapshotRestoreAcrossKeys. CDI's host-assisted
// restore first restores the snapshot into a temporary claim in a class it
// picks by name among those of the snapshot's driver (planner.go:843-861),
// which may be a plain class, so the message names the way that works: a
// restore under the snapshot's own key, then a clone with copy.
//
// A DataVolume whose keys cannot be compared at admission, such as one whose
// source does not exist yet, is admitted with a warning that says so.
// cozystack-controller reports on it once its source appears, and
// blockstor-csi refuses a copy across keys in any case.
type TenantKeyDataVolumes struct {
	inspector tenantkeydv.Inspector
}

// NewTenantKeyDataVolumes builds the webhooks over reader, normally the
// manager's uncached reader: a claim is read once per admission, and an
// informer on every claim of the cluster costs more than that.
func NewTenantKeyDataVolumes(reader client.Reader, drivers []driver.Driver) *TenantKeyDataVolumes {
	return &TenantKeyDataVolumes{inspector: tenantkeydv.Inspector{Reader: reader, Drivers: drivers}}
}

// Mutator is the clone half, served at TenantKeyCloneMutatorPath.
func (t *TenantKeyDataVolumes) Mutator() admission.Handler {
	return admission.HandlerFunc(t.mutate)
}

// Validator refuses a restore of a snapshot across keys and a clone of a
// tenant-key claim into a plain class, served at
// TenantKeyRestoreValidatorPath.
func (t *TenantKeyDataVolumes) Validator() admission.Handler {
	return admission.HandlerFunc(t.validate)
}

func (t *TenantKeyDataVolumes) inspect(ctx context.Context, req admission.Request) (*unstructured.Unstructured, tenantkeydv.Finding, []string) {
	dv := &unstructured.Unstructured{}
	if err := dv.UnmarshalJSON(req.Object.Raw); err != nil {
		return nil, tenantkeydv.Finding{}, []string{fmt.Sprintf("the tenant key of this DataVolume was not checked: %v", err)}
	}
	f, err := t.inspector.Inspect(ctx, req.Namespace, dv)
	switch {
	case err != nil:
		return dv, f, []string{fmt.Sprintf("the tenant key of this DataVolume was not checked: %v", err)}
	case f.Unchecked != "":
		return dv, f, []string{"the tenant key of this DataVolume was not checked: " + f.Unchecked}
	}
	return dv, f, nil
}

func (t *TenantKeyDataVolumes) mutate(ctx context.Context, req admission.Request) admission.Response {
	dv, f, warnings := t.inspect(ctx, req)
	c := f.Crossing
	if c == nil || c.Kind != tenantkeydv.SourcePVC || c.ToPlainClass() || dv.GetAnnotations()[cloneTypeAnnotation] == cloneTypeCopy {
		return admission.Allowed("").WithWarnings(warnings...)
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
	_, f, warnings := t.inspect(ctx, req)
	c := f.Crossing
	switch {
	case c.ToPlainClass():
		return denied(req, tenantkeydv.ReasonTenantKeyToPlainClass, tenantkeydv.PlainClassMessage(req.Namespace, dvName(req), c))
	case c != nil && c.Kind == tenantkeydv.SourceSnapshot:
		return denied(req, tenantkeydv.ReasonSnapshotRestoreAcrossKeys, tenantkeydv.RestoreMessage(req.Namespace, dvName(req), c))
	}
	return admission.Allowed("").WithWarnings(warnings...)
}

func denied(req admission.Request, reason, msg string) admission.Response {
	res := admission.Denied(msg)
	res.Result.Details = &metav1.StatusDetails{
		Name:   dvName(req),
		Kind:   "datavolumes",
		Causes: []metav1.StatusCause{{Type: metav1.CauseType(reason), Message: msg}},
	}
	return res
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
