// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// EncryptionKey is the record of a tenant's volume encryption key: the
// public ID of its key-encryption key, how that is wrapped, who set it and
// when, what is encrypted under it and where it stands, never a passphrase
// or a key. A tenant has one key, named "default". It is a view over the
// metadata of the key's Secret, which the Cozystack API writes and no tenant
// role can read. Its resourceVersion is the Secret's.
//
// Deleting it schedules the key's destruction: the key is disabled at once
// and destroyed once status.deletionAt has passed, after which nothing
// encrypted under it opens again. Until then the lock or unlock subresource
// cancels the deletion. Both take an EncryptionKey as the body, whose
// metadata.resourceVersion, when set, must be the current one, and answer
// with the record.
//
// A refusal carries one of the EncryptionKeyReason values in
// details.causes[].reason, which do not change between releases.
type EncryptionKey struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Status EncryptionKeyStatus `json:"status,omitempty"`
}

// EncryptionKeyState is where a key stands.
// +enum
type EncryptionKeyState string

const (
	// EncryptionKeyEnabled: volumes under the key open.
	EncryptionKeyEnabled EncryptionKeyState = "Enabled"
	// EncryptionKeyDisabled: the key is withheld from every node, so no
	// volume under it opens; volumes already open stay open until their pod
	// goes away. Nothing is destroyed.
	EncryptionKeyDisabled EncryptionKeyState = "Disabled"
	// EncryptionKeyPendingDeletion: disabled, and destroyed at deletionAt
	// unless locked or unlocked first.
	EncryptionKeyPendingDeletion EncryptionKeyState = "PendingDeletion"
)

// EncryptionKeyWrap is what the key-encryption key is wrapped with.
// +enum
type EncryptionKeyWrap string

const (
	// EncryptionKeyWrapPassphrase: a passphrase, through Argon2id.
	EncryptionKeyWrapPassphrase EncryptionKeyWrap = "Passphrase"
	// EncryptionKeyWrapRawKey: a 32-byte raw key, through HKDF-SHA256.
	EncryptionKeyWrapRawKey EncryptionKeyWrap = "RawKey"
)

// EncryptionKeyReason is the reason the API gives in details.causes[].reason
// when it refuses a request on an encryption key. The values are stable, so
// a console or an integration can branch on them instead of on messages.
type EncryptionKeyReason string

const (
	// EncryptionKeyReasonKeyNotSet: lock, unlock or delete on a key that
	// was never set.
	EncryptionKeyReasonKeyNotSet EncryptionKeyReason = "KeyNotSet"
	// EncryptionKeyReasonKeyLocked: set on a disabled key; unlock it first.
	EncryptionKeyReasonKeyLocked EncryptionKeyReason = "KeyLocked"
	// EncryptionKeyReasonKeyPendingDeletion: set on a key scheduled for
	// deletion, or lock or unlock once its deletion time has passed.
	EncryptionKeyReasonKeyPendingDeletion EncryptionKeyReason = "KeyPendingDeletion"
	// EncryptionKeyReasonVolumesOpen: delete without preconditions while
	// volumes under the key are attached to a node.
	EncryptionKeyReasonVolumesOpen EncryptionKeyReason = "VolumesOpen"
	// EncryptionKeyReasonKeyInUse: delete without preconditions while the
	// key encrypts volumes, snapshots or backups, or before they are
	// counted.
	EncryptionKeyReasonKeyInUse EncryptionKeyReason = "KeyInUse"
	// EncryptionKeyReasonPreconditionFailed: the key changed since the
	// resourceVersion the request names.
	EncryptionKeyReasonPreconditionFailed EncryptionKeyReason = "PreconditionFailed"
	// EncryptionKeyReasonKmsNotImplemented: spec.kmsRef is reserved and
	// not served yet.
	EncryptionKeyReasonKmsNotImplemented EncryptionKeyReason = "KmsNotImplemented"
	// EncryptionKeyReasonNameNotDefault: set on a key named other than
	// default, the one key a tenant has.
	EncryptionKeyReasonNameNotDefault EncryptionKeyReason = "NameNotDefault"
	// EncryptionKeyReasonKeyMaterialInvalid: a passphrase or raw key out of
	// bounds, or a spec with other than one of them set.
	EncryptionKeyReasonKeyMaterialInvalid EncryptionKeyReason = "KeyMaterialInvalid"
	// EncryptionKeyReasonNoTenantKeyDriver: set on a platform where no
	// storage driver encrypts under tenant keys.
	EncryptionKeyReasonNoTenantKeyDriver EncryptionKeyReason = "NoTenantKeyDriver"
	// EncryptionKeyReasonUnmanagedSecret: a Secret at the key's name that
	// this API did not write.
	EncryptionKeyReasonUnmanagedSecret EncryptionKeyReason = "UnmanagedSecret"
)

