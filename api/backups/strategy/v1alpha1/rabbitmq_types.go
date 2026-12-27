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
			&Rabbitmq{},
			&RabbitmqList{},
		)
		return nil
	})
}

const (
	RabbitmqStrategyKind = "Rabbitmq"
)

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster

// Rabbitmq defines a backup strategy that exports and imports RabbitMQ broker
// DEFINITIONS (vhosts, users, permissions, queues, exchanges, bindings,
// policies, parameters) via the management HTTP API, run as a one-shot
// batch/v1.Job per BackupJob / RestoreJob. Message payloads are out of scope -
// RabbitMQ has no consistent online export of them - unless spec.volumes makes
// the strategy back up the brokers' volumes. The driver gates on the target
// RabbitmqCluster being ready, wraps the templated PodTemplateSpec in a Job,
// and records the stored object on the Cozystack Backup artifact.
//
// Restore is a MERGE, not a reset: it POSTs the definitions to /api/definitions,
// which creates or updates what is in the export and never deletes anything, so
// objects created after the backup survive the restore and the broker is not
// returned to its exact backup-time state. What a restore does with the users in
// the export is up to the template: the default strategy keeps the users,
// passwords and permissions of the broker being restored into.
type Rabbitmq struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   RabbitmqSpec   `json:"spec,omitempty"`
	Status RabbitmqStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// RabbitmqList contains a list of Rabbitmq backup strategies.
type RabbitmqList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Rabbitmq `json:"items"`
}

// RabbitmqSpec specifies the desired Rabbitmq-driven backup strategy.
type RabbitmqSpec struct {
	// Template is the PodTemplateSpec the driver wraps in a batch/v1.Job for
	// both backup and restore runs. Helm-style Go templates are supported in
	// every string field. The available context is:
	//   .Application - the application object (apps.cozystack.io/RabbitMQ)
	//   .Release.Name, .Release.Namespace - shorthand for the application
	//                                       name/namespace
	//   .Mode        - "backup" or "restore"
	//   .BackupName  - the per-run identity used to scope the object key so
	//                  distinct backups of one application do not overwrite
	//                  each other: the BackupJob name on backup, the source
	//                  Backup name on restore.
	//   .ArtifactURI - the stored object's location and single source of truth:
	//                  the rendered ArtifactURITemplate on backup, and the value
	//                  recorded on the source Backup's status.artifact.uri on
	//                  restore (so restore reads the exact object backup wrote).
	//   .Parameters  - map[string]string from the matched BackupClassStrategy
	//   .Backup      - the source Backup metadata (only set on restore);
	//                  exposes .Name, .Namespace, and
	//                  .ApplicationRef.{APIGroup,Kind,Name} so a to-copy
	//                  restore can address the source release's object key.
	//
	// Stored schemaless: the apiserver keeps it as written rather than
	// checking it against the pod schema, and it is validated when the
	// driver creates the workload from it.
	//
	// +kubebuilder:validation:Schemaless
	// +kubebuilder:pruning:PreserveUnknownFields
	Template corev1.PodTemplateSpec `json:"template"`

	// ArtifactURITemplate is the object location the backup writes to, rendered
	// against the run context and recorded on the produced Backup's
	// status.artifact.uri. It is the single source of truth for where the
	// export lives: the backup Job writes exactly this object, and restore reads
	// the recorded value back rather than reconstructing a key. It is REQUIRED
	// for backups - a BackupJob whose resolved strategy leaves it empty fails,
	// because nothing would record where the export was stored. Ignored on
	// restore (the recorded value is used instead).
	// +optional
	ArtifactURITemplate string `json:"artifactURITemplate,omitempty"`

	// Volumes makes the strategy back up the brokers' volumes, with the
	// messages in them, instead of the definitions. See RabbitmqVolumes.
	// +optional
	Volumes *RabbitmqVolumes `json:"volumes,omitempty"`
}

// RabbitmqVolumes configures a backup of the brokers' volumes.
//
// The driver closes every client connection, snapshots the volume of each
// broker, and lets the clients back in as soon as the snapshots are cut.
// Template then runs once per broker, in "backup" mode, to store the contents
// of a volume made from its snapshot. On restore it runs once per broker in
// "restore" mode to fill a new volume, and only when all of them are filled
// the driver stops the brokers and exchanges their volumes. The driver mounts
// the volume at /data in the first container, runs the Pod under the brokers'
// Pod security context, and adds to the context of Template:
//
//	.Node   - the broker's ordinal; ArtifactURI is one prefix for all of them
//	.Marker - the content of /data/.cozystack-backup, which tells a volume that
//	          holds this backup from an empty one. Template must check it in
//	          both modes.
//
// The volumes are restored only into the application the backup was taken from:
// a broker's data is bound to the names of the cluster's nodes. For any other
// application Template runs once, in "restore" mode without .Node and without a
// volume, to import the definitions. It can do so if in "backup" mode it stored
// them as definitions.json under ArtifactURI; a backup without that object is
// refused for another application.
type RabbitmqVolumes struct {
	// VolumeSnapshotClassName is the VolumeSnapshotClass of the snapshots. The
	// cluster's default class for the volumes' CSI driver is used if empty.
	// +optional
	VolumeSnapshotClassName string `json:"volumeSnapshotClassName,omitempty"`

	// MaxPauseSeconds limits the time clients are kept out. A backup whose
	// snapshots are not cut by then fails. The brokers count this time
	// themselves, so they open even if the driver is gone.
	// +kubebuilder:default:=30
	// +kubebuilder:validation:Minimum=5
	// +kubebuilder:validation:Maximum=300
	// +optional
	MaxPauseSeconds int32 `json:"maxPauseSeconds,omitempty"`
}

// RabbitmqStatus reports observed state for the strategy CR.
type RabbitmqStatus struct {
	// Conditions holds the latest available observations.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}
