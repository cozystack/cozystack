// SPDX-License-Identifier: Apache-2.0

// Package encryptionkey is what cozystack-controller and the DataVolume
// webhooks share about a tenant's volume encryption key: the Secret kubelet
// hands to the CSI driver, the labels and annotations it carries, the
// settings a Tenant gives it, and the condition reasons it is reported with.
// It writes nothing itself.
//
// A tenant-key StorageClass names the Secret SecretName in the claim's
// namespace as its node-stage secret, so kubelet passes it to the CSI node
// plugin, which opens the volume's LUKS2 keyslot with the key-encryption key
// (KEK) the Secret holds or names. The Secret comes in two sources, told
// apart by the node plugin from its data: the local source holds the KEK
// itself (KEKKey, base64 of 32 random bytes), and the KMS source holds it
// wrapped by the tenant's own KMS (WrappedKEKKey and the KMS coordinates).
//
// In the platform mode cozystack-controller writes a local-source Secret on
// the tenant's first tenant-key claim and carries out the state the Tenant
// asks for: locked, the Secret is moved to DisabledSecretName, which nothing
// reads; destroyed, it is moved there too and deleted once DeletionGrace has
// passed and no volume under it is open. In the external mode, and for any
// Secret it did not write, the controller never creates, moves, deletes or
// reads one. Every Secret the controller writes carries VeleroExcludeLabel,
// so a namespace backup never holds the key next to the ciphertext it opens.
//
// Every data value is valid UTF-8, because kubelet passes the Secret to the
// node plugin as a protobuf map of strings.
package encryptionkey

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// Name is the name of the one key a tenant has.
	Name = "default"
	// SecretName is the Secret in the tenant's namespace that holds the key
	// while it is in use. A tenant-key StorageClass names it as the
	// node-stage secret, so it is the one name kubelet reads the key under.
	SecretName = Name + ".encryption-key"
	// DisabledSecretName holds a platform key while it is locked or
	// waiting to be destroyed. No StorageClass names it, so kubelet never
	// reads it, and no volume opens until the key is back under SecretName.
	DisabledSecretName = Name + ".disabled-encryption-key"
	// SecretType marks a Secret cozystack-controller wrote.
	SecretType corev1.SecretType = "cozystack.io/encryption-key"

	// KEKIDKey holds the KEK's public ID, stable for the key's life. The
	// node plugin records it on every volume and in its Events.
	KEKIDKey = "kek-id"
	// KEKKey holds base64 of the 32-byte KEK, in the local source.
	KEKKey = "kek"
	// WrappedKEKKey holds the KEK wrapped by the tenant's KMS, in the KMS
	// source. cozystack-controller never writes this source.
	WrappedKEKKey = "wrapped-kek"

	// KeyLabel marks a key Secret cozystack-controller wrote. A Secret at
	// either name without it was written by someone else and is never
	// touched.
	KeyLabel = "encryption.cozystack.io/key"
	// VeleroExcludeLabel keeps the key's Secret out of every Velero backup,
	// so a namespace backup never carries the key next to the ciphertext it
	// opens. cozystack-controller puts it back on its own Secrets if it is
	// removed.
	VeleroExcludeLabel = "velero.io/exclude-from-backup"
	// KEKIDAnnotation repeats the KEK's ID on a Secret cozystack-controller
	// wrote, so it is reported from metadata without reading the data.
	KEKIDAnnotation = "encryption.cozystack.io/kek-id"
	// DeletionAtAnnotation is when a destroyed key's Secret is deleted,
	// RFC 3339.
	DeletionAtAnnotation = "encryption.cozystack.io/deletion-at"
	// MovedFromAnnotation names the UID of the Secret this one was copied
	// from when the key moved between SecretName and DisabledSecretName.
	// While both exist, it tells the copy from the original, so whoever
	// sees both deletes the original.
	MovedFromAnnotation = "encryption.cozystack.io/moved-from"

	// ModeLabel marks a StorageClass by what it does with tenant keys, for
	// discovery by consoles and integrators and to find the claims a key
	// is written for: ModeTenantKey or ModeRawCiphertext. Drivers still
	// decide from the class's parameters.
	ModeLabel = "encryption.cozystack.io/mode"
	// ModeTenantKey: volumes open under the key of the claim's namespace.
	ModeTenantKey = "tenant-key"
	// ModeRawCiphertext: block copies of tenant-key volumes, staged
	// without opening them, for backups that must stay ciphertext.
	ModeRawCiphertext = "raw-ciphertext"

	// KEKSize is in bytes.
	KEKSize = 32

	// DeletionGrace is the time between a destroy and the deletion of the
	// key. The key is withheld from every volume meanwhile, so the owner
	// sees what breaks and can still cancel.
	DeletionGrace = 7 * 24 * time.Hour

	// ConditionType is the condition the key is reported with.
	ConditionType = "EncryptionKey"
)

// Mode is who writes the key Secret, as the Tenant's encryption.mode says.
type Mode string

const (
	// ModePlatform: cozystack-controller writes the key and applies the
	// Tenant's state to it.
	ModePlatform Mode = "platform"
	// ModeExternal: someone else writes the key, and cozystack-controller
	// leaves it alone.
	ModeExternal Mode = "external"
)

// State is what the Tenant's encryption.state asks of a platform key.
type State string

