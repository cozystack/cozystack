// SPDX-License-Identifier: Apache-2.0

// Package psmdbtypes declares the minimum subset of psmdb.percona.com/v1 CRD
// shape that the backupstrategy controller operates on. As with mariadbtypes,
// we avoid pulling the full upstream percona-server-mongodb-operator Go API
// (which transitively imports a large surface area we do not need) while still
// letting us drop unstructured.Unstructured from the driver and its tests.
//
// The driver reads PerconaServerMongoDB for an existence/backup-enabled gate,
// creates PerconaServerMongoDBBackup CRs on the BackupJob path, and creates
// PerconaServerMongoDBRestore CRs on the RestoreJob path. On the useSystemBucket
// flow it also server-side-applies spec.backup.storages onto the live
// PerconaServerMongoDB (storage injection) and strips its own delete-backup
// finalizer from a PerconaServerMongoDBBackup on teardown. These partial specs
// carry only the fields the driver reads or writes; unknown fields are preserved
// by the server on any apply/merge patch, so injecting one subtree never drops
// the storage the operator resolved from the rest of the object.
//
// +groupName=psmdb.percona.com
// +versionName=v1
package psmdbtypes

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

const (
	GroupName = "psmdb.percona.com"
	Version   = "v1"

	// Backup / Restore terminal + in-progress states. The psmdb operator
	// (percona-backup-mongodb underneath) expresses run state as a plain
	// string in .status.state rather than metav1 conditions, so the driver
	// matches on these literals. "ready" is the only success value; "error"
	// and "rejected" are terminal failures; the rest are in-progress
	// (including the empty string a freshly-created CR carries before the
	// operator picks it up).
	StateReady     = "ready"
	StateError     = "error"
	StateRejected  = "rejected"
	StateRequested = "requested"
	StateRunning   = "running"
	StateWaiting   = "waiting"

	// BackupTypeLogical is the only backup type the driver takes. Logical
	// (mongodump/pbm logical) dumps are portable across clusters, which is
	// what makes restore-to-differently-named instances possible; physical
	// backups are pinned to the source topology.
	BackupTypeLogical = "logical"
)

var (
	GroupVersion  = schema.GroupVersion{Group: GroupName, Version: Version}
	SchemeBuilder = runtime.NewSchemeBuilder(addKnownTypes)
	AddToScheme   = SchemeBuilder.AddToScheme
)

func addKnownTypes(scheme *runtime.Scheme) error {
	scheme.AddKnownTypes(GroupVersion,
		&PerconaServerMongoDB{}, &PerconaServerMongoDBList{},
		&PerconaServerMongoDBBackup{}, &PerconaServerMongoDBBackupList{},
		&PerconaServerMongoDBRestore{}, &PerconaServerMongoDBRestoreList{},
	)
	metav1.AddToGroupVersion(scheme, GroupVersion)
	return nil
}

// ---------------------------------------------------------------------------
// PerconaServerMongoDB (cluster) — existence / backup-enabled gate
// ---------------------------------------------------------------------------

// +kubebuilder:object:root=true
type PerconaServerMongoDB struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              PerconaServerMongoDBSpec   `json:"spec,omitempty"`
	Status            PerconaServerMongoDBStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type PerconaServerMongoDBList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []PerconaServerMongoDB `json:"items"`
}

// PerconaServerMongoDBSpec carries the backup configuration and the image and
// TLS Secret used to check the target after a restore.
type PerconaServerMongoDBSpec struct {
	Image   string                           `json:"image,omitempty"`
	Secrets *PerconaServerMongoDBSecrets     `json:"secrets,omitempty"`
	Backup  PerconaServerMongoDBBackupConfig `json:"backup,omitempty"`
	// Sharding is read on the restore path only. It is a pointer so the
	// server-side apply of spec.backup.storages never sends a sharding key and
	// never takes ownership of it.
	Sharding *PerconaServerMongoDBSharding `json:"sharding,omitempty"`
}

type PerconaServerMongoDBSecrets struct {
	SSL string `json:"ssl,omitempty"`
}

// PerconaServerMongoDBSharding mirrors psmdb .spec.sharding down to the enabled
// flag. percona-backup-mongodb cannot restore selected databases to a point in
// time on a sharded cluster, so a to-copy restore with a recoveryTime is refused
// there.
type PerconaServerMongoDBSharding struct {
	Enabled bool `json:"enabled,omitempty"`
}

// PerconaServerMongoDBBackupConfig mirrors the psmdb .spec.backup fields the
// driver inspects. Storages is a name→config map whose values the driver decodes
// only as far as the bucket and credentialsSecret of their s3 or minio block.
// Tasks and PITR are read for presence alone: the mongodb chart renders them
// only without useSystemBucket, so a cluster still carrying them was last
// rendered on the legacy flow whatever the app CR's desired values say. Both
// stay opaque and omitempty so the driver's server-side apply never touches
// them.
type PerconaServerMongoDBBackupConfig struct {
	Enabled  bool                            `json:"enabled,omitempty"`
	Storages map[string]runtime.RawExtension `json:"storages,omitempty"`
	Tasks    []runtime.RawExtension          `json:"tasks,omitempty"`
	PITR     *PerconaServerMongoDBPITR       `json:"pitr,omitempty"`
}

