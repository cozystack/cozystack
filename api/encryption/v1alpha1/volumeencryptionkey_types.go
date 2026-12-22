/*
Copyright 2026 The Cozystack Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// VolumeEncryptionKeyStatus is what the key controller reports about the
// key-encryption key (KEK) the volumes of a tenant namespace are opened with.
// It holds no key material: IDs, counts, PVC names and conditions.
type VolumeEncryptionKeyStatus struct {
	// Mode is the mode the volume-encryption ConfigMap asks for:
	// platform or external.
	// +optional
	Mode string `json:"mode,omitempty"`
	// KEKID is the public ID of the platform key, while it exists.
	// +optional
	KEKID string `json:"kekId,omitempty"`
	// KeyGeneration is the generation of the platform key, while it exists.
	// +optional
	KeyGeneration int `json:"keyGeneration,omitempty"`
	// Volumes counts the tenant-key volumes the storage backend records
	// under the keys of the namespace, of any generation.
	// +optional
	Volumes int `json:"volumes"`
	// Snapshots counts their snapshots.
	// +optional
	Snapshots int `json:"snapshots"`
	// OpenVolumes are the PVCs whose tenant-key volume is attached to a
	// node. They stay open after a lock until their pod stops, and a
	// destroy waits for them.
	// +optional
	// +listType=set
	OpenVolumes []string `json:"openVolumes,omitempty"`
	// DeletionAt is when a destroyed key is deleted, once no volume under
	// it is open.
	// +optional
	DeletionAt *metav1.Time `json:"deletionAt,omitempty"`
	// Conditions hold the EncryptionKey condition. Its reasons are stable:
	// KeyActive, External, KeyLocked, DestroyPending, VolumesOpen,
	// KeyDestroyed, NewKeyBlocked, ModeChangeBlocked, StateNotSupported,
	// KeyMissing and KmsAccessDenied.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// VolumeEncryptionKey is the status of the key-encryption key of a tenant
// namespace, named default. It has no spec: only the key controller writes
// it, and it is rebuilt from the storage backend's records when lost.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced
// +kubebuilder:printcolumn:name="Mode",type=string,JSONPath=`.status.mode`
// +kubebuilder:printcolumn:name="Reason",type=string,JSONPath=`.status.conditions[?(@.type=="EncryptionKey")].reason`
// +kubebuilder:printcolumn:name="Volumes",type=integer,JSONPath=`.status.volumes`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type VolumeEncryptionKey struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +optional
	Status VolumeEncryptionKeyStatus `json:"status,omitempty"`
}

// VolumeEncryptionKeyList is a list of VolumeEncryptionKeys.
// +kubebuilder:object:root=true
type VolumeEncryptionKeyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []VolumeEncryptionKey `json:"items"`
}

func init() {
	SchemeBuilder.Register(&VolumeEncryptionKey{}, &VolumeEncryptionKeyList{})
}
