// SPDX-License-Identifier: Apache-2.0

// Package encryptionkey is the contract around a tenant's volume encryption
// key that the key controller of the cozystack-encryption package, the
// tenant chart and the DataVolume webhooks share: the key Secret kubelet
// hands to the CSI driver, the volume-encryption ConfigMap the tenant chart
// renders, the labels, the KEK IDs and the condition reasons. It writes
// nothing itself.
//
// A tenant-key StorageClass names the Secret SecretName in the claim's
// namespace as its node-stage secret, so kubelet passes it to the CSI node
// plugin, which opens the volume's LUKS2 keyslot with the key-encryption key
// (KEK) the Secret holds or names. The node plugin tells the two sources
// apart by the data: the local source holds the KEK itself (KEKKey, base64
// of 32 random bytes), and the KMS source holds it wrapped by the tenant's
// own KMS (WrappedKEKKey and the KMS coordinates).
//
// The data keys are the form blockstor-csi's node plugin reads. They are
// kept here rather than behind pkg/encryptionkey/driver because blockstor-csi
// is the only driver; a driver that reads another form moves them there.
//
// The driver knows nothing about lock and destroy. A key is locked by moving
// its Secret to DisabledSecretName, which no class names: kubelet then finds
// no key and opens nothing.
//
// Every data value is valid UTF-8, because kubelet passes the Secret to the
// node plugin as a protobuf map of strings.
package encryptionkey

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// Name is the name of the one key a tenant has.
	Name = "default"
	// SecretName is the Secret in the tenant's namespace that holds the key
	// while it is in use; a tenant-key StorageClass names it as the
	// node-stage secret.
	SecretName = Name + ".encryption-key"
	// DisabledSecretName holds a platform key while it is locked or waiting
	// to be destroyed. No StorageClass names it, so kubelet never reads it.
	DisabledSecretName = Name + ".disabled-encryption-key"

	// KEKIDKey holds the KEK's public ID, stable for the key's life. The
	// node plugin records it on every volume.
	KEKIDKey = "kek-id"
	// KEKKey holds base64 of the 32-byte KEK, in the local source.
	KEKKey = "kek"
	// WrappedKEKKey holds the KEK wrapped by the tenant's KMS, in the KMS
	// source, which the key controller never writes.
	WrappedKEKKey = "wrapped-kek"

	// ManagedByLabel with ManagedBy marks a key Secret the key controller
	// wrote. The admission policies protect such a Secret whatever mode the
	// namespace is in later.
	ManagedByLabel = "app.kubernetes.io/managed-by"
	ManagedBy      = "cozystack-key-controller"
	// VeleroExcludeLabel keeps the key Secrets and VolumeEncryptionKey out of every
	// Velero backup: a backup never carries the key next to the ciphertext
	// it opens, and a restore never brings back a stale status.
	VeleroExcludeLabel = "velero.io/exclude-from-backup"

	// ModeLabel marks a StorageClass by what it does with tenant keys:
	// ModeTenantKey or ModeRawCiphertext. The key controller finds
	// tenant-key classes by it, and consoles mark them with it.
	ModeLabel = "encryption.cozystack.io/mode"
	// ModeTenantKey: volumes open under the key of the claim's namespace.
	ModeTenantKey = "tenant-key"
	// ModeRawCiphertext: block copies of tenant-key volumes, staged without
	// opening them, for backups that must stay ciphertext.
	ModeRawCiphertext = "raw-ciphertext"
	// RawCiphertextClassAnnotation on a tenant-key StorageClass names the
	// raw-ciphertext class its backup copies are made in. The VM backup
	// side maps the one to the other for Velero's data mover.
	RawCiphertextClassAnnotation = "encryption.cozystack.io/raw-ciphertext-class"

	// KEKSize is in bytes.
	KEKSize = 32

	// DefaultGrace is the default time between a destroy and the deletion
	// of the key; the cozystack-encryption package sets the actual one.
	DefaultGrace = 7 * 24 * time.Hour

	// ConditionType is the condition the key is reported with.
	ConditionType = "EncryptionKey"
)

// The volume-encryption ConfigMap the tenant chart renders into every tenant
// namespace, and its keys.
const (
	ConfigMapName       = "volume-encryption"
	ConfigModeKey       = "mode"
	ConfigStateKey      = "state"
	ConfigGenerationKey = "keyGeneration"
)

// Mode is who writes the key Secret.
type Mode string

const (
	// ModePlatform: the key controller writes the key and carries out the
	// state.
	ModePlatform Mode = "platform"
	// ModeExternal: someone else writes the key, and the key controller
	// never touches it.
	ModeExternal Mode = "external"
)