// PerconaServerMongoDBPITR mirrors psmdb .spec.backup.pitr down to the enabled
// flag.
type PerconaServerMongoDBPITR struct {
	Enabled bool `json:"enabled,omitempty"`
}

// PerconaServerMongoDBStatus carries the fields the driver reads to know the
// operator has acted on the cluster's current spec: ObservedGeneration is
// stamped at the end of every cluster reconcile, and the PBMReady condition
// goes False while the operator pushes a changed spec.backup config into pbm
// and True once pbm holds it. A PerconaServerMongoDBBackup minted before both
// hold is resolved by the operator against whatever pbm still carries.
type PerconaServerMongoDBStatus struct {
	State              string                          `json:"state,omitempty"`
	BackupVersion      string                          `json:"backupVersion,omitempty"`
	ObservedGeneration int64                           `json:"observedGeneration,omitempty"`
	Conditions         []PerconaServerMongoDBCondition `json:"conditions,omitempty"`
	// Message is the operator's last reconcile error, empty while the cluster
	// reconciles cleanly. The restore path quotes it when a target does not come
	// back after a restore.
	Message string `json:"message,omitempty"`
}

// PerconaServerMongoDBCondition mirrors the operator's ClusterCondition down
// to the two fields the driver compares.
type PerconaServerMongoDBCondition struct {
	Type   string `json:"type"`
	Status string `json:"status"`
}

// ConditionPBMReady is the cluster condition the operator sets around pushing
// spec.backup into pbm's own config.
const ConditionPBMReady = "PBMReady"

// ---------------------------------------------------------------------------
// PerconaServerMongoDBBackup (on-demand logical backup)
// ---------------------------------------------------------------------------

// +kubebuilder:object:root=true
type PerconaServerMongoDBBackup struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              PerconaServerMongoDBBackupSpec   `json:"spec,omitempty"`
	Status            PerconaServerMongoDBBackupStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type PerconaServerMongoDBBackupList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []PerconaServerMongoDBBackup `json:"items"`
}

// PerconaServerMongoDBBackupSpec mirrors the on-demand backup spec. The
// storage is NOT inlined here (unlike mariadb): psmdb resolves StorageName
// against the source cluster's spec.backup.storages, so the storage config
// lives on the PerconaServerMongoDB CR and the Backup CR only names it.
type PerconaServerMongoDBBackupSpec struct {
	ClusterName      string `json:"clusterName"`
	StorageName      string `json:"storageName,omitempty"`
	Type             string `json:"type,omitempty"`
	CompressionType  string `json:"compressionType,omitempty"`
	CompressionLevel *int   `json:"compressionLevel,omitempty"`
}

// PerconaServerMongoDBBackupStatus mirrors the status fields the driver reads
// to (a) drive the poll loop (State) and (b) build a restore backupSource
// (Destination + S3 or Minio). The operator copies the storage block it used
// (bucket, endpoint, credentialsSecret, prefix, ...) into the field named after
// the storage type, which is exactly what a restore-to-differently-named needs:
// S3 for backups taken on an s3 storage, Minio for those taken on a minio one.
type PerconaServerMongoDBBackupStatus struct {
	State                string              `json:"state,omitempty"`
	Destination          string              `json:"destination,omitempty"`
	StorageName          string              `json:"storageName,omitempty"`
	Type                 string              `json:"type,omitempty"`
	PBMName              string              `json:"pbmName,omitempty"`
	Error                string              `json:"error,omitempty"`
	Completed            *metav1.Time        `json:"completed,omitempty"`
	LastTransition       *metav1.Time        `json:"lastTransition,omitempty"`
	LatestRestorableTime *metav1.Time        `json:"latestRestorableTime,omitempty"`
	S3                   *BackupStorageS3    `json:"s3,omitempty"`
	Minio                *BackupStorageMinio `json:"minio,omitempty"`
}

// ---------------------------------------------------------------------------
// PerconaServerMongoDBRestore (logical restore, optionally to a new cluster)
// ---------------------------------------------------------------------------

// +kubebuilder:object:root=true
type PerconaServerMongoDBRestore struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              PerconaServerMongoDBRestoreSpec   `json:"spec,omitempty"`
	Status            PerconaServerMongoDBRestoreStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type PerconaServerMongoDBRestoreList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []PerconaServerMongoDBRestore `json:"items"`
}

