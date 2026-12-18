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
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster

// Snapshot defines a strategy that keeps a point-in-time copy of a VMDisk or
// a VMInstance next to the volume, in the same storage: a CSI VolumeSnapshot
// of a VMDisk, a KubeVirt VirtualMachineSnapshot of a VMInstance. Nothing
// leaves the storage system, so a snapshot is not a backup: it is lost with
// the storage it lives on.
type Snapshot struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   SnapshotSpec   `json:"spec,omitempty"`
	Status SnapshotStatus `json:"status,omitempty"`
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
	// VolumeSnapshotClassName is the VolumeSnapshotClass a VMDisk snapshot
	// uses. Empty selects the default class of the disk's CSI driver, or its
	// only class when it has one. A VMInstance snapshot is taken by KubeVirt,
	// which chooses the class of each volume itself.
	// +optional
	VolumeSnapshotClassName string `json:"volumeSnapshotClassName,omitempty"`

	// FailureDeadline bounds how long KubeVirt may take to snapshot a
	// VMInstance, the guest filesystems frozen included, before it fails the
	// snapshot and thaws the guest. Empty leaves KubeVirt's default.
	// +optional
	FailureDeadline *metav1.Duration `json:"failureDeadline,omitempty"`
}

// SnapshotStatus reports observed state of the strategy.
type SnapshotStatus struct {
	// Conditions holds the latest available observations.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}