// State is what the Tenant asks of a platform key.
type State string

const (
	Active    State = "Active"
	Locked    State = "Locked"
	Destroyed State = "Destroyed"
)

// Settings is what the volume-encryption ConfigMap says.
type Settings struct {
	Mode          Mode
	State         State
	KeyGeneration int
}

// SettingsFromConfigMap reads the volume-encryption ConfigMap's data. A key
// the chart did not render takes the chart's default; a value it cannot
// render is an error, so nothing is done on a value this package does not
// know.
func SettingsFromConfigMap(data map[string]string) (Settings, error) {
	s := Settings{Mode: ModePlatform, State: Active, KeyGeneration: 1}
	if v, ok := data[ConfigModeKey]; ok {
		s.Mode = Mode(v)
	}
	if v, ok := data[ConfigStateKey]; ok {
		s.State = State(v)
	}
	switch s.Mode {
	case ModePlatform, ModeExternal:
	default:
		return s, fmt.Errorf("unknown %s %q", ConfigModeKey, s.Mode)
	}
	switch s.State {
	case Active, Locked, Destroyed:
	default:
		return s, fmt.Errorf("unknown %s %q", ConfigStateKey, s.State)
	}
	if v, ok := data[ConfigGenerationKey]; ok {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return s, fmt.Errorf("%s %q is not a positive integer", ConfigGenerationKey, v)
		}
		s.KeyGeneration = n
	}
	return s, nil
}

// Reason is the reason of the EncryptionKey condition. The values are
// stable, so integrators build on them.
type Reason string

const (
	ReasonKeyActive         Reason = "KeyActive"
	ReasonExternal          Reason = "External"
	ReasonKeyLocked         Reason = "KeyLocked"
	ReasonDestroyPending    Reason = "DestroyPending"
	ReasonVolumesOpen       Reason = "VolumesOpen"
	ReasonKeyDestroyed      Reason = "KeyDestroyed"
	ReasonNewKeyBlocked     Reason = "NewKeyBlocked"
	ReasonModeChangeBlocked Reason = "ModeChangeBlocked"
	ReasonStateNotSupported Reason = "StateNotSupported"
	ReasonKeyMissing        Reason = "KeyMissing"
	ReasonKmsAccessDenied   Reason = "KmsAccessDenied"
)

// Ready tells whether volumes open under the key in a condition with reason r.
func (r Reason) Ready() bool { return r == ReasonKeyActive || r == ReasonExternal }

// kekIDPrefix starts every KEK ID the key controller mints, followed by the
// key generation and a dash, so a recorded ID tells its generation and that
// the controller minted it.
const kekIDPrefix = "g"

// NewKEKID is a fresh public ID for a KEK of generation. Apart from the
// generation it is random, so nothing anyone sees is derived from the key.
func NewKEKID(generation int) (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return fmt.Sprintf("%s%d-%s", kekIDPrefix, generation, hex.EncodeToString(b)), nil
}

// GenerationOf is the generation of a KEK ID the key controller minted;
// ok is false for any other ID, such as one an external writer chose.
func GenerationOf(kekID string) (generation int, ok bool) {
	g, rest, found := strings.Cut(strings.TrimPrefix(kekID, kekIDPrefix), "-")
	if !strings.HasPrefix(kekID, kekIDPrefix) || !found || rest == "" {
		return 0, false
	}
	n, err := strconv.Atoi(g)
	if err != nil || n < 1 || strconv.Itoa(n) != g {
		return 0, false
	}
	return n, true
}

// NewSecret is a fresh local-source key Secret of generation for namespace:
// a random KEK and its ID, marked as the key controller's and kept out of
// Velero backups.
func NewSecret(namespace string, generation int) (*corev1.Secret, error) {
	kekID, err := NewKEKID(generation)
	if err != nil {
		return nil, err
	}
	kek := make([]byte, KEKSize)
	if _, err := rand.Read(kek); err != nil {
		return nil, err
	}
	data := map[string][]byte{
		KEKIDKey: []byte(kekID),
		KEKKey:   []byte(base64.StdEncoding.EncodeToString(kek)),
	}
	clear(kek)
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      SecretName,
			Namespace: namespace,
			Labels:    Labels(),
		},
		Type: corev1.SecretTypeOpaque,
		Data: data,
	}, nil
}

// Labels are the labels of a key Secret the key controller wrote.
func Labels() map[string]string {
	return map[string]string{ManagedByLabel: ManagedBy, VeleroExcludeLabel: "true"}
}

// Ours tells a key Secret the key controller wrote from any other Secret.
func Ours(labels map[string]string) bool {
	return labels[ManagedByLabel] == ManagedBy
}
