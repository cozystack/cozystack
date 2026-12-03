// SPDX-License-Identifier: Apache-2.0

// Package encryptionkey is what the Cozystack API and cozystack-controller
// share about a tenant's volume encryption key: the Secret kubelet hands to
// the CSI driver, the labels and annotations that carry its record, and the
// states the key moves through. It writes nothing itself.
//
// The key is a passphrase and a random salt in the Secret SecretName of the
// tenant's namespace. A tenant-key StorageClass names that Secret as its
// node-stage secret in the namespace of the claim, so kubelet passes it to
// the CSI node plugin on the node where the volume is attached, and the node
// plugin opens LUKS with a key derived from both. Without the Secret under
// that name nothing opens; without the salt nothing ever opens again.
package encryptionkey

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"golang.org/x/crypto/argon2"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// Name is the name of the one key a tenant has.
	Name = "default"
	// SecretName is the Secret in the tenant's namespace that holds the key
	// while it is enabled. A tenant-key StorageClass names it as the
	// node-stage secret, so it is the one name kubelet reads the key under.
	SecretName = Name + ".encryption-key"
	// DisabledSecretName holds the key while it is disabled or scheduled for
	// deletion. No StorageClass names it, so kubelet never reads it, and no
	// volume opens until the key is back under SecretName.
	DisabledSecretName = Name + ".disabled-encryption-key"
	// SecretType marks the Secret as an encryption key the API wrote.
	SecretType corev1.SecretType = "cozystack.io/encryption-key"

	// PassphraseKey holds the current passphrase.
	PassphraseKey = "passphrase"
	// RetiredKeyPrefix followed by a key ID holds an earlier passphrase,
	// kept while some volume may still open only with it.
	RetiredKeyPrefix = PassphraseKey + "."
	// SaltKey holds the random salt the keyslot key is derived with
	// together with the passphrase. It is written once, when the key is
	// first set, and goes only with the key.
	SaltKey = "salt"
	// KeyIDKey holds the ID of the current version, so the node plugin can
	// record on a volume which version its header holds.
	KeyIDKey = "key-id"

	// KeyLabel marks a Secret the API wrote as an encryption key, so the
	// controller watches these Secrets by label and nothing else.
	KeyLabel = "encryption.cozystack.io/key"
	// KeyIDAnnotation is the public ID of the current key version.
	KeyIDAnnotation = "encryption.cozystack.io/key-id"
	// RetiredKeyIDsAnnotation lists, comma-separated, the IDs of the earlier
	// versions still in the Secret.
	RetiredKeyIDsAnnotation = "encryption.cozystack.io/retired-key-ids"
	// SetAtAnnotation holds when the current passphrase was set, RFC 3339.
	SetAtAnnotation = "encryption.cozystack.io/set-at"
	// SetByAnnotation holds who set it.
	SetByAnnotation = "encryption.cozystack.io/set-by"
	// VolumesAnnotation is the number of volumes the key encrypts on every
	// enabled backend together, as cozystack-controller last counted them.
	// Absent means the count is unknown.
	VolumesAnnotation = "encryption.cozystack.io/volumes"
	// VolumesByDriverAnnotation is the same count per storage driver, as a
	// JSON object of driver name to count.
	VolumesByDriverAnnotation = "encryption.cozystack.io/volumes-by-driver"
	// DeletionAtAnnotation is when a key scheduled for deletion is
	// destroyed, RFC 3339.
	DeletionAtAnnotation = "encryption.cozystack.io/deletion-at"
	// MovedFromAnnotation names the UID of the Secret this one was copied
	// from when the key moved between SecretName and DisabledSecretName.
	// While both exist, it tells the copy from the original, so whoever
	// sees both deletes the original.
	MovedFromAnnotation = "encryption.cozystack.io/moved-from"
	// VerifierSaltAnnotation and VerifiersAnnotation let the API recognise a
	// passphrase it already holds without reading one back: each version's
	// verifier is Argon2id of its passphrase under the verifier salt. The
	// verifier salt is not the key's salt, so a verifier says nothing about
	// the keyslot key.
	VerifierSaltAnnotation = "encryption.cozystack.io/verifier-salt"
	VerifiersAnnotation    = "encryption.cozystack.io/verifiers"

	// MinPassphraseLength and MaxPassphraseLength bound a passphrase, in
	// bytes. The lower bound only stops the obviously guessable: an attacker
	// holding a LUKS header and the salt guesses offline at one Argon2id per
	// try.
	MinPassphraseLength = 12
	MaxPassphraseLength = 1024
	// MaxRetiredKeys bounds the earlier versions a Secret holds, whatever
	// the drivers allow, so a Secret cannot grow without bound while no
	// volume is staged again.
	MaxRetiredKeys = 3
	// SaltSize is the size of the key's salt, in bytes.
	SaltSize = 32

	// DeletionGrace is the least time between a delete and the key's
	// destruction. The key is withheld from every volume meanwhile, so the
	// tenant sees what breaks and can still cancel.
	DeletionGrace = 7 * 24 * time.Hour
	// MaxDeletionGrace is the longest a delete can ask to wait.
	MaxDeletionGrace = 30 * 24 * time.Hour
)

// State is where a key stands.
type State string

