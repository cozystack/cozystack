// SPDX-License-Identifier: Apache-2.0
// Package v1alpha1 defines strategy.backups.cozystack.io API types.
//
// Group: strategy.backups.cozystack.io
// Version: v1alpha1
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(GroupVersion,
			&Snapshot{},
			&SnapshotList{},
		)
		return nil
	})
}

const (
	SnapshotStrategyKind = "Snapshot"
)

// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster

// Snapshot defines a strategy that keeps a point-in-time copy of a VMDisk or
// a VMInstance next to the volume, in the same storage: a CSI VolumeSnapshot
// of a VMDisk, a KubeVirt VirtualMachineSnapshot of a VMInstance. Nothing
// leaves the storage system, so a snapshot is not a backup: it is lost with
// the storage it lives on.
type Snapshot struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec SnapshotSpec `json:"spec,omitempty"`
}

// +kubebuilder:object:root=true

// SnapshotList contains a list of Snapshot strategies.
type SnapshotList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Snapshot `json:"items"`
}

// SnapshotSpec specifies how snapshots are taken.
type SnapshotSpec struct {
	// FailureDeadline bounds how long a snapshot may take to become ready
	// before the BackupJob fails and the snapshot is deleted. For a VMInstance
	// KubeVirt enforces it on the time the guest filesystems stay frozen too,
	// and thaws the guest when it passes. Empty means five minutes.
	// +optional
	FailureDeadline *metav1.Duration `json:"failureDeadline,omitempty"`
}
