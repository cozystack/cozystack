// SPDX-License-Identifier: Apache-2.0

package driver

import (
	"context"
	"fmt"
	"slices"
	"strings"

	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/cozystack/cozystack/pkg/encryptionkey"
)

const (
	// BlockstorCSIName is the blockstor-csi driver: a fork of linstor-csi
	// whose node plugin opens LUKS above DRBD, or above the storage device
	// in a class without DRBD, with the KEK the key Secret kubelet passes
	// from the claim's namespace holds or names. blockstor itself sees plain
	// resources and never a tenant key.
	BlockstorCSIName = "blockstor-csi"
	// BlockstorCSIProvisioner is the provisioner name the fork keeps, so
	// existing classes and volumes move over unchanged.
	BlockstorCSIProvisioner = "linstor.csi.linbit.com"

	// BlockstorEncryptionParam is the StorageClass parameter the
	// administrator writes, BlockstorTenantKey or BlockstorRawCiphertext.
	// It is outside linstor-csi's parameter namespace on purpose: piraeus
	// validates linstor.csi.linbit.com/encryption as a boolean.
	BlockstorEncryptionParam = "blockstor.cozystack.io/encryption"
	BlockstorTenantKey       = encryptionkey.ModeTenantKey
	// BlockstorRawCiphertext is a class for block copies of tenant-key
	// volumes staged without opening LUKS, which Velero's backup copies are
	// mapped to; it is valid and not a tenant-key class.
	BlockstorRawCiphertext = encryptionkey.ModeRawCiphertext

	blockstorParamPrefix    = "linstor.csi.linbit.com/"
	blockstorOwnParamPrefix = "blockstor.cozystack.io/"
	blockstorLayerList      = "layerlist"
	nodeStageSecretName     = "csi.storage.k8s.io/node-stage-secret-name"
	nodeStageSecretNS       = "csi.storage.k8s.io/node-stage-secret-namespace"
	pvcNamespaceTemplate    = "${pvc.namespace}"
	blockstorLUKSLayer      = "luks"
	blockstorAPIGroup       = "blockstor.org"
	blockstorAPIVersion     = "v1alpha1"
)

// The properties blockstor-csi writes on a resource definition, opaque to
// blockstor (docs/tenant-key-encryption.md in cozystack/blockstor-csi). Their
// names avoid "encrypt", which blockstor's REST API redacts. A snapshot
// carries the definition's properties as they were when it was taken, and a
// clone inherits its source's.
const (
	// BlockstorModeProp is BlockstorTenantKey or BlockstorRawCiphertext.
	BlockstorModeProp = "Aux/tenant-key.cozystack.io/mode"
	// BlockstorOwnerProp is the namespace whose key the volume is under.
	BlockstorOwnerProp = "Aux/tenant-key.cozystack.io/owner-namespace"
	// BlockstorKEKIDProp is the KEK ID the volume's keyslot opens with. The
	// node plugin records it on the first stage, which formats an empty
	// volume or reads the header restored ciphertext carries; until then
	// it is BlockstorUnset.
	BlockstorKEKIDProp = "Aux/tenant-key.cozystack.io/kek-id"
	// BlockstorPhaseProp is the volume's LUKS phase (luks.Phase).
	BlockstorPhaseProp = "Aux/tenant-key.cozystack.io/phase"

	// BlockstorUnset is the value blockstor-csi writes for a property that
	// has none (propUnset): it writes every property, so that a clone
	// inherits each one.
	BlockstorUnset = "-"
	// In these phases the volume was never handed out, so it holds no data
	// under any key.
	blockstorPhaseNew        = "new"
	blockstorPhaseFormatting = "formatting"
)

var (
	blockstorResourceDefinitions = schema.GroupVersionKind{Group: blockstorAPIGroup, Version: blockstorAPIVersion, Kind: "ResourceDefinitionList"}
	blockstorSnapshots           = schema.GroupVersionKind{Group: blockstorAPIGroup, Version: blockstorAPIVersion, Kind: "SnapshotList"}
)

// BlockstorCSI is the blockstor-csi driver.
type BlockstorCSI struct {
	// Reader lists blockstor's resource definitions and snapshots. It is
	// read as unstructured because this module does not depend on blockstor.
	Reader client.Reader
}

func (*BlockstorCSI) Name() string           { return BlockstorCSIName }
func (*BlockstorCSI) Provisioners() []string { return []string{BlockstorCSIProvisioner} }

// mode reads the class's tenant-key option as blockstor-csi parses it
// (pkg/volume/parameter.go): BlockstorTenantKey, BlockstorRawCiphertext or
// "" for none. A class blockstor-csi would refuse, with another key under
// blockstor.cozystack.io/ or another value, has no mode, and the reason says
// why.
func (*BlockstorCSI) mode(sc *storagev1.StorageClass) (string, string) {
	if sc == nil || sc.Provisioner != BlockstorCSIProvisioner {
		return "", ""
	}
	var keys []string
	for k := range sc.Parameters {
		if strings.HasPrefix(k, blockstorOwnParamPrefix) && k != BlockstorEncryptionParam {
			keys = append(keys, k)
		}
	}
	if len(keys) > 0 {
		slices.Sort(keys)
		return "", fmt.Sprintf("blockstor-csi refuses the class: unknown parameter %s; %s is the only one", strings.Join(keys, ", "), BlockstorEncryptionParam)
	}
	v, ok := sc.Parameters[BlockstorEncryptionParam]
	switch {
	case !ok:
		return "", ""
	case v == BlockstorTenantKey, v == BlockstorRawCiphertext:
		return v, ""
	}
	return "", fmt.Sprintf("blockstor-csi refuses the class: parameter %s is %q; the options are %q and %q", BlockstorEncryptionParam, v, BlockstorTenantKey, BlockstorRawCiphertext)
}