// PerconaServerMongoDBRestoreSpec mirrors the restore spec. The driver always
// drives BackupSource (not BackupName): BackupName binds a restore to a
// PerconaServerMongoDBBackup CR of the SAME cluster, which cannot express
// restore-into-a-differently-named-cluster; BackupSource carries the S3
// destination + credentials explicitly, so it works both in-place and to-copy
// and survives the source Backup CR being reaped.
type PerconaServerMongoDBRestoreSpec struct {
	ClusterName  string                `json:"clusterName"`
	BackupName   string                `json:"backupName,omitempty"`
	BackupSource *BackupSource         `json:"backupSource,omitempty"`
	StorageName  string                `json:"storageName,omitempty"`
	PITR         *PITRSpec             `json:"pitr,omitempty"`
	Selective    *SelectiveRestoreOpts `json:"selective,omitempty"`
}

// SelectiveRestoreOpts mirrors restore.spec.selective. The operator hands it to
// percona-backup-mongodb as is, which restores only Namespaces ("<db>.*") and
// leaves the cluster's users and roles alone unless WithUsersAndRoles is set.
// WithUsersAndRoles has no omitempty, unlike the operator's own type, so the
// false a to-copy restore depends on is written into the CR where a reader of
// the object can see it.
type SelectiveRestoreOpts struct {
	WithUsersAndRoles bool     `json:"withUsersAndRoles"`
	Namespaces        []string `json:"namespaces,omitempty"`
}

type PerconaServerMongoDBRestoreStatus struct {
	State      string       `json:"state,omitempty"`
	Error      string       `json:"error,omitempty"`
	PBMName    string       `json:"pbmName,omitempty"`
	PITRTarget string       `json:"pitrTarget,omitempty"`
	Completed  *metav1.Time `json:"completed,omitempty"`
}

// ---------------------------------------------------------------------------
// Shared storage / PITR shapes
// ---------------------------------------------------------------------------

// BackupSource mirrors restore.spec.backupSource and the backup .status shape
// it is copied from. Destination is the full backup URI (e.g.
// s3://bucket/prefix/2024-...); S3 or Minio, whichever the backup was taken
// on, carries the storage config the operator needs to reach it.
type BackupSource struct {
	Type        string              `json:"type,omitempty"`
	Destination string              `json:"destination,omitempty"`
	StorageName string              `json:"storageName,omitempty"`
	S3          *BackupStorageS3    `json:"s3,omitempty"`
	Minio       *BackupStorageMinio `json:"minio,omitempty"`
}

// BackupStorageS3 mirrors the psmdb s3 storage block as it appears both in
// backup .status.s3 and restore .spec.backupSource.s3. CredentialsSecret is a
// Secret NAME in the CR's namespace (by reference — never a raw credential),
// which keeps any persisted snapshot free of secret material.
type BackupStorageS3 struct {
	Bucket                string `json:"bucket,omitempty"`
	CredentialsSecret     string `json:"credentialsSecret,omitempty"`
	EndpointURL           string `json:"endpointUrl,omitempty"`
	Prefix                string `json:"prefix,omitempty"`
	Region                string `json:"region,omitempty"`
	StorageClass          string `json:"storageClass,omitempty"`
	ForcePathStyle        *bool  `json:"forcePathStyle,omitempty"`
	InsecureSkipTLSVerify bool   `json:"insecureSkipTLSVerify,omitempty"`
}

// BackupStorageMinio mirrors the psmdb minio storage block as it appears in
// spec.backup.storages, backup .status.minio and restore
// .spec.backupSource.minio. EndpointURL is a bare host[:port]: minio-go rejects
// a URL with a scheme, and Secure selects https instead. CABundle references a
// Secret key in the CR's namespace, never the certificate itself.
type BackupStorageMinio struct {
	Bucket                string             `json:"bucket,omitempty"`
	CredentialsSecret     string             `json:"credentialsSecret,omitempty"`
	EndpointURL           string             `json:"endpointUrl,omitempty"`
	Prefix                string             `json:"prefix,omitempty"`
	Region                string             `json:"region,omitempty"`
	Secure                bool               `json:"secure,omitempty"`
	ForcePathStyle        *bool              `json:"forcePathStyle,omitempty"`
	InsecureSkipTLSVerify bool               `json:"insecureSkipTLSVerify,omitempty"`
	CABundle              *SecretKeySelector `json:"caBundle,omitempty"`
}

// SecretKeySelector mirrors corev1.SecretKeySelector as the psmdb CRD declares
// it for minio.caBundle, where key is required.
type SecretKeySelector struct {
	Name string `json:"name"`
	Key  string `json:"key"`
}

// PITRSpec mirrors restore.spec.pitr. Type is "date" or "latest"; Date is
// required for "date" (format "YYYY-MM-DD HH:MM:SS", enforced by the operator
// CRD's XValidation).
type PITRSpec struct {
	Type string `json:"type,omitempty"`
	Date string `json:"date,omitempty"`
}
