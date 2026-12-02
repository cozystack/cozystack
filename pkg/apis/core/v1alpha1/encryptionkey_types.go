// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// EncryptionKey is the record of a tenant's volume encryption key: which
// version is current, who set it and when, how many volumes it encrypts and
// where it stands, never the passphrase. A tenant has one key, named
// "default". It is a view over the metadata of the key's Secret, which the
// Cozystack API writes and no tenant role can read. Its resourceVersion is
// the Secret's.
//
// Deleting it schedules the key's destruction: the key is disabled at once
// and destroyed, with its salt, once status.deletionAt has passed, after
// which the volumes it encrypts never open again. Until then the lock or
// unlock subresource cancels the deletion. Both take an EncryptionKey as the
// body, whose metadata.resourceVersion, when set, must be the current one,
// and answer with the record.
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

// EncryptionKeyStatus is the key's record.
type EncryptionKeyStatus struct {
	// KeyID is the public ID of the current key version. It is random and
	// says nothing about the passphrase.
	KeyID string `json:"keyID,omitempty"`
	// State is where the key stands.
	// +optional
	State EncryptionKeyState `json:"state,omitempty"`
	// SetAt is when the current passphrase was set.
	// +optional
	SetAt metav1.Time `json:"setAt,omitempty"`
	// SetBy is who set it.
	// +optional
	SetBy string `json:"setBy,omitempty"`
	// RetiredKeyIDs are earlier versions still kept, because some volume
	// may still open only with them. They go once no volume needs them.
	// +optional
	// +listType=set
	RetiredKeyIDs []string `json:"retiredKeyIDs,omitempty"`
	// Volumes is the number of volumes and snapshots the key encrypts, as
	// last counted. Absent while unknown.
	// +optional
	Volumes *int32 `json:"volumes,omitempty"`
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
// the subresource carries the passphrase in spec and is answered with the
// result in status, and the request itself is not stored. The passphrase is
// never returned.
type EncryptionKeyRequest struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   EncryptionKeyRequestSpec   `json:"spec,omitempty"`
	Status EncryptionKeyRequestStatus `json:"status,omitempty"`
}

// EncryptionKeyRequestSpec carries the passphrase and the caller's
// preconditions.
type EncryptionKeyRequestSpec struct {
	// Passphrase becomes the current key, 12 to 1024 bytes. The previous
	// one is kept until no volume needs it.
	Passphrase string `json:"passphrase"`
	// +optional
	Preconditions *EncryptionKeyRequestPreconditions `json:"preconditions,omitempty"`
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
	// KeyID is the public ID of the version the passphrase is under.
	KeyID string `json:"keyID,omitempty"`
	// SetAt is when the passphrase took effect in the record.
	SetAt metav1.Time `json:"setAt,omitempty"`
}