// ClaimsClass claims a class of the driver's provisioner that asks for
// encryption tenant-key, names the key's Secret as its node-stage secret in
// the claim's own namespace, and keeps LUKS out of the layer list. A fixed
// Secret namespace would put every tenant on the class under one Secret, and
// a LUKS layer would encrypt twice under the cluster master key. A class
// without DRBD (layer list "storage") is claimed like any other: the node
// plugin opens LUKS above the storage device. A class blockstor-csi itself
// refuses is not claimed either, with the reason, whatever mode it asks for.
func (d *BlockstorCSI) ClaimsClass(sc *storagev1.StorageClass) (bool, string) {
	mode, reason := d.mode(sc)
	if mode != BlockstorTenantKey {
		return false, reason
	}
	if got := sc.Parameters[nodeStageSecretName]; got != encryptionkey.SecretName {
		return false, fmt.Sprintf("parameter %s is %q, want %q", nodeStageSecretName, got, encryptionkey.SecretName)
	}
	if got := sc.Parameters[nodeStageSecretNS]; got != pvcNamespaceTemplate {
		return false, fmt.Sprintf("parameter %s is %q, want %q, so each claim takes the key of its own namespace", nodeStageSecretNS, got, pvcNamespaceTemplate)
	}
	for k, v := range sc.Parameters {
		if strings.EqualFold(strings.TrimPrefix(k, blockstorParamPrefix), blockstorLayerList) &&
			slices.Contains(strings.Fields(strings.ToLower(v)), blockstorLUKSLayer) {
			return false, fmt.Sprintf("layer list %q holds luks; the node plugin encrypts above the volume, so the list must not", v)
		}
	}
	return true, ""
}

// RawCiphertextClass reports a class that asks for encryption
// raw-ciphertext and that blockstor-csi accepts.
func (d *BlockstorCSI) RawCiphertextClass(sc *storagev1.StorageClass) bool {
	mode, _ := d.mode(sc)
	return mode == BlockstorRawCiphertext
}

// kekRecord is the key a volume or snapshot is recorded under: the KEK ID,
// or none, and if none, whether it may still hold data under a key.
type kekRecord struct {
	id         string
	unrecorded bool
}

// blockstorKEK reads the key properties record. Without a KEK ID, a volume
// in phase new or formatting holds no data, and one in any other phase,
// restored ciphertext above all, may hold data under a key nobody recorded.
func blockstorKEK(obj map[string]any) kekRecord {
	if id := prop(obj, BlockstorKEKIDProp); id != "" && id != BlockstorUnset {
		return kekRecord{id: id}
	}
	switch prop(obj, BlockstorPhaseProp) {
	case blockstorPhaseNew, blockstorPhaseFormatting:
		return kekRecord{}
	}
	return kekRecord{unrecorded: true}
}

func (u *Usage) add(r kekRecord) {
	switch {
	case r.id != "":
		u.KEKIDs[r.id]++
	case r.unrecorded:
		u.Unrecorded++
	}
}

// Usage counts the tenant-key resource definitions recorded as owned by
// namespace and their snapshots, and the keys they record. A snapshot
// carries the properties of its definition as they were when it was taken,
// so one recording no KEK ID is read by its own phase: one taken before the
// first stage holds no data, whatever key its definition has since. Only a
// snapshot without the properties takes its definition's.
func (d *BlockstorCSI) Usage(ctx context.Context, namespace string) (Usage, error) {
	if d.Reader == nil {
		return Usage{}, fmt.Errorf("%s: no reader to count volumes with", BlockstorCSIName)
	}
	rds := &unstructured.UnstructuredList{}
	rds.SetGroupVersionKind(blockstorResourceDefinitions)
	if err := d.Reader.List(ctx, rds); err != nil {
		if meta.IsNoMatchError(err) {
			return Usage{}, fmt.Errorf("%s: blockstor resource definitions are not served: %w", BlockstorCSIName, err)
		}
		return Usage{}, err
	}
	u := Usage{KEKIDs: map[string]int{}}
	keys := map[string]kekRecord{}
	for i := range rds.Items {
		rd := rds.Items[i].Object
		if prop(rd, BlockstorOwnerProp) != namespace || prop(rd, BlockstorModeProp) != BlockstorTenantKey {
			continue
		}
		u.Volumes++
		r := blockstorKEK(rd)
		keys[rds.Items[i].GetName()] = r
		u.add(r)
	}
	if len(keys) == 0 {
		return u, nil
	}
	snaps := &unstructured.UnstructuredList{}
	snaps.SetGroupVersionKind(blockstorSnapshots)
	if err := d.Reader.List(ctx, snaps); err != nil {
		return Usage{}, err
	}
	for i := range snaps.Items {
		parent, _, _ := unstructured.NestedString(snaps.Items[i].Object, "spec", "resourceDefinitionName")
		r, ok := keys[parent]
		if !ok {
			continue
		}
		u.Snapshots++
		if prop(snaps.Items[i].Object, BlockstorKEKIDProp) != "" {
			r = blockstorKEK(snaps.Items[i].Object)
		}
		u.add(r)
	}
	return u, nil
}

// prop reads a property blockstor keeps in spec.props or, for keys it has
// not typed, spec.extraProps.
func prop(obj map[string]any, key string) string {
	for _, field := range []string{"props", "extraProps"} {
		if v, ok, _ := unstructured.NestedString(obj, "spec", field, key); ok && v != "" {
			return v
		}
	}
	return ""
}
