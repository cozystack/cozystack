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
	// whose node plugin opens LUKS above DRBD with the key kubelet passes
	// from the claim's namespace. blockstor itself sees plain DRBD
	// resources and never a tenant key.
	BlockstorCSIName = "blockstor-csi"
	// BlockstorCSIProvisioner is the provisioner name the fork keeps, so
	// existing classes and volumes move over unchanged.
	BlockstorCSIProvisioner = "linstor.csi.linbit.com"

	// The StorageClass option the administrator writes.
	blockstorParamPrefix = "linstor.csi.linbit.com/"
	blockstorEncryption  = "encryption"
	blockstorTenantKey   = "tenant-key"
	// blockstorRawCiphertext is a class for block copies of tenant-key
	// volumes staged without opening LUKS, which Velero's backup copies are
	// mapped to; it is valid and not a tenant-key class.
	blockstorRawCiphertext = "raw-ciphertext"
	blockstorLayerList     = "layerlist"
	nodeStageSecretName    = "csi.storage.k8s.io/node-stage-secret-name"
	nodeStageSecretNS      = "csi.storage.k8s.io/node-stage-secret-namespace"
	pvcNamespaceTemplate   = "${pvc.namespace}"
	blockstorMaxRetired    = 3
	blockstorLUKSLayer     = "luks"
	blockstorAPIGroup      = "blockstor.org"
	blockstorAPIVersion    = "v1alpha1"
)

// The LINSTOR properties blockstor-csi writes on a resource definition,
// opaque to blockstor (docs/tenant-key-encryption.md in cozystack/blockstor-csi).
// The controller side records the owning namespace at CreateVolume; the node
// plugin records the phase of the LUKS state machine and the key versions the
// header holds after it formats or rotates. A snapshot carries the
// definition's properties as they were when it was taken. Every key is always
// written, "-" standing for no value, because a clone inherits its source's.
const (
	// BlockstorOwnerProp is the namespace whose key the volume is under.
	BlockstorOwnerProp = "Aux/encryption.cozystack.io/owner-namespace"
	// BlockstorPhaseProp is the node plugin's phase for the volume.
	BlockstorPhaseProp = "Aux/encryption.cozystack.io/phase"
	// BlockstorKeyVersionsProp lists, comma-separated, the key IDs the header
	// holds keyslots for; BlockstorUnknownVersion in it marks the list as
	// incomplete, as for a Secret without a key-id data key.
	BlockstorKeyVersionsProp = "Aux/encryption.cozystack.io/key-versions"
	BlockstorUnknownVersion  = "unknown"
	blockstorUnset           = "-"
)

// Phases in which a volume holds no header and will be formatted, or
// encrypted in place, under the version current at that time, so it needs
// no earlier one.
var blockstorPhasesWithoutHeader = []string{"", blockstorUnset, "new", "encrypt-pending"}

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

// Capabilities: the passphrase wraps a random LUKS2 volume key, and the node
// plugin replaces the keyslot of an earlier version at the next stage and
// records the version it holds.
func (*BlockstorCSI) Capabilities() Capabilities {
	return Capabilities{Rotation: true, MaxRetired: blockstorMaxRetired, ReportsKeyVersions: true, WrapsVolumeKey: true}
}

// ClaimsClass claims a class of the driver's provisioner that asks for
// encryption tenant-key, names the key's Secret as its node-stage secret in
// the claim's own namespace, and keeps LUKS out of the layer list. A fixed
// Secret namespace would put every tenant on the class under one Secret, and
// LUKS below DRBD would encrypt twice under the cluster master key.
func (*BlockstorCSI) ClaimsClass(sc *storagev1.StorageClass) (bool, string) {
	if sc == nil || sc.Provisioner != BlockstorCSIProvisioner {
		return false, ""
	}
	var encryption, layers string
	found := false
	for k, v := range sc.Parameters {
		switch strings.ToLower(strings.TrimPrefix(k, blockstorParamPrefix)) {
		case blockstorEncryption:
			encryption, found = v, true
		case blockstorLayerList:
			layers = v
		}
	}
	if !found {
		return false, ""
	}
	if encryption == blockstorRawCiphertext {
		return false, ""
	}
	if encryption != blockstorTenantKey {
		return false, fmt.Sprintf("parameter %sencryption is %q; the tenant-key option is %q", blockstorParamPrefix, encryption, blockstorTenantKey)
	}
	if got := sc.Parameters[nodeStageSecretName]; got != encryptionkey.SecretName {
		return false, fmt.Sprintf("parameter %s is %q, want %q", nodeStageSecretName, got, encryptionkey.SecretName)
	}
	if got := sc.Parameters[nodeStageSecretNS]; got != pvcNamespaceTemplate {
		return false, fmt.Sprintf("parameter %s is %q, want %q, so each claim takes the key of its own namespace", nodeStageSecretNS, got, pvcNamespaceTemplate)
	}
	if slices.Contains(strings.Fields(strings.ToLower(layers)), blockstorLUKSLayer) {
		return false, fmt.Sprintf("layer list %q holds luks; the node plugin encrypts above DRBD, so the list must not", layers)
	}
	return true, ""
}

// Project does nothing: the node plugin reads the key's Secret as it is, so
// no copy of the passphrase is made.
func (*BlockstorCSI) Project(context.Context, Key) error { return nil }

// Setup does nothing: blockstor-csi needs no per-cluster configuration.
func (*BlockstorCSI) Setup(context.Context) error { return nil }

// Usage counts the resource definitions recorded as under the key of
// namespace, and the snapshots of them, and collects the key versions their
// headers hold. A volume whose list holds "unknown", or that is in a phase
// with a header and lists nothing, leaves the count incomplete.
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
	u := Usage{InUse: map[string]bool{}, Complete: true}
	ours := map[string]bool{}
	for i := range rds.Items {
		rd := rds.Items[i].Object
		if prop(rd, BlockstorOwnerProp) != namespace {
			continue
		}
		u.Volumes++
		ours[rds.Items[i].GetName()] = true
		u.note(prop(rd, BlockstorPhaseProp), prop(rd, BlockstorKeyVersionsProp))
	}
	if len(ours) == 0 {
		return u, nil
	}
	snaps := &unstructured.UnstructuredList{}
	snaps.SetGroupVersionKind(blockstorSnapshots)
	if err := d.Reader.List(ctx, snaps); err != nil {
		return Usage{}, err
	}
	for i := range snaps.Items {
		s := snaps.Items[i].Object
		parent, _, _ := unstructured.NestedString(s, "spec", "resourceDefinitionName")
		if !ours[parent] {
			continue
		}
		u.Volumes++
		u.note(prop(s, BlockstorPhaseProp), prop(s, BlockstorKeyVersionsProp))
	}
	return u, nil
}

func (u *Usage) note(phase, versions string) {
	var ids []string
	for _, id := range strings.Split(versions, ",") {
		if id = strings.TrimSpace(id); id != "" && id != blockstorUnset {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		if !slices.Contains(blockstorPhasesWithoutHeader, phase) {
			u.Complete = false
		}
		return
	}
	for _, id := range ids {
		if id == BlockstorUnknownVersion {
			u.Complete = false
			continue
		}
		u.InUse[id] = true
	}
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