const (
	// Enabled: the key is under SecretName and volumes open with it.
	Enabled State = "Enabled"
	// Disabled: the key is under DisabledSecretName; nothing opens until it
	// is enabled again. Volumes already open stay open until unstaged.
	Disabled State = "Disabled"
	// PendingDeletion: disabled, and destroyed at the deletion time unless
	// the deletion is cancelled first.
	PendingDeletion State = "PendingDeletion"
)

const (
	keyIDSize        = 8
	verifierSaltSize = 16
	verifierSize     = 16
	argonTime        = 3
	argonMemoryKiB   = 64 * 1024
	argonParallelism = 4
)

// ErrPassphraseLength is a passphrase outside the accepted length.
var ErrPassphraseLength = fmt.Errorf("the passphrase must be %d to %d bytes long", MinPassphraseLength, MaxPassphraseLength)

// ValidatePassphrase refuses a passphrase too short to resist an offline
// guess for long, or longer than any driver takes.
func ValidatePassphrase(p []byte) error {
	if len(p) < MinPassphraseLength || len(p) > MaxPassphraseLength {
		return ErrPassphraseLength
	}
	return nil
}

// NewKeyID is a fresh public ID for a key version. It is random, so nothing
// a tenant sees is derived from a passphrase.
func NewKeyID() (string, error) {
	b := make([]byte, keyIDSize)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// NewSalt is a fresh salt for a key set for the first time: SaltSize
// random bytes, base64-encoded. It has to be text because kubelet passes the
// Secret to the CSI node plugin as a protobuf map<string, string>, which
// refuses a value that is not valid UTF-8, so a raw binary salt never reaches
// the driver. The driver derives the key from the bytes of the value as
// they are, so the encoding is not part of the key format.
func NewSalt() ([]byte, error) {
	b := make([]byte, SaltSize)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	return []byte(base64.RawStdEncoding.EncodeToString(b)), nil
}

// NewVerifierSalt is a fresh salt for the verifiers of a new key, encoded as
// VerifierSaltAnnotation holds it.
func NewVerifierSalt() (string, error) {
	b := make([]byte, verifierSaltSize)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawStdEncoding.EncodeToString(b), nil
}

// Verifier is the verifier of passphrase under salt, as VerifierSaltAnnotation
// holds it. It costs one Argon2id derivation with 64 MiB of memory.
func Verifier(salt string, passphrase []byte) (string, error) {
	raw, err := base64.RawStdEncoding.DecodeString(salt)
	if err != nil || len(raw) == 0 {
		return "", errors.New("the verifier salt is unreadable")
	}
	v := argon2.IDKey(passphrase, raw, argonTime, argonMemoryKiB, argonParallelism, verifierSize)
	return base64.RawStdEncoding.EncodeToString(v), nil
}

// ParseVerifiers reads VerifiersAnnotation: comma-separated "<keyID>=<verifier>".
func ParseVerifiers(s string) map[string]string {
	out := map[string]string{}
	for _, pair := range strings.Split(s, ",") {
		id, v, ok := strings.Cut(strings.TrimSpace(pair), "=")
		if ok && id != "" && v != "" {
			out[id] = v
		}
	}
	return out
}

// FormatVerifiers is the inverse of ParseVerifiers, keeping only ids.
func FormatVerifiers(verifiers map[string]string, ids []string) string {
	var parts []string
	for _, id := range ids {
		if v, ok := verifiers[id]; ok {
			parts = append(parts, id+"="+v)
		}
	}
	return strings.Join(parts, ",")
}

// MatchVerifier returns the ID whose verifier equals v, or "".
func MatchVerifier(verifiers map[string]string, v string) string {
	for _, id := range slices.Sorted(maps.Keys(verifiers)) {
		if subtle.ConstantTimeCompare([]byte(verifiers[id]), []byte(v)) == 1 {
			return id
		}
	}
	return ""
}

// ParseKeyIDs reads a comma-separated list of key IDs, as the retired-key
// annotation carries it.
func ParseKeyIDs(s string) []string {
	var ids []string
	for _, id := range strings.Split(s, ",") {
		if id = strings.TrimSpace(id); id != "" && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids
}

// FormatKeyIDs is the inverse of ParseKeyIDs.
func FormatKeyIDs(ids []string) string {
	return strings.Join(ids, ",")
}

// IsKeySecret tells a Secret the API wrote for the key from any other Secret
// of one of its names.
func IsKeySecret(name string, labels map[string]string) bool {
	return (name == SecretName || name == DisabledSecretName) && labels[KeyLabel] == "true"
}

// StateOf is the state recorded on the key's Secret named name.
func StateOf(name string, annotations map[string]string) State {
	if name == SecretName {
		return Enabled
	}
	if annotations[DeletionAtAnnotation] != "" {
		return PendingDeletion
	}
	return Disabled
}

// DeletionAt is when a key scheduled for deletion is destroyed.
func DeletionAt(annotations map[string]string) (time.Time, bool) {
	at, err := time.Parse(time.RFC3339, annotations[DeletionAtAnnotation])
	return at, err == nil
}

// Settle picks the record of a key from the metadata of the Secrets under its
// two names, either of which may be nil, and returns the one a crashed move
// left behind, which the caller deletes. A move copies the key to the other
// name and then deletes the original; the copy names the original in
// MovedFromAnnotation, so when both exist the copy is the record. ok is false
// when both exist and neither names the other: someone else wrote one of
// them, and only a platform administrator can tell which holds the key.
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