// EncryptionKeyStatus is the key's record.
type EncryptionKeyStatus struct {
	// KEKID is the public ID of the key-encryption key every volume under
	// the key opens with. It is random, says nothing about any secret, and
	// does not change when a new passphrase or raw key is set.
	KEKID string `json:"kekID,omitempty"`
	// State is where the key stands.
	// +optional
	State EncryptionKeyState `json:"state,omitempty"`
	// Wrap is what the key-encryption key is wrapped with now.
	// +optional
	Wrap EncryptionKeyWrap `json:"wrap,omitempty"`
	// SetAt is when the current passphrase or raw key was set.
	// +optional
	SetAt metav1.Time `json:"setAt,omitempty"`
	// SetBy is the authenticated user who set it. An integration that calls
	// the API with its own ServiceAccount appears here under that account
	// and keeps its own record of whom it acted for.
	// +optional
	SetBy string `json:"setBy,omitempty"`
	// Volumes is the number of volumes encrypted under the key, as last
	// counted. Absent while unknown.
	// +optional
	Volumes *int32 `json:"volumes,omitempty"`
	// OpenVolumes is how many of them are attached to a node now, where
	// they stay open after the key is disabled until their pod goes away.
	// +optional
	OpenVolumes *int32 `json:"openVolumes,omitempty"`
	// Snapshots is the number of snapshots of volumes under the key.
	// +optional
	Snapshots *int32 `json:"snapshots,omitempty"`
	// CiphertextBackups is the number of copies still encrypted under the
	// key outside its volumes and snapshots: raw-ciphertext volumes and
	// Velero backups of the key's volumes, best effort.
	// +optional
	CiphertextBackups *int32 `json:"ciphertextBackups,omitempty"`
	// DeletionAt is when a key pending deletion is destroyed.
	// +optional
	DeletionAt *metav1.Time `json:"deletionAt,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// EncryptionKeyList is a list of EncryptionKey objects.
type EncryptionKeyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []EncryptionKey `json:"items"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// EncryptionKeyRequest is the body and the answer of the set subresource of
// an EncryptionKey, in the shape of a Kubernetes TokenRequest: a create on
// the subresource carries the new wrapping secret in spec and is answered
// with the result in status, and the request itself is not stored. No
// secret is ever returned.
//
// The first set generates the key-encryption key. A later one re-wraps the
// same key-encryption key, so volumes, snapshots and ciphertext backups made
// before it keep opening and nothing is re-encrypted.
type EncryptionKeyRequest struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   EncryptionKeyRequestSpec   `json:"spec,omitempty"`
	Status EncryptionKeyRequestStatus `json:"status,omitempty"`
}

// EncryptionKeyRequestSpec carries exactly one of passphrase, rawKey and
// kmsRef, and the caller's preconditions.
type EncryptionKeyRequestSpec struct {
	// Passphrase wraps the key-encryption key, 12 to 1024 bytes.
	// +optional
	Passphrase string `json:"passphrase,omitempty"`
	// RawKey wraps the key-encryption key: base64 of exactly 32 bytes, for
	// a caller that holds key material rather than a passphrase.
	// +optional
	RawKey string `json:"rawKey,omitempty"`
	// KMSRef is reserved for a key held in an external key management
	// service. It is refused with reason KmsNotImplemented.
	// +optional
	KMSRef *EncryptionKeyKMSReference `json:"kmsRef,omitempty"`
	// +optional
	Preconditions *EncryptionKeyRequestPreconditions `json:"preconditions,omitempty"`
}

// EncryptionKeyKMSReference is reserved for a key in an external key
// management service.
type EncryptionKeyKMSReference struct {
	// Name of the key management service, as a platform administrator
	// configures it.
	Name string `json:"name"`
}

// EncryptionKeyRequestPreconditions makes the request conditional on the
// EncryptionKey being unchanged since the caller read it.
type EncryptionKeyRequestPreconditions struct {
	// ResourceVersion is the EncryptionKey's resourceVersion the caller last
	// read.
	// +optional
	ResourceVersion string `json:"resourceVersion,omitempty"`
}

// EncryptionKeyRequestStatus is the result of a set.
type EncryptionKeyRequestStatus struct {
	// KEKID is the public ID of the key-encryption key now wrapped.
	KEKID string `json:"kekID,omitempty"`
	// SetAt is when the new wrapping took effect.
	SetAt metav1.Time `json:"setAt,omitempty"`
}
