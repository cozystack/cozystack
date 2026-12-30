// SPDX-License-Identifier: Apache-2.0
// Package v1alpha1 defines strategy.backups.cozystack.io API types.
//
// Group: strategy.backups.cozystack.io
// Version: v1alpha1
package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(GroupVersion,
			&Job{},
			&JobList{},
		)
		return nil
	})
}

const (
	JobStrategyKind = "Job"
)

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster

// Job defines a backup strategy using a one-shot Job
type Job struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   JobSpec   `json:"spec,omitempty"`
	Status JobStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// JobList contains a list of backup Jobs.
type JobList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Job `json:"items"`
}

// JobSpec specifies the desired behavior of a backup job.
type JobSpec struct {
	// Template holds a PodTemplateSpec with the right shape to run a single
	// pod to completion and create (or restore) a backup of a given app's
	// data. Helm-like Go templates are supported in every string field and
	// are rendered against the following context:
	//   - `.Application` — the live application object (e.g.
	//     `.Application.spec.replicas`).
	//   - `.Release.Name` and `.Release.Namespace` — the application's name
	//     and namespace.
	//   - `.Mode` — `"backup"` or `"restore"`, identifying the run.
	//   - `.Parameters` — the resolved BackupClass strategy parameters.
	//   - `.Backup` — only on restore runs: `.Backup.Name`, `.Backup.Namespace`
	//     and `.Backup.ApplicationRef` describing the source backup.
	//
	// spec.activeDeadlineSeconds bounds the backup Job as a whole, across its
	// retries, not each pod. Defaults to 48h.
	//
	// Stored schemaless: the apiserver keeps it as written rather than
	// checking it against the pod schema, and it is validated when the
	// driver creates the workload from it.
	//
	// +kubebuilder:validation:Schemaless
	// +kubebuilder:pruning:PreserveUnknownFields
	Template corev1.PodTemplateSpec `json:"template"`
}

type JobStatus struct {
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}