const (
	// Active: the key is under SecretName and volumes open with it.
	Active State = "Active"
	// Locked: the key is under DisabledSecretName; nothing opens until it
	// is active again. Volumes already open stay open until unstaged.
	Locked State = "Locked"
	// Destroyed: locked, and deleted once DeletionGrace has passed and no
	// volume under it is open, unless the state goes back to Active first.
	Destroyed State = "Destroyed"
)

// Settings is the encryption section of a Tenant's values.
type Settings struct {
	Mode  Mode  `json:"mode,omitempty"`
	State State `json:"state,omitempty"`
}

// SettingsFromValues reads the encryption section of a Tenant's values,
// with the chart's defaults for what is not set. An unknown mode or state is
// an error, so nothing is done on a value this package does not know.
func SettingsFromValues(values []byte) (Settings, error) {
	var v struct {
		Encryption Settings `json:"encryption"`
	}
	if len(values) > 0 {
		if err := json.Unmarshal(values, &v); err != nil {
			return Settings{}, fmt.Errorf("reading the Tenant's encryption values: %w", err)
		}
	}
	s := v.Encryption
	if s.Mode == "" {
		s.Mode = ModePlatform
	}
	if s.State == "" {
		s.State = Active
	}
	switch s.Mode {
	case ModePlatform, ModeExternal:
	default:
		return s, fmt.Errorf("unknown encryption.mode %q", s.Mode)
	}
	switch s.State {
	case Active, Locked, Destroyed:
	default:
		return s, fmt.Errorf("unknown encryption.state %q", s.State)
	}
	return s, nil
}

// Reason is the reason of the EncryptionKey condition. The values are
// stable, so integrators build on them.
type Reason string

const (
	// ReasonKeyActive: the platform key is in place. Status True.
	ReasonKeyActive Reason = "KeyActive"
	// ReasonExternal: the key Secret was written by someone else, and the
	// controller never touches it. Status True.
	ReasonExternal Reason = "External"
	// ReasonKeyLocked: state Locked; the Secret is moved aside.
	ReasonKeyLocked Reason = "KeyLocked"
	// ReasonDestroyPending: state Destroyed within the grace period; the
	// message carries the deletion time.
	ReasonDestroyPending Reason = "DestroyPending"
	// ReasonVolumesOpen: the grace period is over and the controller waits
	// for the volumes under the key to close.
	ReasonVolumesOpen Reason = "VolumesOpen"
	// ReasonKeyDestroyed: the Secret is deleted.
	ReasonKeyDestroyed Reason = "KeyDestroyed"
	// ReasonKeyMissing: no key yet, because no tenant-key volume exists so
	// far, or the external mode without a Secret.
	ReasonKeyMissing Reason = "KeyMissing"
)

// Ready tells whether volumes open under the key in a condition with reason r.
func (r Reason) Ready() bool { return r == ReasonKeyActive || r == ReasonExternal }

func random(n int) ([]byte, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	return b, nil
}

// NewKEKID is a fresh public ID for a KEK. It is random, so nothing anyone
// sees is derived from the key.
func NewKEKID() (string, error) {
	b, err := random(8)
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// NewSecret is a fresh local-source key Secret for namespace: a random KEK
// and its ID, labelled as written by cozystack-controller and kept out of
// Velero backups.
func NewSecret(namespace string) (*corev1.Secret, error) {
	kekID, err := NewKEKID()
	if err != nil {
		return nil, err
	}
	kek, err := random(KEKSize)
	if err != nil {
		return nil, err
	}
	data := map[string][]byte{
		KEKIDKey: []byte(kekID),
		KEKKey:   []byte(base64.StdEncoding.EncodeToString(kek)),
	}
	clear(kek)
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:        SecretName,
			Namespace:   namespace,
			Labels:      Labels(),
			Annotations: map[string]string{KEKIDAnnotation: kekID},
		},
		Type: SecretType,
		Data: data,
	}, nil
}

// Labels are the labels of a key Secret cozystack-controller wrote.
func Labels() map[string]string {
	return map[string]string{KeyLabel: "true", VeleroExcludeLabel: "true"}
}

// Ours tells a key Secret cozystack-controller wrote from any other Secret
// at one of the key's names.
func Ours(name string, labels map[string]string) bool {
	return (name == SecretName || name == DisabledSecretName) && labels[KeyLabel] == "true"
}

// DeletionAt is when a destroyed key's Secret is deleted.
func DeletionAt(annotations map[string]string) (time.Time, bool) {
	at, err := time.Parse(time.RFC3339, annotations[DeletionAtAnnotation])
	return at, err == nil
}

// Settle picks the record of a platform key from the metadata of the
// Secrets under its two names, either of which may be nil, and returns the
// one a crashed move left behind, which the caller deletes. A move copies
// the key to the other name and then deletes the original; the copy names
// the original in MovedFromAnnotation, so when both exist the copy is the
// record. ok is false when both exist and neither names the other: only a
// platform administrator can tell which holds the key.
func Settle(enabled, disabled *metav1.PartialObjectMetadata) (record, stale *metav1.PartialObjectMetadata, ok bool) {
	switch {
	case enabled == nil:
		return disabled, nil, true
	case disabled == nil:
		return enabled, nil, true
	case enabled.UID != "" && disabled.Annotations[MovedFromAnnotation] == string(enabled.UID):
		return disabled, enabled, true
	case disabled.UID != "" && enabled.Annotations[MovedFromAnnotation] == string(disabled.UID):
		return enabled, disabled, true
	}
	return enabled, nil, false
}
