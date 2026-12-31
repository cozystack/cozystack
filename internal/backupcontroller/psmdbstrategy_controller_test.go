// SPDX-License-Identifier: Apache-2.0
package backupcontroller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	strategyv1alpha1 "github.com/cozystack/cozystack/api/backups/strategy/v1alpha1"
	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
	"github.com/cozystack/cozystack/internal/backupcontroller/mongodbapp"
	"github.com/cozystack/cozystack/internal/backupcontroller/psmdbtypes"
)

// ---------------------------------------------------------------------------
// Validation
// ---------------------------------------------------------------------------

func TestValidateMongoDBApplicationRef(t *testing.T) {
	apps := mongodbapp.GroupName
	other := "other.example.com"
	cases := []struct {
		name    string
		ref     corev1.TypedLocalObjectReference
		wantErr bool
	}{
		{"happy path with apps group", corev1.TypedLocalObjectReference{Kind: "MongoDB", Name: "x", APIGroup: &apps}, false},
		{"empty apiGroup is accepted", corev1.TypedLocalObjectReference{Kind: "MongoDB", Name: "x"}, false},
		{"foreign apiGroup rejected", corev1.TypedLocalObjectReference{Kind: "MongoDB", Name: "x", APIGroup: &other}, true},
		{"wrong kind rejected", corev1.TypedLocalObjectReference{Kind: "MariaDB", Name: "x", APIGroup: &apps}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateMongoDBApplicationRef(tc.ref)
			if tc.wantErr && err == nil {
				t.Fatalf("expected validation error, got nil")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected validation error: %v", err)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Defaults
// ---------------------------------------------------------------------------

func TestPsmdbStorageAndTypeDefaults(t *testing.T) {
	if got := psmdbStorageNameOrDefault(""); got != psmdbDefaultStorageName {
		t.Errorf("psmdbStorageNameOrDefault(\"\"): got %q want %q", got, psmdbDefaultStorageName)
	}
	if got := psmdbStorageNameOrDefault("custom"); got != "custom" {
		t.Errorf("psmdbStorageNameOrDefault(custom): got %q", got)
	}
	if got := psmdbBackupTypeOrDefault(""); got != psmdbtypes.BackupTypeLogical {
		t.Errorf("psmdbBackupTypeOrDefault(\"\"): got %q want logical", got)
	}
	if got := psmdbBackupTypeOrDefault("logical"); got != "logical" {
		t.Errorf("psmdbBackupTypeOrDefault(logical): got %q", got)
	}
}

// ---------------------------------------------------------------------------
// Precondition gate
// ---------------------------------------------------------------------------

func TestPsmdbBackupPrecondition(t *testing.T) {
	t.Run("backups disabled", func(t *testing.T) {
		cluster := &psmdbtypes.PerconaServerMongoDB{
			Spec: psmdbtypes.PerconaServerMongoDBSpec{
				Backup: psmdbtypes.PerconaServerMongoDBBackupConfig{Enabled: false},
			},
		}
		if msg := psmdbBackupPrecondition(cluster, "s3-storage"); msg == "" {
			t.Fatal("expected a precondition message when backups are disabled")
		}
	})
	t.Run("storage not declared", func(t *testing.T) {
		cluster := &psmdbtypes.PerconaServerMongoDB{
			Spec: psmdbtypes.PerconaServerMongoDBSpec{
				Backup: psmdbtypes.PerconaServerMongoDBBackupConfig{
					Enabled:  true,
					Storages: map[string]runtime.RawExtension{"other": {}},
				},
			},
		}
		if msg := psmdbBackupPrecondition(cluster, "s3-storage"); msg == "" {
			t.Fatal("expected a precondition message when the named storage is missing")
		}
	})
	t.Run("ready", func(t *testing.T) {
		cluster := &psmdbtypes.PerconaServerMongoDB{
			Spec: psmdbtypes.PerconaServerMongoDBSpec{
				Backup: psmdbtypes.PerconaServerMongoDBBackupConfig{
					Enabled:  true,
					Storages: map[string]runtime.RawExtension{"s3-storage": {}},
				},
			},
		}
		if msg := psmdbBackupPrecondition(cluster, "s3-storage"); msg != "" {
			t.Fatalf("expected no precondition message, got %q", msg)
		}
	})
}

// ---------------------------------------------------------------------------
// Restore credentials re-pointed at the target cluster (DR after source delete)
// ---------------------------------------------------------------------------

// TestPsmdbTargetCredentialsSecret pins the fix for the disaster-recovery gap:
// a restore into a differently-named target must authenticate with the TARGET
// cluster's own S3 credentials, because the source release's -s3-creds Secret is
// deleted together with the source app. The selector prefers the source's
// storage name, then the chart default, then a sole storage.
func TestPsmdbTargetCredentialsSecret(t *testing.T) {
	s3Storage := func(bucket, secret string) runtime.RawExtension {
		return runtime.RawExtension{Raw: []byte(fmt.Sprintf(`{"type":"s3","s3":{"bucket":%q,"credentialsSecret":%q}}`, bucket, secret))}
	}
	clusterWith := func(storages map[string]runtime.RawExtension) *psmdbtypes.PerconaServerMongoDB {
		return &psmdbtypes.PerconaServerMongoDB{
			Spec: psmdbtypes.PerconaServerMongoDBSpec{
				Backup: psmdbtypes.PerconaServerMongoDBBackupConfig{Storages: storages},
			},
		}
	}
	cases := []struct {
		name       string
		storages   map[string]runtime.RawExtension
		preferred  string
		wantBucket string
		want       string
	}{
		{
			name:       "preferred storage on the source bucket wins",
			storages:   map[string]runtime.RawExtension{"s3-storage": s3Storage("shared", "target-creds"), "other": s3Storage("shared", "other-creds")},
			preferred:  "s3-storage",
			wantBucket: "shared",
			want:       "target-creds",
		},
		{
			name:       "falls back to chart default when preferred absent",
			storages:   map[string]runtime.RawExtension{"s3-storage": s3Storage("shared", "target-creds")},
			preferred:  "nonexistent",
			wantBucket: "shared",
			want:       "target-creds",
		},
		{
			name:       "sole non-default storage on the source bucket is used",
			storages:   map[string]runtime.RawExtension{"custom": s3Storage("shared", "custom-creds")},
			wantBucket: "shared",
			want:       "custom-creds",
		},
		{
			name:       "different bucket is NOT adopted (cross-flow guard)",
			storages:   map[string]runtime.RawExtension{"s3-storage": s3Storage("platform-bucket", "cozy-backups-creds")},
			preferred:  "s3-storage",
			wantBucket: "tenant-bucket",
			want:       "",
		},
		{
			name:       "empty wantBucket yields empty (unknown source bucket, no swap)",
			storages:   map[string]runtime.RawExtension{"s3-storage": s3Storage("shared", "target-creds")},
			preferred:  "s3-storage",
			wantBucket: "",
			want:       "",
		},
		{
			name:       "ambiguous (multiple, none default, no preferred) yields empty",
			storages:   map[string]runtime.RawExtension{"a": s3Storage("shared", "a-creds"), "b": s3Storage("shared", "b-creds")},
			wantBucket: "shared",
			want:       "",
		},
		{
			name:       "no storages yields empty",
			storages:   nil,
			wantBucket: "shared",
			want:       "",
		},
		{
			name:       "non-s3 storage yields empty",
			storages:   map[string]runtime.RawExtension{"s3-storage": {Raw: []byte(`{"type":"azure","azure":{"container":"c"}}`)}},
			wantBucket: "shared",
			want:       "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := psmdbTargetCredentialsSecret(clusterWith(tc.storages), tc.preferred, tc.wantBucket); got != tc.want {
				t.Errorf("psmdbTargetCredentialsSecret: got %q want %q", got, tc.want)
			}
		})
	}
}

// TestMongoDBRestoreCredentialsSecret pins the restore credential-swap decision
// across the four {legacy,system}×{legacy,system} flow combinations, so neither
// cross-flow guard can be dropped unnoticed: the projected-secret skip (a system
// source keeps cozy-backups-creds rather than adopting a legacy target's own
// Secret) and the same-bucket match (a legacy source is not handed a credential
// for a bucket its archive does not live in).
func TestMongoDBRestoreCredentialsSecret(t *testing.T) {
	s3Storage := func(bucket, secret string) runtime.RawExtension {
		return runtime.RawExtension{Raw: []byte(fmt.Sprintf(`{"type":"s3","s3":{"bucket":%q,"credentialsSecret":%q}}`, bucket, secret))}
	}
	target := func(storages map[string]runtime.RawExtension) *psmdbtypes.PerconaServerMongoDB {
		return &psmdbtypes.PerconaServerMongoDB{
			Spec: psmdbtypes.PerconaServerMongoDBSpec{
				Backup: psmdbtypes.PerconaServerMongoDBBackupConfig{Storages: storages},
			},
		}
	}
	src := func(bucket, cred string) *psmdbtypes.BackupSource {
		return &psmdbtypes.BackupSource{StorageName: "s3-storage", S3: &psmdbtypes.BackupStorageS3{Bucket: bucket, CredentialsSecret: cred}}
	}
	cases := []struct {
		name   string
		source *psmdbtypes.BackupSource
		target *psmdbtypes.PerconaServerMongoDB
		want   string
	}{
		{
			name:   "legacy source -> legacy target on the same bucket: swap to target creds (DR after source delete)",
			source: src("tenant-bucket", "src-s3-creds"),
			target: target(map[string]runtime.RawExtension{"s3-storage": s3Storage("tenant-bucket", "target-s3-creds")}),
			want:   "target-s3-creds",
		},
		{
			name:   "legacy source -> legacy target on a different bucket: keep source creds (no cross-bucket swap)",
			source: src("tenant-bucket", "src-s3-creds"),
			target: target(map[string]runtime.RawExtension{"s3-storage": s3Storage("other-bucket", "target-s3-creds")}),
			want:   "src-s3-creds",
		},
		{
			name:   "system source -> legacy target: keep projected cozy-backups-creds (outlives source, reads the platform bucket)",
			source: src("cozy-backups-PLATFORM", "cozy-backups-creds"),
			target: target(map[string]runtime.RawExtension{"s3-storage": s3Storage("tenant-bucket", "target-s3-creds")}),
			want:   "cozy-backups-creds",
		},
		{
			name:   "legacy source -> system-bucket target: keep source creds (target storage is on the platform bucket, not the archive's)",
			source: src("tenant-bucket", "src-s3-creds"),
			target: target(map[string]runtime.RawExtension{"s3-storage": s3Storage("cozy-backups-PLATFORM", "cozy-backups-creds")}),
			want:   "src-s3-creds",
		},
		{
			// Reaches the projected-secret early return specifically: the target
			// declares a storage on the SAME bucket as the archive under a
			// different credentialsSecret, so without the "already cozy-backups-
			// creds" short-circuit the same-bucket swap would re-point the restore
			// at the operator-managed secret. Keeping the projected secret is
			// correct — it outlives the source app and reads the platform bucket.
			name:   "system source -> target with same-bucket storage under other creds: keep projected cozy-backups-creds",
			source: src("cozy-backups-PLATFORM", "cozy-backups-creds"),
			target: target(map[string]runtime.RawExtension{"s3-storage": s3Storage("cozy-backups-PLATFORM", "operator-managed-creds")}),
			want:   "cozy-backups-creds",
		},
		{
			name:   "no s3 source: empty (caller keeps the source reference)",
			source: &psmdbtypes.BackupSource{StorageName: "s3-storage"},
			target: target(map[string]runtime.RawExtension{"s3-storage": s3Storage("tenant-bucket", "target-s3-creds")}),
			want:   "",
		},
		{
			// Source archive with no bucket recorded (wantBucket==""): the swap
			// must be refused even against a lone target storage that also has an
			// empty bucket, keeping the source reference. Pins the wantBucket==""
			// short-circuit — without it that sole storage would be adopted.
			name:   "no-bucket source: keep source creds against an empty-bucket target storage",
			source: src("", "src-s3-creds"),
			target: target(map[string]runtime.RawExtension{"only": s3Storage("", "empty-bucket-creds")}),
			want:   "src-s3-creds",
		},
		{
			// A backup taken on the injected minio storage carries its bucket and
			// credentials in the minio block; the same-bucket swap must read them
			// there and match a target storage of either type.
			name:   "minio source -> target with same-bucket minio storage: swap to target creds",
			source: &psmdbtypes.BackupSource{StorageName: "s3-storage", Minio: &psmdbtypes.BackupStorageMinio{Bucket: "shared-bucket", CredentialsSecret: "src-creds"}},
			target: target(map[string]runtime.RawExtension{"s3-storage": {Raw: []byte(`{"type":"minio","minio":{"bucket":"shared-bucket","credentialsSecret":"target-creds"}}`)}}),
			want:   "target-creds",
		},
		{
			name:   "minio source -> target on a different bucket: keep source creds",
			source: &psmdbtypes.BackupSource{StorageName: "s3-storage", Minio: &psmdbtypes.BackupStorageMinio{Bucket: "shared-bucket", CredentialsSecret: "src-creds"}},
			target: target(map[string]runtime.RawExtension{"s3-storage": {Raw: []byte(`{"type":"minio","minio":{"bucket":"other-bucket","credentialsSecret":"target-creds"}}`)}}),
			want:   "src-creds",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := mongodbRestoreCredentialsSecret(tc.source, tc.target); got != tc.want {
				t.Errorf("mongodbRestoreCredentialsSecret: got %q want %q", got, tc.want)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Backup-side ensure idempotency + CR shape
// ---------------------------------------------------------------------------

func TestEnsureMongoDBBackup_IdempotentByLabel(t *testing.T) {
	c := newMongoDBStrategyTestClient(t)
	r := &BackupJobReconciler{Client: c, Scheme: c.Scheme()}
	job := newMongoDBBackupJob("bj-1", "tenant")
	if err := c.Create(context.Background(), job); err != nil {
		t.Fatalf("seed BackupJob: %v", err)
	}
	rendered := newRenderedMongoDBTemplate()
	cluster := mongodbNameForApp("mongodb-src")

	first, err := r.ensureMongoDBBackup(context.Background(), job, cluster, "s3-storage", rendered, false)
	if err != nil {
		t.Fatalf("first ensureMongoDBBackup: %v", err)
	}
	second, err := r.ensureMongoDBBackup(context.Background(), job, cluster, "s3-storage", rendered, false)
	if err != nil {
		t.Fatalf("second ensureMongoDBBackup: %v", err)
	}
	if first.Name != second.Name {
		t.Errorf("expected idempotent reuse: first=%q second=%q", first.Name, second.Name)
	}

	list := &psmdbtypes.PerconaServerMongoDBBackupList{}
	if err := c.List(context.Background(), list, client.InNamespace("tenant")); err != nil {
		t.Fatalf("list backups: %v", err)
	}
	if len(list.Items) != 1 {
		t.Fatalf("expected exactly one operator Backup CR, got %d", len(list.Items))
	}
	got := &list.Items[0]
	// The cozystack mongodb ApplicationDefinition prefixes the release name with
	// "mongodb-", so a BackupJob targeting applicationRef.name=mongodb-src is
	// reconciled against psmdb.percona.com/PerconaServerMongoDB named
	// mongodb-mongodb-src.
	if got.Spec.ClusterName != "mongodb-mongodb-src" {
		t.Errorf("ClusterName: got %q want mongodb-mongodb-src", got.Spec.ClusterName)
	}
	if got.Spec.StorageName != "s3-storage" {
		t.Errorf("StorageName: got %q want s3-storage", got.Spec.StorageName)
	}
	if got.Spec.Type != psmdbtypes.BackupTypeLogical {
		t.Errorf("Type: got %q want logical", got.Spec.Type)
	}
	if got.Spec.CompressionType != "gzip" {
		t.Errorf("CompressionType: got %q want gzip", got.Spec.CompressionType)
	}
	if got.Labels[backupsv1alpha1.OwningJobNameLabel] != "bj-1" {
		t.Errorf("OwningJobName label missing or wrong: %v", got.Labels)
	}
	// Legacy flow: the archive is the tenant's, so the driver must NOT stamp the
	// delete-backup finalizer that would prune it on CR deletion.
	for _, f := range got.Finalizers {
		if f == psmdbDeleteBackupFinalizer {
			t.Errorf("legacy backup must not carry %q finalizer; got %v", psmdbDeleteBackupFinalizer, got.Finalizers)
		}
	}
}

func TestEnsureMongoDBBackup_SystemBucketStampsDeleteFinalizer(t *testing.T) {
	c := newMongoDBStrategyTestClient(t)
	r := &BackupJobReconciler{Client: c, Scheme: c.Scheme()}
	job := newMongoDBBackupJob("bj-sb", "tenant")
	if err := c.Create(context.Background(), job); err != nil {
		t.Fatalf("seed BackupJob: %v", err)
	}
	got, err := r.ensureMongoDBBackup(context.Background(), job, "mongodb-app", "s3-storage", newRenderedMongoDBTemplate(), true)
	if err != nil {
		t.Fatalf("ensureMongoDBBackup: %v", err)
	}
	found := false
	for _, f := range got.Finalizers {
		if f == psmdbDeleteBackupFinalizer {
			found = true
		}
	}
	if !found {
		// Without it, deleting the Backup would orphan the object in the shared
		// cozy-backups bucket forever.
		t.Errorf("system-bucket backup must carry %q finalizer so its archive is pruned on delete; got %v", psmdbDeleteBackupFinalizer, got.Finalizers)
	}
}

// ---------------------------------------------------------------------------
// Restore-side ensure idempotency + backupSource wiring
// ---------------------------------------------------------------------------

func TestEnsureMongoDBRestore_IdempotentByLabel(t *testing.T) {
	c := newMongoDBStrategyTestClient(t)
	r := &RestoreJobReconciler{Client: c, Scheme: c.Scheme()}
	rj := newMongoDBRestoreJob("rj-1", "tenant")
	if err := c.Create(context.Background(), rj); err != nil {
		t.Fatalf("seed RestoreJob: %v", err)
	}
	fps := true
	source := &psmdbtypes.BackupSource{
		Type:        psmdbtypes.BackupTypeLogical,
		Destination: "s3://bkt/mongodb-src/2026-08-05T00:00:00Z",
		S3: &psmdbtypes.BackupStorageS3{
			Bucket:            "bkt",
			CredentialsSecret: "mongodb-mongodb-src-s3-creds",
			EndpointURL:       "https://seaweedfs-s3.tenant-root:8333",
			ForcePathStyle:    &fps,
		},
	}

	first, err := r.ensureMongoDBRestore(context.Background(), rj, "mongodb-mongodb-target", source, nil, nil)
	if err != nil {
		t.Fatalf("first ensureMongoDBRestore: %v", err)
	}
	second, err := r.ensureMongoDBRestore(context.Background(), rj, "mongodb-mongodb-target", source, nil, nil)
	if err != nil {
		t.Fatalf("second ensureMongoDBRestore: %v", err)
	}
	if first.Name != second.Name {
		t.Errorf("expected idempotent reuse: first=%q second=%q", first.Name, second.Name)
	}
	list := &psmdbtypes.PerconaServerMongoDBRestoreList{}
	if err := c.List(context.Background(), list, client.InNamespace("tenant")); err != nil {
		t.Fatalf("list restores: %v", err)
	}
	if len(list.Items) != 1 {
		t.Fatalf("expected exactly one operator Restore CR, got %d", len(list.Items))
	}
	got := &list.Items[0]
	if got.Spec.ClusterName != "mongodb-mongodb-target" {
		t.Errorf("ClusterName: got %q want mongodb-mongodb-target", got.Spec.ClusterName)
	}
	if got.Spec.BackupSource == nil || got.Spec.BackupSource.Destination != source.Destination {
		t.Errorf("BackupSource mismatch: %#v", got.Spec.BackupSource)
	}
	if got.Spec.BackupSource.S3 == nil || got.Spec.BackupSource.S3.Bucket != "bkt" {
		t.Errorf("BackupSource.S3 mismatch: %#v", got.Spec.BackupSource.S3)
	}
}

// ---------------------------------------------------------------------------
// resolveMongoDBRestoreTarget (in-place vs to-copy)
// ---------------------------------------------------------------------------

func TestResolveMongoDBRestoreTarget(t *testing.T) {
	apps := mongodbapp.GroupName
	backup := &backupsv1alpha1.Backup{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "src-bk"},
		Spec: backupsv1alpha1.BackupSpec{
			ApplicationRef: corev1.TypedLocalObjectReference{
				Kind: "MongoDB", Name: "mongodb-src", APIGroup: &apps,
			},
		},
	}

	t.Run("in-place: missing targetApplicationRef inherits source", func(t *testing.T) {
		rj := &backupsv1alpha1.RestoreJob{Spec: backupsv1alpha1.RestoreJobSpec{}}
		r := &RestoreJobReconciler{}
		got := r.resolveMongoDBRestoreTarget(rj, backup)
		if got.AppName != "mongodb-src" || got.Kind != "MongoDB" {
			t.Errorf("in-place target: got %+v want AppName=mongodb-src Kind=MongoDB", got)
		}
	})

	t.Run("to-copy: targetApplicationRef wins over source", func(t *testing.T) {
		rj := &backupsv1alpha1.RestoreJob{
			Spec: backupsv1alpha1.RestoreJobSpec{
				TargetApplicationRef: &corev1.TypedLocalObjectReference{
					Kind: "MongoDB", Name: "mongodb-target", APIGroup: &apps,
				},
			},
		}
		r := &RestoreJobReconciler{}
		got := r.resolveMongoDBRestoreTarget(rj, backup)
		if got.AppName != "mongodb-target" {
			t.Errorf("to-copy AppName: got %q want mongodb-target", got.AppName)
		}
	})
}

// ---------------------------------------------------------------------------
// Restore options + PITR
// ---------------------------------------------------------------------------

func TestParseMongoDBRestoreOptionsAndPITR(t *testing.T) {
	t.Run("empty options are permissive", func(t *testing.T) {
		o, unknown, err := parseMongoDBRestoreOptions(nil)
		if err != nil {
			t.Fatalf("parse nil options: %v", err)
		}
		if len(unknown) != 0 {
			t.Errorf("no unknown keys expected, got %v", unknown)
		}
		if o.effectiveRestoreDeadline() != psmdbDefaultRestoreDeadline {
			t.Errorf("default deadline mismatch: %v", o.effectiveRestoreDeadline())
		}
		pitr, err := o.pitrSpec()
		if err != nil || pitr != nil {
			t.Errorf("no pitr expected: pitr=%v err=%v", pitr, err)
		}
	})
	t.Run("malformed json errors", func(t *testing.T) {
		if _, _, err := parseMongoDBRestoreOptions(&runtime.RawExtension{Raw: []byte("{not-json")}); err == nil {
			t.Fatal("expected decode error")
		}
	})
	t.Run("known keys parse with no unknowns", func(t *testing.T) {
		o, unknown, err := parseMongoDBRestoreOptions(&runtime.RawExtension{
			Raw: []byte(`{"recoveryTime":"2026-08-05T12:34:56Z","restoreTimeoutSeconds":600}`),
		})
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		if len(unknown) != 0 {
			t.Errorf("expected no unknown keys, got %v", unknown)
		}
		if o.RecoveryTime != "2026-08-05T12:34:56Z" || o.RestoreTimeoutSeconds != 600 {
			t.Errorf("options mismatch: %#v", o)
		}
	})
	t.Run("unknown keys are reported (typo guard)", func(t *testing.T) {
		_, unknown, err := parseMongoDBRestoreOptions(&runtime.RawExtension{
			Raw: []byte(`{"recoverytime":"oops","bogus":1}`),
		})
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		// sorted: bogus, recoverytime
		if len(unknown) != 2 || unknown[0] != "bogus" || unknown[1] != "recoverytime" {
			t.Errorf("unknown keys: got %v want [bogus recoverytime]", unknown)
		}
	})
	t.Run("recoveryTime RFC3339 maps to psmdb date in UTC", func(t *testing.T) {
		// A non-UTC offset must be normalised to UTC in the psmdb date format.
		o := MongoDBRestoreOptions{RecoveryTime: "2026-08-05T14:34:56+02:00"}
		pitr, err := o.pitrSpec()
		if err != nil {
			t.Fatalf("pitrSpec: %v", err)
		}
		if pitr == nil || pitr.Type != "date" || pitr.Date != "2026-08-05 12:34:56" {
			t.Errorf("pitr mismatch: %#v (want date=2026-08-05 12:34:56)", pitr)
		}
	})
	t.Run("empty recoveryTime yields no pitr (snapshot restore)", func(t *testing.T) {
		pitr, err := MongoDBRestoreOptions{}.pitrSpec()
		if err != nil || pitr != nil {
			t.Errorf("expected nil pitr: pitr=%#v err=%v", pitr, err)
		}
	})
	t.Run("malformed recoveryTime errors terminally", func(t *testing.T) {
		if _, err := (MongoDBRestoreOptions{RecoveryTime: "2026-08-05 12:34:56"}).pitrSpec(); err == nil {
			t.Fatal("expected error for non-RFC3339 recoveryTime")
		}
	})
	t.Run("custom deadline honoured", func(t *testing.T) {
		o := MongoDBRestoreOptions{RestoreTimeoutSeconds: 120}
		if o.effectiveRestoreDeadline().Seconds() != 120 {
			t.Errorf("deadline: got %v want 120s", o.effectiveRestoreDeadline())
		}
	})
	// A non-string recoveryTime (spec.options is free-form runtime.RawExtension,
	// so {"recoveryTime": 20260805} passes admission) must be treated as a
	// load-bearing decode failure: the caller fails the RestoreJob terminally
	// rather than silently degrading the PITR request to a snapshot restore. The
	// two conditions the caller ANDs are (a) the typed decode errors and (b) the
	// recoveryTime key is present.
	t.Run("non-string recoveryTime is a load-bearing decode failure (major-2 guard)", func(t *testing.T) {
		opts := &runtime.RawExtension{Raw: []byte(`{"recoveryTime":20260805}`)}
		if _, _, err := parseMongoDBRestoreOptions(opts); err == nil {
			t.Fatal("expected a typed-decode error for a numeric recoveryTime")
		}
		if !restoreOptionsCarryRecoveryTimeKey(opts) {
			t.Fatal("expected the recoveryTime key to be detected so the caller fails terminally")
		}
	})
	t.Run("recoveryTime-key detection is scoped to object blobs carrying the key", func(t *testing.T) {
		if restoreOptionsCarryRecoveryTimeKey(nil) {
			t.Error("nil options must report no recoveryTime key")
		}
		if !restoreOptionsCarryRecoveryTimeKey(&runtime.RawExtension{Raw: []byte(`{"RecoveryTime":20260805}`)}) {
			t.Error("the typed decode reads the key in any letter case, so must the detection")
		}
		if restoreOptionsCarryRecoveryTimeKey(&runtime.RawExtension{Raw: []byte(`{"restoreTimeoutSeconds":30}`)}) {
			t.Error("a blob without recoveryTime must report no key (benign fall-back applies)")
		}
		if restoreOptionsCarryRecoveryTimeKey(&runtime.RawExtension{Raw: []byte(`"garbage`)}) {
			t.Error("a non-object blob must report no key (no recoveryTime to honour)")
		}
	})
}

// ---------------------------------------------------------------------------
// Snapshot round-trip
// ---------------------------------------------------------------------------

func TestMarshalUnmarshalMongoDBBackupSnapshot_RoundTrip(t *testing.T) {
	fps := true
	mdbBackup := &psmdbtypes.PerconaServerMongoDBBackup{
		Status: psmdbtypes.PerconaServerMongoDBBackupStatus{
			Destination: "s3://bkt/mongodb-src/2026-08-05T00:00:00Z",
			S3: &psmdbtypes.BackupStorageS3{
				Bucket:            "bkt",
				CredentialsSecret: "mongodb-mongodb-src-s3-creds",
				EndpointURL:       "https://seaweedfs-s3.tenant-root:8333",
				ForcePathStyle:    &fps,
			},
		},
	}
	rendered := &strategyv1alpha1.MongoDBTemplate{Type: "logical"}
	raw, err := marshalMongoDBBackupSnapshot(mdbBackup, rendered, "s3-storage", map[string]string{"k": "v"}, false)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	snap, err := unmarshalMongoDBBackupSnapshot(raw)
	if err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if snap == nil || snap.Destination != mdbBackup.Status.Destination {
		t.Fatalf("destination round-trip: %#v", snap)
	}
	if snap.Kind != psmdbBackupSnapshotKind || snap.StorageName != "s3-storage" {
		t.Errorf("snapshot metadata mismatch: %#v", snap)
	}
	if snap.S3 == nil || snap.S3.CredentialsSecret != "mongodb-mongodb-src-s3-creds" {
		t.Errorf("snapshot S3 mismatch: %#v", snap.S3)
	}
	// Secret-handling contract: the snapshot must carry only a Secret NAME,
	// never a raw credential. There is no field on BackupStorageS3 for a key,
	// so this is structurally guaranteed; assert the reference is preserved.
	if snap.S3.Bucket != "bkt" {
		t.Errorf("snapshot bucket mismatch: %q", snap.S3.Bucket)
	}
}

// TestMarshalMongoDBBackupSnapshot_SystemBucketFallback guards the
// useSystemBucket restore path: when the operator Backup status carries no
// storage echo, the snapshot must fall back to the minio storage the driver
// injected from the strategy (rendered.S3) so restore can rebuild backupSource
// - with credentialsSecret defaulting to cozy-backups-creds.
func TestMarshalMongoDBBackupSnapshot_SystemBucketFallback(t *testing.T) {
	mdbBackup := &psmdbtypes.PerconaServerMongoDBBackup{
		Status: psmdbtypes.PerconaServerMongoDBBackupStatus{
			Destination: "s3://cozybkt/tenant-root/mongodb-src/2026-08-26T00:00:00Z",
			// S3 intentionally nil: operator did not echo storage config.
		},
	}
	rendered := &strategyv1alpha1.MongoDBTemplate{
		Type: "logical",
		S3: &strategyv1alpha1.MongoDBStorageS3{
			Bucket:      "cozybkt",
			EndpointURL: "https://s3.example.org",
			Prefix:      "tenant-root/mongodb-src",
			Region:      "us-east-1",
			// CredentialsSecret intentionally empty -> defaults below.
		},
	}
	raw, err := marshalMongoDBBackupSnapshot(mdbBackup, rendered, "s3-storage", nil, true)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	snap, err := unmarshalMongoDBBackupSnapshot(raw)
	if err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if snap.S3 != nil || snap.Minio == nil {
		t.Fatalf("snapshot must fall back to the injected minio storage when the operator echo is empty, got s3=%#v minio=%#v", snap.S3, snap.Minio)
	}
	if snap.Minio.CredentialsSecret != "cozy-backups-creds" {
		t.Errorf("credentialsSecret must default to cozy-backups-creds; got %q", snap.Minio.CredentialsSecret)
	}
	if snap.Minio.EndpointURL != "s3.example.org" || !snap.Minio.Secure || snap.Minio.Bucket != "cozybkt" {
		t.Errorf("snapshot minio coords mismatch: %#v", snap.Minio)
	}
}

// When the operator echoes no storage, the snapshot records the storage the
// driver injected: in a namespace without the CA Secret, where the strategy
// also opts into skip-verify, that is the skip-verify storage with no caBundle,
// not the CA the strategy names.
func TestCreateMongoDBBackupArtifact_FallbackRecordsInjectedTrust(t *testing.T) {
	apps := mongodbapp.GroupName
	resolved := &ResolvedBackupConfig{
		StrategyRef: corev1.TypedLocalObjectReference{Kind: "MongoDB", Name: "cozy-default-mongodb"},
		Parameters:  map[string]string{},
	}
	rendered := &strategyv1alpha1.MongoDBTemplate{
		Type: "logical",
		S3: &strategyv1alpha1.MongoDBStorageS3{
			Bucket: "cozybkt", EndpointURL: "https://s3.example.org", Prefix: "tenant/src",
			EndpointCASecretName: "s3-ca", InsecureSkipTLSVerify: true,
		},
	}
	for _, tc := range []struct {
		name     string
		caSecret bool
	}{
		{name: "CA Secret missing", caSecret: false},
		{name: "CA Secret present", caSecret: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job := &backupsv1alpha1.BackupJob{
				ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "bj-" + strings.ReplaceAll(strings.ToLower(tc.name), " ", "-")},
				Spec:       backupsv1alpha1.BackupJobSpec{ApplicationRef: corev1.TypedLocalObjectReference{Kind: "MongoDB", Name: "src", APIGroup: &apps}},
			}
			objs := []client.Object{job}
			if tc.caSecret {
				objs = append(objs, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "s3-ca"}, Data: map[string][]byte{"ca.crt": []byte("x")}})
			}
			c := newMongoDBStrategyTestClient(t, objs...)
			r := &BackupJobReconciler{Client: c, Scheme: c.Scheme()}
			mdbBackup := &psmdbtypes.PerconaServerMongoDBBackup{
				ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "op-bk"},
				Status:     psmdbtypes.PerconaServerMongoDBBackupStatus{State: psmdbtypes.StateReady, Destination: "s3://cozybkt/tenant/src/2026-12-01T00:00:00Z"},
			}
			artefact, err := r.createMongoDBBackupArtifact(context.Background(), job, resolved, mdbBackup, rendered, "s3-storage", true)
			if err != nil {
				t.Fatalf("createMongoDBBackupArtifact: %v", err)
			}
			snap, err := unmarshalMongoDBBackupSnapshot(artefact.Status.UnderlyingResources)
			if err != nil || snap == nil || snap.Minio == nil {
				t.Fatalf("expected a minio snapshot, got %#v (%v)", snap, err)
			}
			if tc.caSecret != (snap.Minio.CABundle != nil) || tc.caSecret == snap.Minio.InsecureSkipTLSVerify {
				t.Errorf("snapshot must record the trust the driver injected, got caBundle=%#v insecureSkipTLSVerify=%v", snap.Minio.CABundle, snap.Minio.InsecureSkipTLSVerify)
			}
		})
	}
}

// TestMarshalMongoDBBackupSnapshot_LegacyNoFallback pins the other half of the
// gate: a legacy app (useSystemBucket=false) whose operator echoed no S3 must
// leave the snapshot S3 nil even though the shared cozy-default strategy now
// carries platform coordinates. Recording the platform bucket for an archive
// the tenant wrote to its own bucket would send restore to the wrong place.
func TestMarshalMongoDBBackupSnapshot_LegacyNoFallback(t *testing.T) {
	mdbBackup := &psmdbtypes.PerconaServerMongoDBBackup{
		Status: psmdbtypes.PerconaServerMongoDBBackupStatus{
			Destination: "s3://tenant-own-bucket/mongodb-src/2026-08-26T00:00:00Z",
			// S3 nil: operator echoed nothing, as on a legacy app whose storage
			// lives on the app CR.
		},
	}
	rendered := &strategyv1alpha1.MongoDBTemplate{
		Type: "logical",
		S3: &strategyv1alpha1.MongoDBStorageS3{
			Bucket:      "cozy-backups-PLATFORM",
			EndpointURL: "https://platform-s3.example",
		},
	}
	raw, err := marshalMongoDBBackupSnapshot(mdbBackup, rendered, "s3-storage", nil, false)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	snap, err := unmarshalMongoDBBackupSnapshot(raw)
	if err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if snap.S3 != nil {
		t.Fatalf("legacy snapshot must not adopt the platform coordinates; got %#v", snap.S3)
	}
	if snap.Destination != "s3://tenant-own-bucket/mongodb-src/2026-08-26T00:00:00Z" {
		t.Errorf("legacy destination must be preserved; got %q", snap.Destination)
	}
}

func TestUnmarshalMongoDBBackupSnapshot_Empty(t *testing.T) {
	snap, err := unmarshalMongoDBBackupSnapshot(nil)
	if err != nil || snap != nil {
		t.Fatalf("nil snapshot should decode to (nil,nil): snap=%v err=%v", snap, err)
	}
}

// ---------------------------------------------------------------------------
// resolveMongoDBBackupSource: live status preferred, snapshot fallback
// ---------------------------------------------------------------------------

func TestResolveMongoDBBackupSource_LivePreferred(t *testing.T) {
	liveBackup := &psmdbtypes.PerconaServerMongoDBBackup{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "op-backup"},
		Status: psmdbtypes.PerconaServerMongoDBBackupStatus{
			State:       psmdbtypes.StateReady,
			Type:        "logical",
			Destination: "s3://bkt/live/2026",
			S3:          &psmdbtypes.BackupStorageS3{Bucket: "bkt"},
		},
	}
	cozyBackup := &backupsv1alpha1.Backup{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "cozy-bk"},
		Spec: backupsv1alpha1.BackupSpec{
			DriverMetadata: map[string]string{
				psmdbBackupNameKey:  "op-backup",
				psmdbDestinationKey: "s3://bkt/stale/2020",
			},
		},
	}
	c := newMongoDBStrategyTestClient(t, liveBackup)
	r := &RestoreJobReconciler{Client: c, Recorder: record.NewFakeRecorder(10)}
	src, err := r.resolveMongoDBBackupSource(context.Background(), cozyBackup)
	if err != nil {
		t.Fatalf("resolveMongoDBBackupSource: %v", err)
	}
	if src.Destination != "s3://bkt/live/2026" {
		t.Errorf("expected live destination to win, got %q", src.Destination)
	}
}

func TestResolveMongoDBBackupSource_SnapshotFallback(t *testing.T) {
	// No live operator Backup CR seeded; a snapshot on the Cozystack Backup is
	// the only source of the destination.
	fps := true
	snapBackup := &psmdbtypes.PerconaServerMongoDBBackup{
		Status: psmdbtypes.PerconaServerMongoDBBackupStatus{
			Destination: "s3://bkt/snap/2026",
			S3:          &psmdbtypes.BackupStorageS3{Bucket: "bkt", ForcePathStyle: &fps},
		},
	}
	raw, err := marshalMongoDBBackupSnapshot(snapBackup, &strategyv1alpha1.MongoDBTemplate{Type: "logical"}, "s3-storage", nil, false)
	if err != nil {
		t.Fatalf("marshal snapshot: %v", err)
	}
	cozyBackup := &backupsv1alpha1.Backup{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "cozy-bk"},
		Spec: backupsv1alpha1.BackupSpec{
			DriverMetadata: map[string]string{psmdbBackupNameKey: "reaped-backup"},
		},
		Status: backupsv1alpha1.BackupStatus{UnderlyingResources: raw},
	}
	c := newMongoDBStrategyTestClient(t)
	r := &RestoreJobReconciler{Client: c, Recorder: record.NewFakeRecorder(10)}
	src, err := r.resolveMongoDBBackupSource(context.Background(), cozyBackup)
	if err != nil {
		t.Fatalf("resolveMongoDBBackupSource: %v", err)
	}
	if src.Destination != "s3://bkt/snap/2026" {
		t.Errorf("expected snapshot destination, got %q", src.Destination)
	}
	if src.S3 == nil || src.S3.Bucket != "bkt" {
		t.Errorf("expected snapshot S3 reused, got %#v", src.S3)
	}
}

// Backups taken before the driver injected a minio storage carry status.s3, and
// those taken since carry status.minio with no s3 block. A restore must rebuild
// the backupSource block of the generation it is handed, from the live operator
// CR and from the snapshot alike: the operator resolves the storage from
// whichever block is set, and a minio block is what carries the caBundle.
func TestResolveMongoDBBackupSource_BothStorageGenerations(t *testing.T) {
	oldS3 := &psmdbtypes.BackupStorageS3{Bucket: "cozy-backups", CredentialsSecret: "cozy-backups-creds", EndpointURL: "https://s3.example", InsecureSkipTLSVerify: true}
	newMinio := &psmdbtypes.BackupStorageMinio{
		Bucket: "cozy-backups", CredentialsSecret: "cozy-backups-creds", EndpointURL: "s3.example", Secure: true,
		CABundle: &psmdbtypes.SecretKeySelector{Name: "s3-ca", Key: "ca.crt"},
	}
	newMinioInsecure := &psmdbtypes.BackupStorageMinio{
		Bucket: "cozy-backups", CredentialsSecret: "cozy-backups-creds", EndpointURL: "s3.example", Secure: true, InsecureSkipTLSVerify: true,
	}
	for _, tc := range []struct {
		name  string
		s3    *psmdbtypes.BackupStorageS3
		minio *psmdbtypes.BackupStorageMinio
	}{
		{name: "backup taken on s3 storage", s3: oldS3},
		{name: "backup taken on minio storage with a CA", minio: newMinio},
		{name: "backup taken on minio storage with insecureSkipTLSVerify", minio: newMinioInsecure},
	} {
		status := psmdbtypes.PerconaServerMongoDBBackupStatus{
			State: psmdbtypes.StateReady, Type: "logical", Destination: "s3://cozy-backups/tenant/app1/2026",
			StorageName: "s3-storage", S3: tc.s3, Minio: tc.minio,
		}
		check := func(t *testing.T, src *psmdbtypes.BackupSource) {
			t.Helper()
			if tc.minio != nil {
				if src.S3 != nil || !reflect.DeepEqual(src.Minio, tc.minio) {
					t.Fatalf("want backupSource.minio %#v and no s3, got s3=%#v minio=%#v", tc.minio, src.S3, src.Minio)
				}
				return
			}
			if src.Minio != nil || !reflect.DeepEqual(src.S3, tc.s3) {
				t.Fatalf("want backupSource.s3 %#v and no minio, got s3=%#v minio=%#v", tc.s3, src.S3, src.Minio)
			}
		}
		raw, err := marshalMongoDBBackupSnapshot(&psmdbtypes.PerconaServerMongoDBBackup{Status: status}, &strategyv1alpha1.MongoDBTemplate{Type: "logical"}, "s3-storage", nil, true)
		if err != nil {
			t.Fatalf("marshal snapshot: %v", err)
		}
		cozyBackup := &backupsv1alpha1.Backup{
			ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "cozy-bk"},
			Spec:       backupsv1alpha1.BackupSpec{DriverMetadata: map[string]string{psmdbBackupNameKey: "op-backup"}},
			Status:     backupsv1alpha1.BackupStatus{UnderlyingResources: raw},
		}
		t.Run(tc.name+" from the live CR", func(t *testing.T) {
			live := &psmdbtypes.PerconaServerMongoDBBackup{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "op-backup"}, Status: status}
			c := newMongoDBStrategyTestClient(t, live)
			r := &RestoreJobReconciler{Client: c, Recorder: record.NewFakeRecorder(10)}
			src, err := r.resolveMongoDBBackupSource(context.Background(), cozyBackup)
			if err != nil {
				t.Fatalf("resolveMongoDBBackupSource: %v", err)
			}
			check(t, src)
		})
		t.Run(tc.name+" from the snapshot", func(t *testing.T) {
			c := newMongoDBStrategyTestClient(t)
			r := &RestoreJobReconciler{Client: c, Recorder: record.NewFakeRecorder(10)}
			src, err := r.resolveMongoDBBackupSource(context.Background(), cozyBackup)
			if err != nil {
				t.Fatalf("resolveMongoDBBackupSource: %v", err)
			}
			check(t, src)
		})
	}
}

func TestResolveMongoDBBackupSource_NoDestinationFails(t *testing.T) {

	cozyBackup := &backupsv1alpha1.Backup{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "cozy-bk"},
		Spec:       backupsv1alpha1.BackupSpec{DriverMetadata: map[string]string{}},
	}
	c := newMongoDBStrategyTestClient(t)
	r := &RestoreJobReconciler{Client: c, Recorder: record.NewFakeRecorder(10)}
	if _, err := r.resolveMongoDBBackupSource(context.Background(), cozyBackup); err == nil {
		t.Fatal("expected an error when no destination is resolvable")
	}
}

// A non-NotFound read error on the live operator Backup CR is transient (cache
// not yet synced, apiserver hiccup): resolveMongoDBBackupSource must wrap it in
// errTransientRestoreSource so the reconciler requeues instead of failing the
// RestoreJob — matching the backup path, which requeues the symmetric read
// error. A terminal snapshot fallback (no destination) must NOT carry the
// sentinel; TestResolveMongoDBBackupSource_NoDestinationFails pins that side.
func TestResolveMongoDBBackupSource_TransientLiveReadRequeues(t *testing.T) {
	cozyBackup := &backupsv1alpha1.Backup{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "cozy-bk"},
		Spec: backupsv1alpha1.BackupSpec{
			DriverMetadata: map[string]string{psmdbBackupNameKey: "op-backup"},
		},
	}
	s := runtime.NewScheme()
	_ = scheme.AddToScheme(s)
	_ = backupsv1alpha1.AddToScheme(s)
	_ = strategyv1alpha1.AddToScheme(s)
	_ = psmdbtypes.AddToScheme(s)
	_ = mongodbapp.AddToScheme(s)
	c := clientfake.NewClientBuilder().
		WithScheme(s).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*psmdbtypes.PerconaServerMongoDBBackup); ok {
					return apierrors.NewServiceUnavailable("apiserver hiccup")
				}
				return cl.Get(ctx, key, obj, opts...)
			},
		}).
		Build()
	r := &RestoreJobReconciler{Client: c, Recorder: record.NewFakeRecorder(10)}
	_, err := r.resolveMongoDBBackupSource(context.Background(), cozyBackup)
	if err == nil {
		t.Fatal("expected a transient error from the live-CR read, got nil")
	}
	if !errors.Is(err, errTransientRestoreSource) {
		t.Errorf("expected errTransientRestoreSource so the caller requeues, got %v", err)
	}
}

// ---------------------------------------------------------------------------
// createMongoDBBackupArtifact: driver-metadata + snapshot wiring
// ---------------------------------------------------------------------------

// TestCreateMongoDBBackupArtifact_ArtifactShape pins the producer side of the
// restore contract: the driver-metadata keys and the persisted snapshot that
// resolveMongoDBBackupSource reads back. Without this the producer/consumer
// seam is only exercised end-to-end in e2e — a key-name drift between writer
// and reader would pass every other unit test. Mirrors the MariaDB sibling
// TestCreateMariaDBBackupArtifact_ArtifactShape.
func TestCreateMongoDBBackupArtifact_ArtifactShape(t *testing.T) {
	apps := mongodbapp.GroupName
	resolved := &ResolvedBackupConfig{
		StrategyRef: corev1.TypedLocalObjectReference{Kind: "MongoDB", Name: "cozy-default-mongodb"},
		Parameters:  map[string]string{},
	}
	rendered := newRenderedMongoDBTemplate()

	t.Run("ready backup with destination populates metadata + artifact + snapshot", func(t *testing.T) {
		job := &backupsv1alpha1.BackupJob{
			ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "bj-ok"},
			Spec: backupsv1alpha1.BackupJobSpec{
				ApplicationRef: corev1.TypedLocalObjectReference{Kind: "MongoDB", Name: "mongodb-src", APIGroup: &apps},
			},
		}
		c := newMongoDBStrategyTestClient(t, job)
		r := &BackupJobReconciler{Client: c, Scheme: c.Scheme()}
		mdbBackup := &psmdbtypes.PerconaServerMongoDBBackup{
			ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "op-bk"},
			Status: psmdbtypes.PerconaServerMongoDBBackupStatus{
				State:       psmdbtypes.StateReady,
				Type:        "logical",
				Destination: "s3://bkt/mongodb-src/2026-08-05T00:00:00Z",
				S3:          &psmdbtypes.BackupStorageS3{Bucket: "bkt", CredentialsSecret: "mongodb-mongodb-src-s3-creds"},
			},
		}

		artefact, err := r.createMongoDBBackupArtifact(context.Background(), job, resolved, mdbBackup, rendered, "s3-storage", false)
		if err != nil {
			t.Fatalf("createMongoDBBackupArtifact: %v", err)
		}
		if got := artefact.Spec.DriverMetadata[psmdbBackupNameKey]; got != "op-bk" {
			t.Errorf("%s: got %q want op-bk", psmdbBackupNameKey, got)
		}
		if got := artefact.Spec.DriverMetadata[psmdbBackupNamespaceKey]; got != "tenant" {
			t.Errorf("%s: got %q want tenant", psmdbBackupNamespaceKey, got)
		}
		if got := artefact.Spec.DriverMetadata[psmdbDestinationKey]; got != mdbBackup.Status.Destination {
			t.Errorf("%s: got %q want %q", psmdbDestinationKey, got, mdbBackup.Status.Destination)
		}
		if artefact.Status.Phase != backupsv1alpha1.BackupPhaseReady {
			t.Errorf("Status.Phase: got %q want Ready", artefact.Status.Phase)
		}
		if artefact.Status.Artifact == nil || artefact.Status.Artifact.URI != mdbBackup.Status.Destination {
			t.Errorf("Status.Artifact.URI: got %#v want %q", artefact.Status.Artifact, mdbBackup.Status.Destination)
		}
		// The persisted snapshot must decode back to a usable backupSource —
		// this is exactly what resolveMongoDBBackupSource consumes on the
		// restore path when the operator Backup CR has been reaped.
		snap, err := unmarshalMongoDBBackupSnapshot(artefact.Status.UnderlyingResources)
		if err != nil {
			t.Fatalf("decode snapshot: %v", err)
		}
		if snap == nil || snap.Destination != mdbBackup.Status.Destination {
			t.Fatalf("snapshot destination round-trip: %#v", snap)
		}
		if snap.S3 == nil || snap.S3.CredentialsSecret != "mongodb-mongodb-src-s3-creds" {
			t.Errorf("snapshot S3 by-reference mismatch: %#v", snap.S3)
		}
	})

	t.Run("no destination leaves Artifact nil and omits destination key", func(t *testing.T) {
		job := &backupsv1alpha1.BackupJob{
			ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "bj-nodest"},
			Spec: backupsv1alpha1.BackupJobSpec{
				ApplicationRef: corev1.TypedLocalObjectReference{Kind: "MongoDB", Name: "mongodb-src", APIGroup: &apps},
			},
		}
		c := newMongoDBStrategyTestClient(t, job)
		r := &BackupJobReconciler{Client: c, Scheme: c.Scheme()}
		mdbBackup := &psmdbtypes.PerconaServerMongoDBBackup{
			ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "op-bk2"},
			Status:     psmdbtypes.PerconaServerMongoDBBackupStatus{State: psmdbtypes.StateReady},
		}

		artefact, err := r.createMongoDBBackupArtifact(context.Background(), job, resolved, mdbBackup, rendered, "s3-storage", false)
		if err != nil {
			t.Fatalf("createMongoDBBackupArtifact: %v", err)
		}
		if artefact.Status.Artifact != nil {
			t.Errorf("no destination must leave Status.Artifact nil; got %#v", artefact.Status.Artifact)
		}
		if _, ok := artefact.Spec.DriverMetadata[psmdbDestinationKey]; ok {
			t.Errorf("no destination must omit %s from driverMetadata", psmdbDestinationKey)
		}
	})
}

// ---------------------------------------------------------------------------
// System-bucket storage injection
// ---------------------------------------------------------------------------

// TestShouldInjectMongoDBSystemStorage pins the injection gate: inject only when
// the app opted into the system bucket AND the strategy carries S3 coordinates.
// The flag-false branch is the guarantee that a legacy app is never touched,
// regardless of what storage happens to be on the live cluster.
func TestShouldInjectMongoDBSystemStorage(t *testing.T) {
	s3 := &strategyv1alpha1.MongoDBStorageS3{Bucket: "b", EndpointURL: "https://s3"}
	cases := []struct {
		name            string
		useSystemBucket bool
		rendered        *strategyv1alpha1.MongoDBTemplate
		want            bool
	}{
		{
			name:            "useSystemBucket flow with strategy coordinates: inject",
			useSystemBucket: true,
			rendered:        &strategyv1alpha1.MongoDBTemplate{StorageName: "s3-storage", S3: s3},
			want:            true,
		},
		{
			name:            "legacy app (flag off): skip even when the shared strategy carries coordinates",
			useSystemBucket: false,
			rendered:        &strategyv1alpha1.MongoDBTemplate{StorageName: "s3-storage", S3: s3},
			want:            false,
		},
		{
			name:            "useSystemBucket flag but strategy carries no coordinates: skip (nothing to inject)",
			useSystemBucket: true,
			rendered:        &strategyv1alpha1.MongoDBTemplate{StorageName: "s3-storage"},
			want:            false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := shouldInjectMongoDBSystemStorage(tc.useSystemBucket, tc.rendered); got != tc.want {
				t.Fatalf("shouldInjectMongoDBSystemStorage = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestBuildMongoDBSystemStorageEntry pins the injected storage-entry shape: the
// {"type":"minio","minio":{…}} envelope, the endpoint split into the bare host
// minio-go takes plus secure, the empty-credentialsSecret default, the
// forcePathStyle omit-when-nil (a nil pointer must not surface as
// forcePathStyle:false the app never chose), and the CA-over-insecure rule.
func TestBuildMongoDBSystemStorageEntry(t *testing.T) {
	minioBlock := func(t *testing.T, s3 *strategyv1alpha1.MongoDBStorageS3) map[string]interface{} {
		t.Helper()
		entry, err := buildMongoDBSystemStorageEntry(s3)
		if err != nil {
			t.Fatalf("buildMongoDBSystemStorageEntry: %v", err)
		}
		if entry["type"] != "minio" {
			t.Fatalf("type = %v, want minio", entry["type"])
		}
		if _, ok := entry["s3"]; ok {
			t.Fatalf("a minio entry must not carry an s3 block: %#v", entry)
		}
		m, ok := entry["minio"].(map[string]interface{})
		if !ok {
			t.Fatalf("minio block is not a map: %#v", entry["minio"])
		}
		return m
	}

	t.Run("defaults credentialsSecret and omits forcePathStyle when nil", func(t *testing.T) {
		m := minioBlock(t, &strategyv1alpha1.MongoDBStorageS3{
			Bucket:      "sys-bucket",
			EndpointURL: "https://s3.example:8443",
			Region:      "us-east-1",
			Prefix:      "mongodb-src",
		})
		for _, k := range []string{"forcePathStyle", "caBundle"} {
			if _, present := m[k]; present {
				t.Errorf("%s must be omitted when the strategy leaves it unset; got %v", k, m[k])
			}
		}
		for k, want := range map[string]interface{}{
			"bucket":                "sys-bucket",
			"endpointUrl":           "s3.example:8443",
			"secure":                true,
			"region":                "us-east-1",
			"prefix":                "mongodb-src",
			"credentialsSecret":     "cozy-backups-creds",
			"insecureSkipTLSVerify": false,
		} {
			if m[k] != want {
				t.Errorf("minio[%q] = %v, want %v", k, m[k], want)
			}
		}
	})

	t.Run("honours explicit credentialsSecret and forcePathStyle", func(t *testing.T) {
		fps := true
		m := minioBlock(t, &strategyv1alpha1.MongoDBStorageS3{
			Bucket:            "b",
			EndpointURL:       "http://seaweedfs-s3.tenant-root.svc:8333",
			CredentialsSecret: "custom-creds",
			ForcePathStyle:    &fps,
		})
		if m["credentialsSecret"] != "custom-creds" {
			t.Errorf("credentialsSecret = %v, want custom-creds", m["credentialsSecret"])
		}
		if m["forcePathStyle"] != true {
			t.Errorf("forcePathStyle = %v, want true", m["forcePathStyle"])
		}
		if m["endpointUrl"] != "seaweedfs-s3.tenant-root.svc:8333" || m["secure"] != false {
			t.Errorf("an http endpoint must become host:port with secure=false, got endpointUrl=%v secure=%v", m["endpointUrl"], m["secure"])
		}
	})

	for _, tc := range []struct {
		name         string
		ca           string
		insecure     bool
		wantInsecure bool
	}{
		{name: "neither CA nor insecure", wantInsecure: false},
		{name: "insecure only", insecure: true, wantInsecure: true},
		{name: "CA only", ca: "s3-ca", wantInsecure: false},
		{name: "CA wins over insecure", ca: "s3-ca", insecure: true, wantInsecure: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := minioBlock(t, &strategyv1alpha1.MongoDBStorageS3{
				Bucket:                "b",
				EndpointURL:           "https://s3.example",
				InsecureSkipTLSVerify: tc.insecure,
				EndpointCASecretName:  tc.ca,
			})
			if m["insecureSkipTLSVerify"] != tc.wantInsecure {
				t.Errorf("insecureSkipTLSVerify = %v, want %v", m["insecureSkipTLSVerify"], tc.wantInsecure)
			}
			ca, present := m["caBundle"]
			if tc.ca == "" {
				if present {
					t.Errorf("caBundle must be omitted without a CA, got %v", ca)
				}
				return
			}
			want := map[string]interface{}{"name": tc.ca, "key": "ca.crt"}
			if !reflect.DeepEqual(ca, want) {
				t.Errorf("caBundle = %#v, want %#v", ca, want)
			}
		})
	}

	for _, endpoint := range []string{"ftp://s3.example", "https://", "https://s3.example/bucket-path", "https://s3.example/?x=1", "s3.example:9000/prefix", "s3.example?x=1"} {
		t.Run("refuses endpoint "+endpoint, func(t *testing.T) {
			if entry, err := buildMongoDBSystemStorageEntry(&strategyv1alpha1.MongoDBStorageS3{Bucket: "b", EndpointURL: endpoint}); err == nil {
				t.Fatalf("expected an error for %q, got %#v", endpoint, entry)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Test helpers
// ---------------------------------------------------------------------------

func newMongoDBStrategyTestClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	s := runtime.NewScheme()
	_ = scheme.AddToScheme(s)
	_ = backupsv1alpha1.AddToScheme(s)
	_ = strategyv1alpha1.AddToScheme(s)
	_ = psmdbtypes.AddToScheme(s)
	_ = mongodbapp.AddToScheme(s)
	return clientfake.NewClientBuilder().
		WithScheme(s).
		WithObjects(objs...).
		WithStatusSubresource(&backupsv1alpha1.BackupJob{}, &backupsv1alpha1.RestoreJob{}, &backupsv1alpha1.Backup{}, &batchv1.Job{}).
		Build()
}

func newMongoDBBackupJob(name, namespace string) *backupsv1alpha1.BackupJob {
	apps := mongodbapp.GroupName
	return &backupsv1alpha1.BackupJob{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: backupsv1alpha1.BackupJobSpec{
			ApplicationRef: corev1.TypedLocalObjectReference{
				Kind: "MongoDB", Name: "mongodb-src", APIGroup: &apps,
			},
		},
	}
}

func newMongoDBRestoreJob(name, namespace string) *backupsv1alpha1.RestoreJob {
	return &backupsv1alpha1.RestoreJob{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: backupsv1alpha1.RestoreJobSpec{
			BackupRef: corev1.LocalObjectReference{Name: "src-backup"},
		},
	}
}

func newRenderedMongoDBTemplate() *strategyv1alpha1.MongoDBTemplate {
	return &strategyv1alpha1.MongoDBTemplate{
		StorageName:     "s3-storage",
		Type:            "logical",
		CompressionType: "gzip",
	}
}

// ---------------------------------------------------------------------------
// Strategy rendering
// ---------------------------------------------------------------------------

// The strategy prefix reaches the CR as a literal Go template
// ("<ns>/<app>") and renderMongoDBTemplate is what turns it into a per-tenant
// path at BackupJob time. That resolution is the only thing keeping two tenants'
// dumps apart inside one shared bucket, so pin it: an unrendered prefix would
// collide every tenant under the same path. Mirrors the CNPG/FoundationDB
// sibling render tests.
func TestRenderMongoDBTemplate_TemplatingApplicationName(t *testing.T) {
	tmpl := strategyv1alpha1.MongoDBTemplate{
		StorageName: "s3-storage",
		Type:        "logical",
		S3: &strategyv1alpha1.MongoDBStorageS3{
			Bucket:            "cozy-backups",
			EndpointURL:       "https://s3.example",
			Prefix:            "{{ .Application.metadata.namespace }}/{{ .Application.metadata.name }}",
			CredentialsSecret: "cozy-backups-creds",
		},
	}
	app := &mongodbapp.MongoDB{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-x", Name: "mongo-y"}}

	got, err := renderMongoDBTemplate(tmpl, app, nil)
	if err != nil {
		t.Fatalf("renderMongoDBTemplate: %v", err)
	}
	if got.S3 == nil {
		t.Fatalf("rendered S3 is nil")
	}
	if got.S3.Prefix != "tenant-x/mongo-y" {
		t.Errorf("prefix not templated per application: got %q want tenant-x/mongo-y", got.S3.Prefix)
	}
	// The non-templated coordinates must pass through untouched.
	if got.S3.Bucket != "cozy-backups" || got.S3.CredentialsSecret != "cozy-backups-creds" {
		t.Errorf("static coordinates altered: %#v", got.S3)
	}
}

// ---------------------------------------------------------------------------
// System-bucket storage injection (BackupJob path)
// ---------------------------------------------------------------------------

// The injection is what makes the useSystemBucket flow work: the app chart omits
// the storage, so reconcileMongoDB SSA-injects it and must read the precondition
// off the post-apply cluster (cluster = injected), not the pre-apply one it
// Got. This pins that within a single reconcile: with a live cluster that has
// backups enabled but no storage declared, the reconcile must inject, pass the
// precondition, and create the operator Backup CR. Drop the reassignment and the
// precondition reads the pre-apply cluster, fails, and no Backup is created.
func TestReconcileMongoDB_InjectsSystemStorageBeforePrecondition(t *testing.T) {
	apps := mongodbapp.GroupName
	strategyGroup := strategyv1alpha1.GroupVersion.Group
	now := metav1.Now()

	job := &backupsv1alpha1.BackupJob{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "bj-inj"},
		Spec: backupsv1alpha1.BackupJobSpec{
			ApplicationRef: corev1.TypedLocalObjectReference{Kind: "MongoDB", Name: "app1", APIGroup: &apps},
		},
		Status: backupsv1alpha1.BackupJobStatus{StartedAt: &now},
	}
	strategy := &strategyv1alpha1.MongoDB{
		ObjectMeta: metav1.ObjectMeta{Name: "cozy-default-mongodb"},
		Spec: strategyv1alpha1.MongoDBSpec{Template: strategyv1alpha1.MongoDBTemplate{
			StorageName: "s3-storage",
			Type:        "logical",
			S3: &strategyv1alpha1.MongoDBStorageS3{
				Bucket:            "cozy-backups",
				EndpointURL:       "https://s3.example",
				Prefix:            "{{ .Application.metadata.namespace }}/{{ .Application.metadata.name }}",
				CredentialsSecret: "cozy-backups-creds",
			},
		}},
	}
	app := &mongodbapp.MongoDB{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "app1"},
		Spec:       mongodbapp.MongoDBSpec{Backup: mongodbapp.MongoDBBackupSpec{UseSystemBucket: true}},
	}
	// Live cluster: backups enabled (agents run) but storage NOT declared — the
	// exact state the chart leaves on the useSystemBucket flow.
	cluster := &psmdbtypes.PerconaServerMongoDB{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "mongodb-app1"},
		Spec: psmdbtypes.PerconaServerMongoDBSpec{
			Backup:  psmdbtypes.PerconaServerMongoDBBackupConfig{Enabled: true},
			Secrets: &psmdbtypes.PerconaServerMongoDBSecrets{SSL: "mongodb-app1-ssl"},
		},
		Status: psmdbtypes.PerconaServerMongoDBStatus{State: psmdbtypes.StateReady, BackupVersion: "2.15.0", Conditions: []psmdbtypes.PerconaServerMongoDBCondition{{Type: psmdbtypes.ConditionPBMReady, Status: "True"}}},
	}

	c := newMongoDBStrategyTestClient(t, job, strategy, app, cluster)
	r := &BackupJobReconciler{Client: c, Scheme: c.Scheme()}

	resolved := &ResolvedBackupConfig{
		StrategyRef: corev1.TypedLocalObjectReference{APIGroup: &strategyGroup, Kind: strategyv1alpha1.MongoDBStrategyKind, Name: "cozy-default-mongodb"},
		Parameters:  map[string]string{},
	}

	// First pass: the storage is freshly injected, so the driver requeues rather
	// than minting the Backup CR in the same reconcile (see the injection-race
	// note in reconcileMongoDB). The apply is persisted onto the live cluster.
	res, err := r.reconcileMongoDB(context.Background(), job.DeepCopy(), resolved)
	if err != nil {
		t.Fatalf("reconcileMongoDB pass 1: %v", err)
	}
	if res.RequeueAfter == 0 {
		t.Fatalf("expected a requeue after the first injection, got %+v", res)
	}
	list := &psmdbtypes.PerconaServerMongoDBBackupList{}
	if err := c.List(context.Background(), list, client.InNamespace("tenant")); err != nil {
		t.Fatalf("list operator backups: %v", err)
	}
	if len(list.Items) != 0 {
		t.Fatalf("no operator Backup should be minted before the requeue, got %d", len(list.Items))
	}
	got := &psmdbtypes.PerconaServerMongoDB{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: "mongodb-app1"}, got); err != nil {
		t.Fatalf("get cluster: %v", err)
	}
	if got.Spec.Secrets == nil || got.Spec.Secrets.SSL != "mongodb-app1-ssl" {
		t.Fatal("storage injection must preserve the target's TLS Secret")
	}
	entry, ok := got.Spec.Backup.Storages["s3-storage"]
	if !ok {
		t.Fatalf("expected injected s3-storage on the cluster, got %#v", got.Spec.Backup.Storages)
	}
	// The whole entry must reach the cluster, the prefix above all: it is the
	// only thing separating two tenants' archives inside the one shared bucket.
	var persistedEntry struct {
		Type  string `json:"type"`
		Minio struct {
			Bucket            string `json:"bucket"`
			EndpointURL       string `json:"endpointUrl"`
			Secure            bool   `json:"secure"`
			Prefix            string `json:"prefix"`
			CredentialsSecret string `json:"credentialsSecret"`
		} `json:"minio"`
	}
	if err := json.Unmarshal(entry.Raw, &persistedEntry); err != nil {
		t.Fatalf("decode injected entry %s: %v", entry.Raw, err)
	}
	if persistedEntry.Type != "minio" || persistedEntry.Minio.Bucket != "cozy-backups" || persistedEntry.Minio.EndpointURL != "s3.example" || !persistedEntry.Minio.Secure ||
		persistedEntry.Minio.CredentialsSecret != "cozy-backups-creds" || persistedEntry.Minio.Prefix != "tenant/app1" {
		t.Errorf("injected entry must carry the strategy coordinates with the per-application prefix resolved, got %s", entry.Raw)
	}

	// Second pass: the cluster already declares the storage (the operator cache
	// has had a poll to observe it), so the precondition passes off the injected
	// storage and the operator Backup CR is minted. Re-fetch the BackupJob first —
	// pass 1 wrote its Ready=False condition, so a stale copy would conflict.
	fresh := &backupsv1alpha1.BackupJob{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: "bj-inj"}, fresh); err != nil {
		t.Fatalf("re-get job: %v", err)
	}
	res, err = r.reconcileMongoDB(context.Background(), fresh, resolved)
	if err != nil {
		t.Fatalf("reconcileMongoDB pass 2: %v", err)
	}
	if res.RequeueAfter == 0 {
		t.Fatalf("expected a poll requeue while the operator Backup runs, got %+v", res)
	}
	if err := c.List(context.Background(), list, client.InNamespace("tenant")); err != nil {
		t.Fatalf("list operator backups: %v", err)
	}
	if len(list.Items) != 1 {
		t.Fatalf("expected the injected storage to let the precondition pass and create 1 operator Backup, got %d", len(list.Items))
	}
}

// mongodbInjectFixture builds the four objects reconcileMongoDB needs to reach
// the injection point on the useSystemBucket flow, parameterised on the live
// cluster's backup.enabled.
func mongodbInjectFixture(enabled bool) (*backupsv1alpha1.BackupJob, *strategyv1alpha1.MongoDB, *mongodbapp.MongoDB, *psmdbtypes.PerconaServerMongoDB, *ResolvedBackupConfig) {
	apps := mongodbapp.GroupName
	strategyGroup := strategyv1alpha1.GroupVersion.Group
	now := metav1.Now()
	job := &backupsv1alpha1.BackupJob{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "bj-inj"},
		Spec: backupsv1alpha1.BackupJobSpec{
			ApplicationRef: corev1.TypedLocalObjectReference{Kind: "MongoDB", Name: "app1", APIGroup: &apps},
		},
		Status: backupsv1alpha1.BackupJobStatus{StartedAt: &now},
	}
	strategy := &strategyv1alpha1.MongoDB{
		ObjectMeta: metav1.ObjectMeta{Name: "cozy-default-mongodb"},
		Spec: strategyv1alpha1.MongoDBSpec{Template: strategyv1alpha1.MongoDBTemplate{
			StorageName: "s3-storage",
			Type:        "logical",
			S3: &strategyv1alpha1.MongoDBStorageS3{
				Bucket: "cozy-backups", EndpointURL: "https://s3.example",
				Prefix: "{{ .Application.metadata.namespace }}/{{ .Application.metadata.name }}", CredentialsSecret: "cozy-backups-creds",
			},
		}},
	}
	app := &mongodbapp.MongoDB{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "app1"},
		Spec:       mongodbapp.MongoDBSpec{Backup: mongodbapp.MongoDBBackupSpec{UseSystemBucket: true}},
	}
	cluster := &psmdbtypes.PerconaServerMongoDB{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "mongodb-app1"},
		Spec:       psmdbtypes.PerconaServerMongoDBSpec{Backup: psmdbtypes.PerconaServerMongoDBBackupConfig{Enabled: enabled}},
		Status:     psmdbtypes.PerconaServerMongoDBStatus{State: psmdbtypes.StateReady, BackupVersion: "2.15.0", Conditions: []psmdbtypes.PerconaServerMongoDBCondition{{Type: psmdbtypes.ConditionPBMReady, Status: "True"}}},
	}
	resolved := &ResolvedBackupConfig{
		StrategyRef: corev1.TypedLocalObjectReference{APIGroup: &strategyGroup, Kind: strategyv1alpha1.MongoDBStrategyKind, Name: "cozy-default-mongodb"},
		Parameters:  map[string]string{},
	}
	return job, strategy, app, cluster, resolved
}

// The first BackupJob of a useSystemBucket app injects the storage; the psmdb
// operator resolves it from a cached cluster read when it services the Backup
// CR, so minting the CR in the same pass races that cache and can latch it at
// State=error. The driver must requeue after a fresh injection instead of
// minting, giving the cache a poll to observe the storage.
func TestReconcileMongoDB_FirstInjectionRequeuesBeforeMinting(t *testing.T) {
	// Fixture seeds a cluster with backups enabled and NO storage declared.
	job, strategy, app, cluster, resolved := mongodbInjectFixture(true)
	c := newMongoDBStrategyTestClient(t, job, strategy, app, cluster)
	r := &BackupJobReconciler{Client: c, Scheme: c.Scheme()}

	res, err := r.reconcileMongoDB(context.Background(), job.DeepCopy(), resolved)
	if err != nil {
		t.Fatalf("reconcileMongoDB: %v", err)
	}
	if res.RequeueAfter == 0 {
		t.Fatalf("expected a requeue after the first injection, got %+v", res)
	}
	// No operator Backup CR minted yet — that waits for the next pass.
	list := &psmdbtypes.PerconaServerMongoDBBackupList{}
	if err := c.List(context.Background(), list, client.InNamespace("tenant")); err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(list.Items) != 0 {
		t.Errorf("no operator Backup should be created in the same pass as a fresh injection, got %d", len(list.Items))
	}
	// The wait is named on the BackupJob, not silent: a Ready=False condition with
	// the injection reason so the pause is visible in kubectl describe.
	persisted := &backupsv1alpha1.BackupJob{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: job.Name}, persisted); err != nil {
		t.Fatalf("get job: %v", err)
	}
	cond := apimeta.FindStatusCondition(persisted.Status.Conditions, "Ready")
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != "PerconaServerMongoDBStorageInjected" {
		t.Errorf("expected Ready=False with reason PerconaServerMongoDBStorageInjected, got %+v", cond)
	}
}

// The operator mounts the caBundle Secret into every replica set Pod through a
// projected volume that is not optional, so the driver must not inject a
// caBundle naming a Secret that does not exist or lacks ca.crt: the rolled Pod
// would sit in ContainerCreating. Once the Secret is in place the injected
// minio storage carries it and verification stays on. A strategy that also
// opts into insecureSkipTLSVerify gets skip-verify where the Secret is
// missing, as the other engines' strategy Pods do, instead of a wait.
func TestReconcileMongoDB_EndpointCASecretGatesInjection(t *testing.T) {
	caSecret := func(data map[string][]byte) *corev1.Secret {
		return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "s3-ca"}, Data: data}
	}
	for _, tc := range []struct {
		name       string
		secret     *corev1.Secret
		insecure   bool
		wantReason string
		wantCA     bool
	}{
		{name: "Secret missing", wantReason: "EndpointCASecretMissing"},
		{name: "Secret without ca.crt", secret: caSecret(map[string][]byte{"tls.crt": []byte("x")}), wantReason: "EndpointCASecretMissing"},
		{name: "Secret present", secret: caSecret(map[string][]byte{"ca.crt": []byte("x")}), wantReason: "PerconaServerMongoDBStorageInjected", wantCA: true},
		{name: "Secret present, skip-verify too", secret: caSecret(map[string][]byte{"ca.crt": []byte("x")}), insecure: true, wantReason: "PerconaServerMongoDBStorageInjected", wantCA: true},
		{name: "Secret missing, skip-verify too", insecure: true, wantReason: "PerconaServerMongoDBStorageInjected"},
		{name: "Secret without ca.crt, skip-verify too", secret: caSecret(map[string][]byte{"tls.crt": []byte("x")}), insecure: true, wantReason: "PerconaServerMongoDBStorageInjected"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job, strategy, app, cluster, resolved := mongodbInjectFixture(true)
			strategy.Spec.Template.S3.EndpointCASecretName = "s3-ca"
			strategy.Spec.Template.S3.InsecureSkipTLSVerify = tc.insecure
			objs := []client.Object{job, strategy, app, cluster}
			if tc.secret != nil {
				objs = append(objs, tc.secret)
			}
			c := newMongoDBStrategyTestClient(t, objs...)
			r := &BackupJobReconciler{Client: c, Scheme: c.Scheme()}

			res, err := r.reconcileMongoDB(context.Background(), job.DeepCopy(), resolved)
			if err != nil {
				t.Fatalf("reconcileMongoDB: %v", err)
			}
			if res.RequeueAfter == 0 {
				t.Fatalf("expected a named wait, got %+v", res)
			}
			persisted := &backupsv1alpha1.BackupJob{}
			if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: job.Name}, persisted); err != nil {
				t.Fatalf("get job: %v", err)
			}
			if cond := apimeta.FindStatusCondition(persisted.Status.Conditions, "Ready"); cond == nil || cond.Reason != tc.wantReason {
				t.Fatalf("expected Ready=False %s, got %+v", tc.wantReason, cond)
			}
			got := &psmdbtypes.PerconaServerMongoDB{}
			if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: "mongodb-app1"}, got); err != nil {
				t.Fatalf("get cluster: %v", err)
			}
			entry, injected := got.Spec.Backup.Storages["s3-storage"]
			if tc.wantReason == "EndpointCASecretMissing" {
				if injected {
					t.Fatalf("no storage may be injected while the CA Secret cannot back it, got %s", entry.Raw)
				}
				return
			}
			var persistedEntry struct {
				Type  string `json:"type"`
				Minio struct {
					InsecureSkipTLSVerify bool                          `json:"insecureSkipTLSVerify"`
					CABundle              *psmdbtypes.SecretKeySelector `json:"caBundle"`
				} `json:"minio"`
			}
			if err := json.Unmarshal(entry.Raw, &persistedEntry); err != nil {
				t.Fatalf("decode injected entry %s: %v", entry.Raw, err)
			}
			if persistedEntry.Type != "minio" {
				t.Fatalf("expected a minio entry, got %s", entry.Raw)
			}
			if tc.wantCA && (persistedEntry.Minio.CABundle == nil ||
				*persistedEntry.Minio.CABundle != (psmdbtypes.SecretKeySelector{Name: "s3-ca", Key: "ca.crt"}) || persistedEntry.Minio.InsecureSkipTLSVerify) {
				t.Errorf("injected entry must carry the CA and keep verification on, got %s", entry.Raw)
			}
			if !tc.wantCA && (persistedEntry.Minio.CABundle != nil || !persistedEntry.Minio.InsecureSkipTLSVerify) {
				t.Errorf("injected entry must name no missing CA and skip verification, got %s", entry.Raw)
			}
		})
	}
}

// An endpoint the minio storage cannot address never becomes valid on retry,
// so the BackupJob fails at once with a reason naming it, and nothing is
// injected.
func TestReconcileMongoDB_EndpointWithPathFailsAtOnce(t *testing.T) {
	job, strategy, app, cluster, resolved := mongodbInjectFixture(true)
	strategy.Spec.Template.S3.EndpointURL = "https://s3.example/minio"
	c := newMongoDBStrategyTestClient(t, job, strategy, app, cluster)
	r := &BackupJobReconciler{Client: c, Scheme: c.Scheme()}

	if _, err := r.reconcileMongoDB(context.Background(), job.DeepCopy(), resolved); err != nil {
		t.Fatalf("reconcileMongoDB: %v", err)
	}
	persisted := &backupsv1alpha1.BackupJob{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: job.Name}, persisted); err != nil {
		t.Fatalf("get job: %v", err)
	}
	cond := apimeta.FindStatusCondition(persisted.Status.Conditions, "Ready")
	if persisted.Status.Phase != backupsv1alpha1.BackupJobPhaseFailed || cond == nil || cond.Reason != psmdbReasonEndpointUnsupported ||
		!strings.Contains(cond.Message, "https://s3.example/minio") {
		t.Fatalf("expected Failed with %s naming the endpoint, got phase %q, %+v", psmdbReasonEndpointUnsupported, persisted.Status.Phase, cond)
	}
	got := &psmdbtypes.PerconaServerMongoDB{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: "mongodb-app1"}, got); err != nil {
		t.Fatalf("get cluster: %v", err)
	}
	if entry, injected := got.Spec.Backup.Storages["s3-storage"]; injected {
		t.Fatalf("nothing may be injected for an endpoint the storage cannot address, got %s", entry.Raw)
	}
}

// A minio storage injected into a cluster whose backup agents predate it leaves
// them failing their storage check and the cluster initializing until its
// release renders a newer PBM, so the driver holds the job instead, and holds
// it as well while the version is unreported or unparsable.
func TestReconcileMongoDB_OldBackupAgentGatesInjection(t *testing.T) {
	for _, tc := range []struct {
		backupVersion string
		wantReason    string
	}{
		{backupVersion: "2.11.0", wantReason: psmdbReasonBackupAgentTooOld},
		{backupVersion: "2.12.0", wantReason: "PerconaServerMongoDBStorageInjected"},
		{backupVersion: "2.15.0", wantReason: "PerconaServerMongoDBStorageInjected"},
		{backupVersion: "", wantReason: psmdbReasonBackupAgentTooOld},
		{backupVersion: "unknown", wantReason: psmdbReasonBackupAgentTooOld},
	} {
		t.Run("pbm "+tc.backupVersion, func(t *testing.T) {
			job, strategy, app, cluster, resolved := mongodbInjectFixture(true)
			cluster.Status.BackupVersion = tc.backupVersion
			c := newMongoDBStrategyTestClient(t, job, strategy, app, cluster)
			r := &BackupJobReconciler{Client: c, Scheme: c.Scheme()}

			res, err := r.reconcileMongoDB(context.Background(), job.DeepCopy(), resolved)
			if err != nil {
				t.Fatalf("reconcileMongoDB: %v", err)
			}
			if res.RequeueAfter == 0 {
				t.Fatalf("expected a named wait, got %+v", res)
			}
			persisted := &backupsv1alpha1.BackupJob{}
			if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: job.Name}, persisted); err != nil {
				t.Fatalf("get job: %v", err)
			}
			if cond := apimeta.FindStatusCondition(persisted.Status.Conditions, "Ready"); cond == nil || cond.Reason != tc.wantReason {
				t.Fatalf("expected Ready=False %s, got %+v", tc.wantReason, cond)
			}
			got := &psmdbtypes.PerconaServerMongoDB{}
			if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: "mongodb-app1"}, got); err != nil {
				t.Fatalf("get cluster: %v", err)
			}
			if _, injected := got.Spec.Backup.Storages["s3-storage"]; injected == (tc.wantReason == psmdbReasonBackupAgentTooOld) {
				t.Errorf("pbm %q: storage injected=%v", tc.backupVersion, injected)
			}
		})
	}
}

// A cluster that can never service a backup (backup.enabled=false) must not be
// mutated: injection is gated on Enabled so the disabled cluster fails the
// precondition on the enabled check without the driver having written storage
// onto it.
func TestReconcileMongoDB_DisabledClusterNotMutated(t *testing.T) {
	job, strategy, app, cluster, resolved := mongodbInjectFixture(false)
	c := newMongoDBStrategyTestClient(t, job, strategy, app, cluster)
	r := &BackupJobReconciler{Client: c, Scheme: c.Scheme()}

	res, err := r.reconcileMongoDB(context.Background(), job.DeepCopy(), resolved)
	if err != nil {
		t.Fatalf("reconcileMongoDB: %v", err)
	}
	if res.RequeueAfter == 0 {
		t.Fatalf("expected a waiting requeue for a disabled cluster, got %+v", res)
	}
	got := &psmdbtypes.PerconaServerMongoDB{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: "mongodb-app1"}, got); err != nil {
		t.Fatalf("get cluster: %v", err)
	}
	if len(got.Spec.Backup.Storages) != 0 {
		t.Errorf("disabled cluster must not be injected, got storages %#v", got.Spec.Backup.Storages)
	}
	list := &psmdbtypes.PerconaServerMongoDBBackupList{}
	if err := c.List(context.Background(), list, client.InNamespace("tenant")); err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(list.Items) != 0 {
		t.Errorf("no operator Backup should be created for a disabled cluster, got %d", len(list.Items))
	}
}

// A server-side apply that fails transiently (apiserver hiccup, operator
// conflict) must requeue with backoff, not fail the BackupJob terminally. Before
// the fix the injection error went straight to markBackupJobFailed, so one
// transient apply killed the backup.
func TestReconcileMongoDB_InjectApplyErrorRequeues(t *testing.T) {
	job, strategy, app, cluster, resolved := mongodbInjectFixture(true)

	s := runtime.NewScheme()
	_ = scheme.AddToScheme(s)
	_ = backupsv1alpha1.AddToScheme(s)
	_ = strategyv1alpha1.AddToScheme(s)
	_ = psmdbtypes.AddToScheme(s)
	_ = mongodbapp.AddToScheme(s)
	c := clientfake.NewClientBuilder().
		WithScheme(s).
		WithObjects(job, strategy, app, cluster).
		WithStatusSubresource(&backupsv1alpha1.BackupJob{}).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if _, ok := obj.(*psmdbtypes.PerconaServerMongoDB); ok {
					return apierrors.NewConflict(schema.GroupResource{Group: "psmdb.percona.com", Resource: "perconaservermongodbs"}, obj.GetName(), errors.New("racing the operator"))
				}
				return cl.Patch(ctx, obj, patch, opts...)
			},
		}).
		Build()
	r := &BackupJobReconciler{Client: c, Scheme: c.Scheme()}

	_, err := r.reconcileMongoDB(context.Background(), job.DeepCopy(), resolved)
	if err == nil {
		t.Fatal("expected a transient error so the caller requeues, got nil")
	}
	// The BackupJob must NOT be marked Failed by a transient apply error.
	persisted := &backupsv1alpha1.BackupJob{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: "bj-inj"}, persisted); err != nil {
		t.Fatalf("get job: %v", err)
	}
	if persisted.Status.Phase == backupsv1alpha1.BackupJobPhaseFailed {
		t.Errorf("a transient inject error must not fail the BackupJob terminally")
	}
}

// resolveMongoDBBackupSource must fill an S3 block the live operator status
// omits from the snapshot: on the useSystemBucket flow the operator can report
// status.destination with status.s3 empty (the storage was injected, not
// declared), and without the coordinates the restore has nothing to authenticate
// or address the archive with. Neither prior test covers a live CR whose
// destination is set but whose S3 is nil.
func TestResolveMongoDBBackupSource_LiveMissingS3BackfillsFromSnapshot(t *testing.T) {
	liveBackup := &psmdbtypes.PerconaServerMongoDBBackup{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "op-backup"},
		Status: psmdbtypes.PerconaServerMongoDBBackupStatus{
			State:       psmdbtypes.StateReady,
			Type:        "logical",
			Destination: "s3://cozy-backups/tenant/app1/2026",
			// S3 intentionally nil: the operator echoed a destination only.
		},
	}
	snapBackup := &psmdbtypes.PerconaServerMongoDBBackup{
		Status: psmdbtypes.PerconaServerMongoDBBackupStatus{
			Destination: "s3://cozy-backups/tenant/app1/2026",
			S3:          &psmdbtypes.BackupStorageS3{Bucket: "cozy-backups", CredentialsSecret: "cozy-backups-creds", EndpointURL: "https://s3.example"},
		},
	}
	raw, err := marshalMongoDBBackupSnapshot(snapBackup, &strategyv1alpha1.MongoDBTemplate{Type: "logical"}, "s3-storage", nil, false)
	if err != nil {
		t.Fatalf("marshal snapshot: %v", err)
	}
	cozyBackup := &backupsv1alpha1.Backup{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "cozy-bk"},
		Spec: backupsv1alpha1.BackupSpec{
			DriverMetadata: map[string]string{psmdbBackupNameKey: "op-backup"},
		},
		Status: backupsv1alpha1.BackupStatus{UnderlyingResources: raw},
	}
	c := newMongoDBStrategyTestClient(t, liveBackup)
	r := &RestoreJobReconciler{Client: c, Recorder: record.NewFakeRecorder(10)}
	src, err := r.resolveMongoDBBackupSource(context.Background(), cozyBackup)
	if err != nil {
		t.Fatalf("resolveMongoDBBackupSource: %v", err)
	}
	if src.Destination != "s3://cozy-backups/tenant/app1/2026" {
		t.Errorf("expected live destination, got %q", src.Destination)
	}
	if src.S3 == nil {
		t.Fatalf("expected S3 backfilled from snapshot, got nil (restore would have no coordinates)")
	}
	if src.S3.CredentialsSecret != "cozy-backups-creds" || src.S3.Bucket != "cozy-backups" {
		t.Errorf("expected snapshot S3 coordinates, got %#v", src.S3)
	}
}

// ---------------------------------------------------------------------------
// System-bucket archive cleanup (retention)
// ---------------------------------------------------------------------------

func TestCleanupMongoDBBackup(t *testing.T) {
	md := map[string]string{psmdbBackupNameKey: "op-bk"}
	newBackup := func(ann map[string]string) *backupsv1alpha1.Backup {
		return &backupsv1alpha1.Backup{
			ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "cozy-bk", Annotations: ann},
			Spec:       backupsv1alpha1.BackupSpec{DriverMetadata: md},
		}
	}
	// The delete-backup finalizer is the ownership marker: present = the driver
	// owns the shared-bucket archive; absent = legacy (tenant bucket).
	opBackup := func(finalized bool) *psmdbtypes.PerconaServerMongoDBBackup {
		b := &psmdbtypes.PerconaServerMongoDBBackup{
			ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "op-bk"},
		}
		if finalized {
			b.Finalizers = []string{psmdbDeleteBackupFinalizer}
		}
		return b
	}
	liveNamespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant"}}
	getOp := func(t *testing.T, c client.Client) *psmdbtypes.PerconaServerMongoDBBackup {
		got := &psmdbtypes.PerconaServerMongoDBBackup{}
		if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: "op-bk"}, got); err != nil {
			t.Fatalf("get operator CR: %v", err)
		}
		return got
	}

	t.Run("legacy backup (no finalizer) is a no-op", func(t *testing.T) {
		c := newMongoDBStrategyTestClient(t, opBackup(false), liveNamespace)
		r := &BackupReconciler{Client: c}
		res, err := r.cleanupMongoDBBackup(context.Background(), newBackup(nil))
		if err != nil || res.RequeueAfter != 0 {
			t.Fatalf("legacy cleanup must be a no-op, got res=%+v err=%v", res, err)
		}
		if !getOp(t, c).DeletionTimestamp.IsZero() {
			t.Errorf("legacy cleanup must not delete the operator CR")
		}
	})

	t.Run("owned archive deletes the operator CR and waits", func(t *testing.T) {
		c := newMongoDBStrategyTestClient(t, opBackup(true), liveNamespace)
		r := &BackupReconciler{Client: c}
		res, err := r.cleanupMongoDBBackup(context.Background(), newBackup(nil))
		if err != nil {
			t.Fatalf("cleanupMongoDBBackup: %v", err)
		}
		if res.RequeueAfter == 0 {
			t.Fatalf("expected a requeue while the operator prunes the archive, got %+v", res)
		}
		// The finalizer holds the CR Terminating until the operator prunes; the
		// driver keeps its finalizer and waits, it does not strip it here.
		got := getOp(t, c)
		if got.DeletionTimestamp.IsZero() {
			t.Errorf("expected the operator CR to be marked for deletion")
		}
		if !controllerutil.ContainsFinalizer(got, psmdbDeleteBackupFinalizer) {
			t.Errorf("driver must keep the finalizer while waiting, so the operator can prune")
		}
	})

	t.Run("operator CR already gone releases", func(t *testing.T) {
		c := newMongoDBStrategyTestClient(t, liveNamespace)
		r := &BackupReconciler{Client: c}
		res, err := r.cleanupMongoDBBackup(context.Background(), newBackup(nil))
		if err != nil || res.RequeueAfter != 0 {
			t.Fatalf("a reaped operator CR must release, got res=%+v err=%v", res, err)
		}
	})

	t.Run("skip annotation strips the finalizer and releases", func(t *testing.T) {
		c := newMongoDBStrategyTestClient(t, opBackup(true), liveNamespace)
		r := &BackupReconciler{Client: c, Recorder: record.NewFakeRecorder(10)}
		res, err := r.cleanupMongoDBBackup(context.Background(), newBackup(map[string]string{psmdbSkipArtifactCleanupAnnotation: "true"}))
		if err != nil || res.RequeueAfter != 0 {
			t.Fatalf("skip annotation must release, got res=%+v err=%v", res, err)
		}
		// Releasing strips our finalizer so the CR can be reaped (in the fake
		// client, with no finalizer left, the best-effort delete removes it): the
		// escape hatch actually unwedges. Tolerate either "gone" or "present
		// without our finalizer".
		got := &psmdbtypes.PerconaServerMongoDBBackup{}
		err = c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: "op-bk"}, got)
		if err == nil && controllerutil.ContainsFinalizer(got, psmdbDeleteBackupFinalizer) {
			t.Errorf("release must strip the delete-backup finalizer; still present: %v", got.Finalizers)
		}
	})

	t.Run("terminating namespace strips the finalizer and releases (no wedge)", func(t *testing.T) {
		// No namespace object seeded → namespaceTerminating reports true, the
		// teardown case. The driver must not requeue forever waiting on an
		// operator that can no longer prune; it strips its finalizer and releases.
		c := newMongoDBStrategyTestClient(t, opBackup(true))
		r := &BackupReconciler{Client: c, Recorder: record.NewFakeRecorder(10)}
		res, err := r.cleanupMongoDBBackup(context.Background(), newBackup(nil))
		if err != nil || res.RequeueAfter != 0 {
			t.Fatalf("teardown must release, not wedge; got res=%+v err=%v", res, err)
		}
		got := &psmdbtypes.PerconaServerMongoDBBackup{}
		err = c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: "op-bk"}, got)
		if err == nil && controllerutil.ContainsFinalizer(got, psmdbDeleteBackupFinalizer) {
			t.Errorf("teardown must strip the finalizer so the namespace can finish; still present: %v", got.Finalizers)
		}
	})

	t.Run("terminating release uses the pre-read CR, not a second Get", func(t *testing.T) {
		// The terminating path hands the CR it already read and confirmed owned to
		// releaseMongoDBCleanup, so the strip is not gated on a second Get. Fail
		// every operator-CR Get after the first: cleanup's initial read succeeds
		// and confirms ownership, and the release must strip from the passed object
		// without re-reading. If the call site instead passed nil, the release
		// would re-Get (fail here) and skip the strip — no ArtifactNotDeleted Event.
		getN := 0
		s := runtime.NewScheme()
		_ = scheme.AddToScheme(s)
		_ = backupsv1alpha1.AddToScheme(s)
		_ = psmdbtypes.AddToScheme(s)
		c := clientfake.NewClientBuilder().
			WithScheme(s).
			WithObjects(opBackup(true)).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*psmdbtypes.PerconaServerMongoDBBackup); ok {
						getN++
						if getN > 1 {
							return apierrors.NewServiceUnavailable("read throttled after first")
						}
					}
					return cl.Get(ctx, key, obj, opts...)
				},
			}).
			Build()
		rec := record.NewFakeRecorder(10)
		r := &BackupReconciler{Client: c, Recorder: rec}
		// No Namespace object → namespaceTerminating reports true (teardown path).
		res, err := r.cleanupMongoDBBackup(context.Background(), newBackup(nil))
		if err != nil || res.RequeueAfter != 0 {
			t.Fatalf("teardown must release, got res=%+v err=%v", res, err)
		}
		select {
		case ev := <-rec.Events:
			if !strings.Contains(ev, "ArtifactNotDeleted") {
				t.Errorf("expected the owned-release event proving the pre-read CR was used, got %q", ev)
			}
		default:
			t.Errorf("expected an ArtifactNotDeleted event (pre-read CR used, strip ran), got none")
		}
	})

	// A client whose Get on the operator CR hard-fails the way a missing CRD or a
	// revoked verb does — NoKindMatchError / an arbitrary error — models the case
	// the escape hatch exists for. The annotation must free the Backup without
	// depending on that read, and a bare NoMatchError must be treated as "gone".
	failingGetClient := func(getErr error) client.Client {
		s := runtime.NewScheme()
		_ = scheme.AddToScheme(s)
		_ = backupsv1alpha1.AddToScheme(s)
		_ = psmdbtypes.AddToScheme(s)
		return clientfake.NewClientBuilder().
			WithScheme(s).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*psmdbtypes.PerconaServerMongoDBBackup); ok {
						return getErr
					}
					return cl.Get(ctx, key, obj, opts...)
				},
			}).
			Build()
	}
	noMatch := &apimeta.NoKindMatchError{GroupKind: schema.GroupKind{Group: "psmdb.percona.com", Kind: "PerconaServerMongoDBBackup"}}

	t.Run("skip annotation releases even when the operator CR is unreadable", func(t *testing.T) {
		// The verb is revoked (Forbidden): the escape hatch runs before the Get, so
		// it must still release rather than propagate the read error and wedge.
		c := failingGetClient(apierrors.NewForbidden(schema.GroupResource{Group: "psmdb.percona.com", Resource: "perconaservermongodbbackups"}, "op-bk", errors.New("rbac revoked")))
		rec := record.NewFakeRecorder(10)
		r := &BackupReconciler{Client: c, Recorder: rec}
		res, err := r.cleanupMongoDBBackup(context.Background(), newBackup(map[string]string{psmdbSkipArtifactCleanupAnnotation: "true"}))
		if err != nil || res.RequeueAfter != 0 {
			t.Fatalf("annotation must release despite an unreadable operator CR, got res=%+v err=%v", res, err)
		}
		// A CR that could not be read may still carry the finalizer, so the release
		// surfaces which object may be left stuck rather than a Debug line nobody sees.
		select {
		case ev := <-rec.Events:
			if !strings.Contains(ev, "FinalizerNotStripped") || !strings.Contains(ev, "op-bk") {
				t.Errorf("expected a FinalizerNotStripped event naming the unreadable CR, got %q", ev)
			}
		default:
			t.Errorf("expected a FinalizerNotStripped Warning for the unreadable CR, got none")
		}
	})

	t.Run("a missing CRD (NoMatchError) releases instead of wedging", func(t *testing.T) {
		c := failingGetClient(noMatch)
		r := &BackupReconciler{Client: c}
		res, err := r.cleanupMongoDBBackup(context.Background(), newBackup(nil))
		if err != nil || res.RequeueAfter != 0 {
			t.Fatalf("NoMatchError must be treated as gone and release, got res=%+v err=%v", res, err)
		}
	})

	// The annotation reaches releaseMongoDBCleanup before the ownership check, so
	// the release must itself refuse to touch a CR the driver does not own — the
	// legacy operator-side backup record is what a psmdb restore-by-name resolves
	// against, and the RBAC comment and docs both promise it is never deleted.
	t.Run("legacy backup with the skip annotation keeps its operator CR", func(t *testing.T) {
		c := newMongoDBStrategyTestClient(t, opBackup(false), liveNamespace)
		r := &BackupReconciler{Client: c, Recorder: record.NewFakeRecorder(10)}
		res, err := r.cleanupMongoDBBackup(context.Background(), newBackup(map[string]string{psmdbSkipArtifactCleanupAnnotation: "true"}))
		if err != nil || res.RequeueAfter != 0 {
			t.Fatalf("legacy + annotation must release, got res=%+v err=%v", res, err)
		}
		got := getOp(t, c)
		if !got.DeletionTimestamp.IsZero() {
			t.Errorf("the escape hatch must not delete a legacy (unowned) operator CR")
		}
	})

	// When the finalizer strip fails, the CR keeps percona.com/delete-backup and
	// can pin its namespace in Terminating; the release still proceeds, but it
	// must say which object is stuck rather than emit the success-case Event.
	t.Run("a failed finalizer strip surfaces the stuck object", func(t *testing.T) {
		s := runtime.NewScheme()
		_ = scheme.AddToScheme(s)
		_ = backupsv1alpha1.AddToScheme(s)
		_ = psmdbtypes.AddToScheme(s)
		c := clientfake.NewClientBuilder().
			WithScheme(s).
			WithObjects(opBackup(true)).
			WithInterceptorFuncs(interceptor.Funcs{
				Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if _, ok := obj.(*psmdbtypes.PerconaServerMongoDBBackup); ok {
						return apierrors.NewServiceUnavailable("apiserver down")
					}
					return cl.Patch(ctx, obj, patch, opts...)
				},
			}).
			Build()
		rec := record.NewFakeRecorder(10)
		r := &BackupReconciler{Client: c, Recorder: rec}
		res, err := r.cleanupMongoDBBackup(context.Background(), newBackup(map[string]string{psmdbSkipArtifactCleanupAnnotation: "true"}))
		if err != nil || res.RequeueAfter != 0 {
			t.Fatalf("release must proceed even when the strip fails, got res=%+v err=%v", res, err)
		}
		select {
		case ev := <-rec.Events:
			if !strings.Contains(ev, "FinalizerNotStripped") || !strings.Contains(ev, "op-bk") {
				t.Errorf("expected a FinalizerNotStripped event naming the object, got %q", ev)
			}
		default:
			t.Errorf("expected an event surfacing the stuck finalizer, got none")
		}
	})
}

// On the useSystemBucket flow a dump the operator is actively writing
// (state=running) is never failed on the wall-clock deadline: pbm keeps
// streaming into the shared bucket after the driver gives up, so failing it
// strands an archive no Backup object represents. On the legacy flow the
// archive lands in the tenant's own bucket under psmdb task retention, so the
// pre-existing deadline still applies to running. Not-started states trip the
// deadline on both flows.
func TestPsmdbBackupTimedOut(t *testing.T) {
	past := &metav1.Time{Time: time.Now().Add(-2 * psmdbDefaultBackupDeadline)}
	recent := &metav1.Time{Time: time.Now()}
	cases := []struct {
		name    string
		state   string
		started *metav1.Time
		usb     bool
		want    bool
	}{
		{"system-bucket running past deadline: never strand the shared archive", psmdbtypes.StateRunning, past, true, false},
		// The ceiling is 24h, pinned as a boundary pair in absolute terms so a
		// change to the constant is a deliberate change here too.
		{"system-bucket running just under the 24h ceiling: left to finish", psmdbtypes.StateRunning, &metav1.Time{Time: time.Now().Add(-(24*time.Hour - time.Minute))}, true, false},
		{"system-bucket running just past the 24h ceiling: a wedged agent cannot pin the job forever", psmdbtypes.StateRunning, &metav1.Time{Time: time.Now().Add(-(24*time.Hour + time.Minute))}, true, true},
		{"legacy running past deadline: the pre-existing deadline applies", psmdbtypes.StateRunning, past, false, true},
		{"waiting past deadline: nothing written, safe to fail", psmdbtypes.StateWaiting, past, true, true},
		{"requested past deadline", psmdbtypes.StateRequested, past, false, true},
		{"never observed past deadline", "", past, true, true},
		{"legacy running within deadline", psmdbtypes.StateRunning, recent, false, false},
		{"waiting within deadline", psmdbtypes.StateWaiting, recent, true, false},
		{"legacy running with no StartedAt", psmdbtypes.StateRunning, nil, false, false},
	}
	for _, tc := range cases {
		if got := psmdbBackupTimedOut(tc.state, tc.started, tc.usb); got != tc.want {
			t.Errorf("%s: psmdbBackupTimedOut(state=%q, useSystemBucket=%v): got %v want %v", tc.name, tc.state, tc.usb, got, tc.want)
		}
	}
}

// The SSA-patch call site is the one place that could force-overwrite a running
// legacy tenant's own s3-storage entry. On the legacy flow (useSystemBucket
// false) the driver must never touch the cluster, even when the cluster is
// otherwise ready to back up — the injection is gated on the app flag, not on
// the live storage set.
func TestReconcileMongoDB_LegacyClusterNotPatched(t *testing.T) {
	apps := mongodbapp.GroupName
	strategyGroup := strategyv1alpha1.GroupVersion.Group
	now := metav1.Now()

	job := &backupsv1alpha1.BackupJob{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "bj-legacy"},
		Spec: backupsv1alpha1.BackupJobSpec{
			ApplicationRef: corev1.TypedLocalObjectReference{Kind: "MongoDB", Name: "app1", APIGroup: &apps},
		},
		Status: backupsv1alpha1.BackupJobStatus{StartedAt: &now},
	}
	// Strategy still carries S3 coordinates (they live on the shared default), so
	// the guard cannot lean on rendered.S3 being nil — only the app flag.
	strategy := &strategyv1alpha1.MongoDB{
		ObjectMeta: metav1.ObjectMeta{Name: "cozy-default-mongodb"},
		Spec: strategyv1alpha1.MongoDBSpec{Template: strategyv1alpha1.MongoDBTemplate{
			StorageName: "s3-storage",
			Type:        "logical",
			S3:          &strategyv1alpha1.MongoDBStorageS3{Bucket: "cozy-backups", EndpointURL: "https://s3.example", CredentialsSecret: "cozy-backups-creds"},
		}},
	}
	app := &mongodbapp.MongoDB{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "app1"},
		Spec:       mongodbapp.MongoDBSpec{Backup: mongodbapp.MongoDBBackupSpec{UseSystemBucket: false}},
	}
	// Legacy cluster with backups enabled AND its own tenant-bucket storage.
	ownStorage := runtime.RawExtension{Raw: []byte(`{"type":"s3","s3":{"bucket":"tenant-own","credentialsSecret":"mongodb-app1-s3-creds"}}`)}
	cluster := &psmdbtypes.PerconaServerMongoDB{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "mongodb-app1"},
		Spec: psmdbtypes.PerconaServerMongoDBSpec{Backup: psmdbtypes.PerconaServerMongoDBBackupConfig{
			Enabled:  true,
			Storages: map[string]runtime.RawExtension{"s3-storage": ownStorage},
		}},
	}

	c := newMongoDBStrategyTestClient(t, job, strategy, app, cluster)
	r := &BackupJobReconciler{Client: c, Scheme: c.Scheme()}
	resolved := &ResolvedBackupConfig{
		StrategyRef: corev1.TypedLocalObjectReference{APIGroup: &strategyGroup, Kind: strategyv1alpha1.MongoDBStrategyKind, Name: "cozy-default-mongodb"},
		Parameters:  map[string]string{},
	}

	if _, err := r.reconcileMongoDB(context.Background(), job.DeepCopy(), resolved); err != nil {
		t.Fatalf("reconcileMongoDB: %v", err)
	}

	got := &psmdbtypes.PerconaServerMongoDB{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: "mongodb-app1"}, got); err != nil {
		t.Fatalf("get cluster: %v", err)
	}
	bucket, _ := psmdbStorageBucket(got.Spec.Backup.Storages["s3-storage"])
	if bucket != "tenant-own" {
		t.Errorf("legacy tenant's own s3-storage was overwritten: bucket=%q, want tenant-own", bucket)
	}
}

// releaseMongoDBCleanup must strip the finalizer off the object the caller
// already read and confirmed owned, without a second Get whose transient
// failure would silently drop the strip and wedge a terminating namespace.
func TestReleaseMongoDBCleanup_UsesPassedObjectNotReRead(t *testing.T) {
	owned := &psmdbtypes.PerconaServerMongoDBBackup{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "op-bk", Finalizers: []string{psmdbDeleteBackupFinalizer}},
	}
	s := runtime.NewScheme()
	_ = scheme.AddToScheme(s)
	_ = backupsv1alpha1.AddToScheme(s)
	_ = psmdbtypes.AddToScheme(s)
	c := clientfake.NewClientBuilder().
		WithScheme(s).
		WithObjects(owned.DeepCopy()).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*psmdbtypes.PerconaServerMongoDBBackup); ok {
					return apierrors.NewServiceUnavailable("read throttled")
				}
				return cl.Get(ctx, key, obj, opts...)
			},
		}).
		Build()
	rec := record.NewFakeRecorder(10)
	r := &BackupReconciler{Client: c, Recorder: rec}
	backup := &backupsv1alpha1.Backup{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "cozy-bk"},
		Spec:       backupsv1alpha1.BackupSpec{DriverMetadata: map[string]string{psmdbBackupNameKey: "op-bk"}},
	}

	res, err := r.releaseMongoDBCleanup(context.Background(), backup, "op-bk", owned.DeepCopy(), "namespace is terminating")
	if err != nil || res.RequeueAfter != 0 {
		t.Fatalf("release must proceed, got res=%+v err=%v", res, err)
	}
	// The owned-strip path fires ArtifactNotDeleted; if the code had re-read the
	// CR (Get throttled), it would have taken the quiet "nothing of ours" path
	// with no event — so the event proves the passed object was used.
	select {
	case ev := <-rec.Events:
		if !strings.Contains(ev, "ArtifactNotDeleted") {
			t.Errorf("expected the owned-release event proving the passed object was used, got %q", ev)
		}
	default:
		t.Errorf("expected an ArtifactNotDeleted event (passed object used, strip ran), got none")
	}
}

// A streaming dump on the useSystemBucket flow is neither cancelled nor failed
// on the deadline: the pinned operator persists status only on a state/error
// change, so status.lastTransition freezes at the instant the dump entered
// running, and a real dataset routinely outruns any window. The wait is named
// on the BackupJob (Ready=False with the start time) rather than silent. On the
// legacy flow the archive lands in the tenant's own bucket under psmdb task
// retention, so the pre-existing deadline still fails the job — and the operator
// CR is left alone either way.
func TestReconcileMongoDB_RunningPastDeadline(t *testing.T) {
	setup := func(t *testing.T, useSystemBucket bool) (*BackupJobReconciler, client.Client, *ResolvedBackupConfig, *backupsv1alpha1.BackupJob) {
		job, strategy, app, cluster, resolved := mongodbInjectFixture(true)
		app.Spec.Backup.UseSystemBucket = useSystemBucket
		job.Status.StartedAt = &metav1.Time{Time: time.Now().Add(-4 * psmdbDefaultBackupDeadline)}
		bucket := "cozy-backups"
		if !useSystemBucket {
			// Legacy: the strategy carries no coordinates to inject and the cluster
			// declares the tenant's own bucket.
			strategy.Spec.Template.S3 = nil
			bucket = "tenant-own"
		}
		cluster.Spec.Backup.Storages = map[string]runtime.RawExtension{
			"s3-storage": {Raw: []byte(fmt.Sprintf(`{"type":"s3","s3":{"bucket":%q}}`, bucket))},
		}
		running := &psmdbtypes.PerconaServerMongoDBBackup{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "tenant",
				Name:      "op-running",
				Labels: map[string]string{
					backupsv1alpha1.OwningJobNameLabel:      job.Name,
					backupsv1alpha1.OwningJobNamespaceLabel: job.Namespace,
				},
			},
			// lastTransition frozen at the start, as the pinned operator leaves it.
			Status: psmdbtypes.PerconaServerMongoDBBackupStatus{
				State:          psmdbtypes.StateRunning,
				LastTransition: &metav1.Time{Time: time.Now().Add(-4 * psmdbDefaultBackupDeadline)},
			},
		}
		if useSystemBucket {
			running.Finalizers = []string{psmdbDeleteBackupFinalizer}
		}
		c := newMongoDBStrategyTestClient(t, job, strategy, app, cluster, running)
		return &BackupJobReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(10)}, c, resolved, job
	}
	getCR := func(t *testing.T, c client.Client) *psmdbtypes.PerconaServerMongoDBBackup {
		got := &psmdbtypes.PerconaServerMongoDBBackup{}
		if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: "op-running"}, got); err != nil {
			t.Fatalf("get running backup: %v", err)
		}
		return got
	}
	getJob := func(t *testing.T, c client.Client, name string) *backupsv1alpha1.BackupJob {
		p := &backupsv1alpha1.BackupJob{}
		if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: name}, p); err != nil {
			t.Fatalf("get job: %v", err)
		}
		return p
	}

	t.Run("system bucket: left to finish, wait named on the job", func(t *testing.T) {
		r, c, resolved, job := setup(t, true)
		res, err := r.reconcileMongoDB(context.Background(), job.DeepCopy(), resolved)
		if err != nil {
			t.Fatalf("reconcileMongoDB: %v", err)
		}
		if res.RequeueAfter == 0 {
			t.Fatalf("expected a poll requeue for a running system-bucket backup, got %+v", res)
		}
		if !getCR(t, c).DeletionTimestamp.IsZero() {
			t.Errorf("a running system-bucket backup must never be cancelled; it was deleted")
		}
		p := getJob(t, c, job.Name)
		if p.Status.Phase == backupsv1alpha1.BackupJobPhaseFailed {
			t.Errorf("a running system-bucket backup must not fail the BackupJob on the deadline")
		}
		cond := apimeta.FindStatusCondition(p.Status.Conditions, "Ready")
		if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != "PerconaServerMongoDBBackupRunning" || !strings.Contains(cond.Message, "streaming since") {
			t.Errorf("expected Ready=False PerconaServerMongoDBBackupRunning naming the start time, got %+v", cond)
		}
	})

	// Past the running ceiling the job fails, but the CR is still not cancelled:
	// with its prune finalizer it is the only handle to whatever pbm still
	// writes, and the failure names it.
	t.Run("system bucket: past the ceiling → fail, CR left in place", func(t *testing.T) {
		r, c, resolved, job := setup(t, true)
		job.Status.StartedAt = &metav1.Time{Time: time.Now().Add(-2 * psmdbRunningCeiling)}
		if _, err := r.reconcileMongoDB(context.Background(), job.DeepCopy(), resolved); err != nil {
			t.Fatalf("reconcileMongoDB: %v", err)
		}
		if !getCR(t, c).DeletionTimestamp.IsZero() {
			t.Errorf("a running system-bucket backup must not be cancelled even past the ceiling")
		}
		p := getJob(t, c, job.Name)
		if p.Status.Phase != backupsv1alpha1.BackupJobPhaseFailed {
			t.Fatalf("a system-bucket dump running past the ceiling must fail the BackupJob, got phase=%q", p.Status.Phase)
		}
		if !strings.Contains(p.Status.Message, "op-running") || !strings.Contains(p.Status.Message, "left in place") {
			t.Errorf("the failure must name the operator CR left in place, got %q", p.Status.Message)
		}
	})

	t.Run("legacy: the deadline still fails the job, CR left alone", func(t *testing.T) {
		r, c, resolved, job := setup(t, false)
		if _, err := r.reconcileMongoDB(context.Background(), job.DeepCopy(), resolved); err != nil {
			t.Fatalf("reconcileMongoDB: %v", err)
		}
		p := getJob(t, c, job.Name)
		if p.Status.Phase != backupsv1alpha1.BackupJobPhaseFailed {
			t.Fatalf("a legacy backup running past the deadline must fail the BackupJob, got phase=%q", p.Status.Phase)
		}
		cond := apimeta.FindStatusCondition(p.Status.Conditions, "Ready")
		if cond == nil || !strings.Contains(cond.Message, "did not complete within") {
			t.Errorf("expected a Ready condition naming the deadline, got %+v", cond)
		}
		if !getCR(t, c).DeletionTimestamp.IsZero() {
			t.Errorf("the legacy operator CR must be left alone (hands-off); it was deleted")
		}
	})
}

// The storage-race retry hinges on recognising the operator's own
// unable-to-get-storage error and only that: a different error, or the right
// error naming a different storage, must not be swallowed as retryable.
func TestPsmdbErrorIsUnresolvedStorage(t *testing.T) {
	cases := []struct {
		msg, storage string
		want         bool
	}{
		{`unable to get storage "s3-storage": not found`, "s3-storage", true},
		{`unable to get storage "other": not found`, "s3-storage", false},
		{"connection refused", "s3-storage", false},
		{"", "s3-storage", false},
	}
	for _, tc := range cases {
		if got := psmdbErrorIsUnresolvedStorage(tc.msg, tc.storage); got != tc.want {
			t.Errorf("psmdbErrorIsUnresolvedStorage(%q, %q): got %v want %v", tc.msg, tc.storage, got, tc.want)
		}
	}
}

// The first-injection requeue waits for the cluster cache to reflect the applied
// storage, but that wait is deadline-bounded: a cluster whose cache never
// reflects it must fail terminally, not requeue forever. Pin the bound — a fresh
// injection past the deadline fails the BackupJob without minting a Backup CR.
func TestReconcileMongoDB_FirstInjectionDeadlineFails(t *testing.T) {
	job, strategy, app, cluster, resolved := mongodbInjectFixture(true)
	// No storage declared (fresh injection) and started well past the deadline.
	job.Status.StartedAt = &metav1.Time{Time: time.Now().Add(-2 * psmdbDefaultBackupDeadline)}

	c := newMongoDBStrategyTestClient(t, job, strategy, app, cluster)
	r := &BackupJobReconciler{Client: c, Scheme: c.Scheme()}

	if _, err := r.reconcileMongoDB(context.Background(), job.DeepCopy(), resolved); err != nil {
		t.Fatalf("reconcileMongoDB: %v", err)
	}

	persisted := &backupsv1alpha1.BackupJob{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: job.Name}, persisted); err != nil {
		t.Fatalf("get job: %v", err)
	}
	if persisted.Status.Phase != backupsv1alpha1.BackupJobPhaseFailed {
		t.Fatalf("expected the BackupJob to be Failed past the injection deadline, got phase=%q", persisted.Status.Phase)
	}
	cond := apimeta.FindStatusCondition(persisted.Status.Conditions, "Ready")
	if cond == nil || !strings.Contains(cond.Message, "did not reflect the injected storage") {
		t.Errorf("expected a Ready condition naming the unreflected storage, got %+v", cond)
	}
	list := &psmdbtypes.PerconaServerMongoDBBackupList{}
	if err := c.List(context.Background(), list, client.InNamespace("tenant")); err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(list.Items) != 0 {
		t.Errorf("no operator Backup should be minted on the deadline failure, got %d", len(list.Items))
	}
}

// The residual injection race: the operator can latch the Backup CR at
// state=error because it resolved storage from a cache that had not observed the
// apply. Within the deadline the driver must delete that CR and requeue (a fresh
// one resolves against a caught-up cache), not fail the BackupJob — that error
// is the driver's own race, not the tenant's failure.
func TestReconcileMongoDB_StorageRaceErrorRetried(t *testing.T) {
	job, strategy, app, cluster, resolved := mongodbInjectFixture(true)
	job.Status.StartedAt = &metav1.Time{Time: time.Now()} // within deadline
	// Storage already declared so the reconcile skips the first-injection requeue
	// and reaches the state switch.
	cluster.Spec.Backup.Storages = map[string]runtime.RawExtension{
		"s3-storage": {Raw: []byte(`{"type":"minio","minio":{"bucket":"cozy-backups","endpointUrl":"s3.example","secure":true,"region":"","prefix":"tenant/app1","credentialsSecret":"cozy-backups-creds","insecureSkipTLSVerify":false}}`)},
	}
	errored := &psmdbtypes.PerconaServerMongoDBBackup{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:  "tenant",
			Name:       "op-errored",
			Finalizers: []string{psmdbDeleteBackupFinalizer},
			Labels: map[string]string{
				backupsv1alpha1.OwningJobNameLabel:      job.Name,
				backupsv1alpha1.OwningJobNamespaceLabel: job.Namespace,
			},
		},
		Status: psmdbtypes.PerconaServerMongoDBBackupStatus{
			State: psmdbtypes.StateError,
			Error: `unable to get storage "s3-storage": not found`,
		},
	}

	c := newMongoDBStrategyTestClient(t, job, strategy, app, cluster, errored)
	r := &BackupJobReconciler{Client: c, Scheme: c.Scheme()}

	res, err := r.reconcileMongoDB(context.Background(), job.DeepCopy(), resolved)
	if err != nil {
		t.Fatalf("reconcileMongoDB: %v", err)
	}
	if res.RequeueAfter == 0 {
		t.Fatalf("expected a retry requeue on the storage-race error, got %+v", res)
	}
	// The errored CR is deleted (Terminating with its finalizer) so a fresh one
	// resolves against a caught-up cache.
	got := &psmdbtypes.PerconaServerMongoDBBackup{}
	gerr := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: "op-errored"}, got)
	if gerr == nil && got.DeletionTimestamp.IsZero() {
		t.Errorf("the storage-race errored CR must be deleted before retrying; it was left untouched")
	}
	// The BackupJob is NOT failed.
	persisted := &backupsv1alpha1.BackupJob{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: job.Name}, persisted); err != nil {
		t.Fatalf("get job: %v", err)
	}
	if persisted.Status.Phase == backupsv1alpha1.BackupJobPhaseFailed {
		t.Errorf("the storage-race error must be retried, not fail the BackupJob")
	}
	if got := psmdbStorageRaceRetries(persisted); got != 1 {
		t.Errorf("the retry must be counted on the BackupJob (the deleted CR is reaped), got %d", got)
	}
}

// The storage-race retry is a system-bucket repair: it deletes the errored CR
// and re-mints. On the legacy flow the same operator error is the tenant's own
// storage problem and the CR is the tenant's — it must be left alone and the
// job failed terminally, never deleted and retried.
func TestReconcileMongoDB_StorageRaceErrorIsTerminalOnLegacy(t *testing.T) {
	job, strategy, app, cluster, resolved := mongodbInjectFixture(true)
	app.Spec.Backup.UseSystemBucket = false
	strategy.Spec.Template.S3 = nil
	job.Status.StartedAt = &metav1.Time{Time: time.Now()}
	cluster.Spec.Backup.Storages = map[string]runtime.RawExtension{
		"s3-storage": {Raw: []byte(`{"type":"s3","s3":{"bucket":"tenant-own","credentialsSecret":"mongodb-app1-s3-creds"}}`)},
	}
	errored := &psmdbtypes.PerconaServerMongoDBBackup{ // no delete-backup finalizer: legacy
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "tenant", Name: "op-legacy-errored",
			Labels: map[string]string{
				backupsv1alpha1.OwningJobNameLabel:      job.Name,
				backupsv1alpha1.OwningJobNamespaceLabel: job.Namespace,
			},
		},
		Status: psmdbtypes.PerconaServerMongoDBBackupStatus{State: psmdbtypes.StateError, Error: `unable to get storage "s3-storage": not found`},
	}
	c := newMongoDBStrategyTestClient(t, job, strategy, app, cluster, errored)
	r := &BackupJobReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(10)}
	if _, err := r.reconcileMongoDB(context.Background(), job.DeepCopy(), resolved); err != nil {
		t.Fatalf("reconcileMongoDB: %v", err)
	}
	got := &psmdbtypes.PerconaServerMongoDBBackup{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: "op-legacy-errored"}, got); err != nil || !got.DeletionTimestamp.IsZero() {
		t.Errorf("a legacy operator CR must never be deleted by the storage-race retry, err=%v", err)
	}
	persisted := &backupsv1alpha1.BackupJob{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: job.Name}, persisted); err != nil {
		t.Fatalf("get job: %v", err)
	}
	if persisted.Status.Phase != backupsv1alpha1.BackupJobPhaseFailed {
		t.Errorf("a legacy storage error is terminal, got phase=%q", persisted.Status.Phase)
	}
}

// The retry deletes the errored CR, but its release-lock finalizer keeps it
// briefly Terminating. The lookup must skip a Terminating CR so a fresh one is
// minted (against a caught-up cache) rather than re-observing the same error on
// the lingering object and requeuing forever.
func TestReconcileMongoDB_StorageRaceReMintsPastLingeringCR(t *testing.T) {
	job, strategy, app, cluster, resolved := mongodbInjectFixture(true)
	job.Status.StartedAt = &metav1.Time{Time: time.Now()} // within deadline
	cluster.Spec.Backup.Storages = map[string]runtime.RawExtension{
		"s3-storage": {Raw: []byte(`{"type":"minio","minio":{"bucket":"cozy-backups","endpointUrl":"s3.example","secure":true,"region":"","prefix":"tenant/app1","credentialsSecret":"cozy-backups-creds","insecureSkipTLSVerify":false}}`)},
	}
	// An errored CR from a previous retry, still carrying the finalizer.
	lingering := &psmdbtypes.PerconaServerMongoDBBackup{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:  "tenant",
			Name:       "op-lingering",
			Finalizers: []string{psmdbDeleteBackupFinalizer},
			Labels: map[string]string{
				backupsv1alpha1.OwningJobNameLabel:      job.Name,
				backupsv1alpha1.OwningJobNamespaceLabel: job.Namespace,
			},
		},
		Status: psmdbtypes.PerconaServerMongoDBBackupStatus{State: psmdbtypes.StateError, Error: `unable to get storage "s3-storage": not found`},
	}
	c := newMongoDBStrategyTestClient(t, job, strategy, app, cluster, lingering)
	// Delete it so the finalizer holds it Terminating (DeletionTimestamp set).
	if err := c.Delete(context.Background(), lingering); err != nil {
		t.Fatalf("delete to make it Terminating: %v", err)
	}
	r := &BackupJobReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(10)}

	if _, err := r.reconcileMongoDB(context.Background(), job.DeepCopy(), resolved); err != nil {
		t.Fatalf("reconcileMongoDB: %v", err)
	}

	// A fresh, non-Terminating CR must exist — the retry re-minted past the
	// lingering one instead of re-observing it.
	list := &psmdbtypes.PerconaServerMongoDBBackupList{}
	if err := c.List(context.Background(), list, client.InNamespace("tenant")); err != nil {
		t.Fatalf("list: %v", err)
	}
	fresh := 0
	for i := range list.Items {
		if list.Items[i].DeletionTimestamp.IsZero() {
			fresh++
		}
	}
	if fresh == 0 {
		t.Errorf("expected a fresh operator Backup minted past the Terminating CR, got none (lookup did not skip the lingering CR)")
	}
}

// psmdbBackupUnstructured builds a live PerconaServerMongoDBBackup for the fake
// dynamic client, carrying status.state (omitted when empty).
func psmdbBackupUnstructured(namespace, name, state string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   psmdbBackupGVR.Group,
		Version: psmdbBackupGVR.Version,
		Kind:    "PerconaServerMongoDBBackup",
	})
	u.SetNamespace(namespace)
	u.SetName(name)
	// The typed fake client stamps every seeded object with this
	// resourceVersion; the cancel pins its delete to the version the live read
	// answered for, so the two must agree for the delete to go through.
	u.SetResourceVersion("999")
	if state != "" {
		_ = unstructured.SetNestedField(u.Object, state, "status", "state")
	}
	return u
}

// newPsmdbBackupDynamicClient is the dynamic (uncached) client the cancel path
// re-reads live state through. Modelled on altinitystrategy_controller_test.go.
func newPsmdbBackupDynamicClient(objs ...*unstructured.Unstructured) *dynamicfake.FakeDynamicClient {
	rtObjs := make([]runtime.Object, 0, len(objs))
	for _, o := range objs {
		rtObjs = append(rtObjs, o)
	}
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{psmdbBackupGVR: "PerconaServerMongoDBBackupList", psmdbClusterGVR: "PerconaServerMongoDBList"},
		rtObjs...,
	)
}

// The deadline cancel re-reads the CR live and must delete it only on a positive
// not-started answer: a live state that has moved to running or ready, or a read
// that cannot be answered at all, must defer instead of deleting a CR whose
// delete-backup finalizer would take a running partial or a completed archive
// with it. The cached mdbBackup reads not-started (waiting) past the deadline in
// every case; only the live answer differs.
func TestReconcileMongoDB_TimedOutCancelUsesLiveState(t *testing.T) {
	setup := func(t *testing.T, live *dynamicfake.FakeDynamicClient) (*BackupJobReconciler, client.Client, *ResolvedBackupConfig, *backupsv1alpha1.BackupJob) {
		job, strategy, app, cluster, resolved := mongodbInjectFixture(true)
		// Past the deadline but inside the live-read grace.
		job.Status.StartedAt = &metav1.Time{Time: time.Now().Add(-psmdbDefaultBackupDeadline - psmdbLiveReadGrace/2)}
		cluster.Spec.Backup.Storages = map[string]runtime.RawExtension{
			"s3-storage": {Raw: []byte(`{"type":"minio","minio":{"bucket":"cozy-backups","endpointUrl":"s3.example","secure":true,"region":"","prefix":"tenant/app1","credentialsSecret":"cozy-backups-creds","insecureSkipTLSVerify":false}}`)},
		}
		// Cached CR reads a not-started state (waiting) past the deadline.
		cached := &psmdbtypes.PerconaServerMongoDBBackup{
			ObjectMeta: metav1.ObjectMeta{
				Namespace:  "tenant",
				Name:       "op-waiting",
				Finalizers: []string{psmdbDeleteBackupFinalizer},
				Labels: map[string]string{
					backupsv1alpha1.OwningJobNameLabel:      job.Name,
					backupsv1alpha1.OwningJobNamespaceLabel: job.Namespace,
				},
			},
			Status: psmdbtypes.PerconaServerMongoDBBackupStatus{State: psmdbtypes.StateWaiting},
		}
		c := newMongoDBStrategyTestClient(t, job, strategy, app, cluster, cached)
		return &BackupJobReconciler{Client: c, Interface: live, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(10)}, c, resolved, job
	}
	deleted := func(t *testing.T, c client.Client) bool {
		got := &psmdbtypes.PerconaServerMongoDBBackup{}
		err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: "op-waiting"}, got)
		return err == nil && !got.DeletionTimestamp.IsZero()
	}
	failed := func(t *testing.T, c client.Client, name string) bool {
		p := &backupsv1alpha1.BackupJob{}
		if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: name}, p); err != nil {
			t.Fatalf("get job: %v", err)
		}
		return p.Status.Phase == backupsv1alpha1.BackupJobPhaseFailed
	}

	t.Run("live still not-started → cancel and fail", func(t *testing.T) {
		live := newPsmdbBackupDynamicClient(psmdbBackupUnstructured("tenant", "op-waiting", psmdbtypes.StateWaiting))
		r, c, resolved, job := setup(t, live)
		if _, err := r.reconcileMongoDB(context.Background(), job.DeepCopy(), resolved); err != nil {
			t.Fatalf("reconcileMongoDB: %v", err)
		}
		if !deleted(t, c) {
			t.Errorf("a positively not-started backup past the deadline must be cancelled")
		}
		if !failed(t, c, job.Name) {
			t.Errorf("the BackupJob must be Failed after cancelling a timed-out not-started backup")
		}
	})

	// The delete is pinned to the resourceVersion the live read answered for: a
	// CR written between that read and the delete is exactly what the live read
	// exists to rule out, so it must not be deleted on the stale answer.
	t.Run("live not-started but moved since the read → not deleted", func(t *testing.T) {
		stale := psmdbBackupUnstructured("tenant", "op-waiting", psmdbtypes.StateWaiting)
		stale.SetResourceVersion("998")
		live := newPsmdbBackupDynamicClient(stale)
		r, c, resolved, job := setup(t, live)
		res, err := r.reconcileMongoDB(context.Background(), job.DeepCopy(), resolved)
		if err != nil {
			t.Fatalf("reconcileMongoDB: %v", err)
		}
		if res.RequeueAfter == 0 {
			t.Fatalf("a CR that moved since the live read must be re-read on the next poll, got %+v", res)
		}
		if deleted(t, c) {
			t.Errorf("a CR written after the live read must not be deleted on that read's answer")
		}
		if failed(t, c, job.Name) {
			t.Errorf("the BackupJob must not fail while the CR's live state is unsettled")
		}
	})

	// No dynamic client at all is an unanswerable read, not a not-started
	// answer: the cancel must defer exactly as it does for a failed read.
	t.Run("no live client → defer, never cancel", func(t *testing.T) {
		r, c, resolved, job := setup(t, nil)
		r.Interface = nil
		res, err := r.reconcileMongoDB(context.Background(), job.DeepCopy(), resolved)
		if err != nil {
			t.Fatalf("reconcileMongoDB: %v", err)
		}
		if res.RequeueAfter == 0 {
			t.Fatalf("an unanswerable live read must requeue, got %+v", res)
		}
		if deleted(t, c) {
			t.Errorf("with no live client the CR must not be deleted blind")
		}
		if failed(t, c, job.Name) {
			t.Errorf("with no live client the BackupJob must not fail inside the grace")
		}
		// An unanswerable read is a named, grace-bounded wait, not a silent poll:
		// treating it as a not-started answer would leave the job requeueing
		// with no condition and no way to ever fail.
		p := &backupsv1alpha1.BackupJob{}
		if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: job.Name}, p); err != nil {
			t.Fatalf("get job: %v", err)
		}
		if cond := apimeta.FindStatusCondition(p.Status.Conditions, "Ready"); cond == nil || cond.Reason != "PerconaServerMongoDBLiveStateUnknown" {
			t.Errorf("the missing live client must be named on the job (Ready=False PerconaServerMongoDBLiveStateUnknown), got %+v", cond)
		}
	})

	t.Run("live turned running → defer, never cancel", func(t *testing.T) {
		live := newPsmdbBackupDynamicClient(psmdbBackupUnstructured("tenant", "op-waiting", psmdbtypes.StateRunning))
		r, c, resolved, job := setup(t, live)
		res, err := r.reconcileMongoDB(context.Background(), job.DeepCopy(), resolved)
		if err != nil {
			t.Fatalf("reconcileMongoDB: %v", err)
		}
		if res.RequeueAfter == 0 {
			t.Fatalf("a live running state must requeue, got %+v", res)
		}
		if deleted(t, c) {
			t.Errorf("a CR whose live state turned running must not be cancelled (partial archive)")
		}
		if failed(t, c, job.Name) {
			t.Errorf("the BackupJob must not fail while the live backup is running")
		}
	})

	t.Run("live completed ready → defer, archive protected", func(t *testing.T) {
		live := newPsmdbBackupDynamicClient(psmdbBackupUnstructured("tenant", "op-waiting", psmdbtypes.StateReady))
		r, c, resolved, job := setup(t, live)
		if _, err := r.reconcileMongoDB(context.Background(), job.DeepCopy(), resolved); err != nil {
			t.Fatalf("reconcileMongoDB: %v", err)
		}
		if deleted(t, c) {
			t.Errorf("a just-completed (ready) CR must not be deleted — its delete-backup finalizer would prune the archive")
		}
	})

	t.Run("live read cannot be answered → defer, never cancel", func(t *testing.T) {
		// Empty dynamic store: the live Get returns NotFound (an error), which must
		// not be read as a not-started answer.
		live := newPsmdbBackupDynamicClient()
		r, c, resolved, job := setup(t, live)
		res, err := r.reconcileMongoDB(context.Background(), job.DeepCopy(), resolved)
		if err != nil {
			t.Fatalf("reconcileMongoDB: %v", err)
		}
		if res.RequeueAfter == 0 {
			t.Fatalf("an unanswerable live read must requeue, got %+v", res)
		}
		if deleted(t, c) {
			t.Errorf("an unanswerable live read must defer, not delete blind")
		}
		if failed(t, c, job.Name) {
			t.Errorf("an unanswerable live read must not fail the BackupJob inside the grace")
		}
		p := &backupsv1alpha1.BackupJob{}
		if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: job.Name}, p); err != nil {
			t.Fatalf("get job: %v", err)
		}
		if cond := apimeta.FindStatusCondition(p.Status.Conditions, "Ready"); cond == nil || cond.Reason != "PerconaServerMongoDBLiveStateUnknown" {
			t.Errorf("the deferral must be named on the job (Ready=False PerconaServerMongoDBLiveStateUnknown), got %+v", cond)
		}
	})

	// Deferring cannot be forever: once the grace past the deadline is spent the
	// job fails, and the CR is still not deleted blind.
	t.Run("live read still unanswerable past the grace → fail, CR left alone", func(t *testing.T) {
		live := newPsmdbBackupDynamicClient()
		r, c, resolved, job := setup(t, live)
		job.Status.StartedAt = &metav1.Time{Time: time.Now().Add(-2*psmdbDefaultBackupDeadline - psmdbLiveReadGrace)}
		if _, err := r.reconcileMongoDB(context.Background(), job.DeepCopy(), resolved); err != nil {
			t.Fatalf("reconcileMongoDB: %v", err)
		}
		if deleted(t, c) {
			t.Errorf("an unconfirmed CR must never be deleted blind, even when the job finally fails")
		}
		if !failed(t, c, job.Name) {
			t.Errorf("an unreadable CR must not pin the BackupJob Running forever; expected Failed past the grace")
		}
	})

	t.Run("live requested → fail but leave the CR (already dispatched to pbm)", func(t *testing.T) {
		live := newPsmdbBackupDynamicClient(psmdbBackupUnstructured("tenant", "op-waiting", psmdbtypes.StateRequested))
		r, c, resolved, job := setup(t, live)
		if _, err := r.reconcileMongoDB(context.Background(), job.DeepCopy(), resolved); err != nil {
			t.Fatalf("reconcileMongoDB: %v", err)
		}
		if deleted(t, c) {
			t.Errorf("a requested CR was already handed to pbm; deleting it cannot recall the command and would orphan the dump")
		}
		if !failed(t, c, job.Name) {
			t.Errorf("the BackupJob must still fail on the deadline for a requested-but-never-run backup")
		}
	})

	// The legacy flow keeps its hands-off contract: the deadline fails the job
	// and the operator CR — the tenant's — is left in place, exactly as before
	// this driver existed. No live read is consulted.
	t.Run("legacy waiting past deadline → fail, CR left alone", func(t *testing.T) {
		job, strategy, app, cluster, resolved := mongodbInjectFixture(true)
		app.Spec.Backup.UseSystemBucket = false
		strategy.Spec.Template.S3 = nil
		job.Status.StartedAt = &metav1.Time{Time: time.Now().Add(-2 * psmdbDefaultBackupDeadline)}
		cluster.Spec.Backup.Storages = map[string]runtime.RawExtension{
			"s3-storage": {Raw: []byte(`{"type":"s3","s3":{"bucket":"tenant-own","credentialsSecret":"mongodb-app1-s3-creds"}}`)},
		}
		cached := &psmdbtypes.PerconaServerMongoDBBackup{ // no delete-backup finalizer: legacy
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "tenant", Name: "op-waiting",
				Labels: map[string]string{
					backupsv1alpha1.OwningJobNameLabel:      job.Name,
					backupsv1alpha1.OwningJobNamespaceLabel: job.Namespace,
				},
			},
			Status: psmdbtypes.PerconaServerMongoDBBackupStatus{State: psmdbtypes.StateWaiting},
		}
		c := newMongoDBStrategyTestClient(t, job, strategy, app, cluster, cached)
		// No dynamic client at all: the legacy path must not need a live read.
		r := &BackupJobReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(10)}
		if _, err := r.reconcileMongoDB(context.Background(), job.DeepCopy(), resolved); err != nil {
			t.Fatalf("reconcileMongoDB: %v", err)
		}
		if !failed(t, c, job.Name) {
			t.Errorf("a legacy backup that never started must fail on the deadline")
		}
		got := &psmdbtypes.PerconaServerMongoDBBackup{}
		if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: "op-waiting"}, got); err != nil || !got.DeletionTimestamp.IsZero() {
			t.Errorf("the legacy operator CR must be left alone (hands-off), err=%v", err)
		}
	})
}

// PITR needs an oplog stream the useSystemBucket flow never captures, so a
// recoveryTime restore of a backup taken on that flow (recorded by the snapshot
// flag, not inferred from a Secret name) must fail with a named error rather
// than hand the operator a target it cannot serve. The refusal fires before the
// target cluster read, so no target need exist.
func TestReconcileMongoDBRestore_RefusesPITROnSystemBucketBackup(t *testing.T) {
	apps := mongodbapp.GroupName
	snap := &psmdbtypes.PerconaServerMongoDBBackup{
		Status: psmdbtypes.PerconaServerMongoDBBackupStatus{
			Destination: "s3://cozy-backups/tenant/app1/2026",
			S3:          &psmdbtypes.BackupStorageS3{Bucket: "cozy-backups", CredentialsSecret: psmdbDefaultCredentialsSecret},
		},
	}
	raw, err := marshalMongoDBBackupSnapshot(snap, &strategyv1alpha1.MongoDBTemplate{Type: "logical"}, "s3-storage", nil, true)
	if err != nil {
		t.Fatalf("marshal snapshot: %v", err)
	}
	backup := &backupsv1alpha1.Backup{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "src-backup"},
		Spec: backupsv1alpha1.BackupSpec{
			ApplicationRef: corev1.TypedLocalObjectReference{Kind: "MongoDB", Name: "app1", APIGroup: &apps},
		},
		Status: backupsv1alpha1.BackupStatus{UnderlyingResources: raw},
	}
	restoreJob := newMongoDBRestoreJob("rj-pitr", "tenant")
	restoreJob.Status.StartedAt = &metav1.Time{Time: time.Now()}
	restoreJob.Status.Phase = backupsv1alpha1.RestoreJobPhaseRunning
	restoreJob.Spec.Options = &runtime.RawExtension{Raw: []byte(`{"recoveryTime":"2026-08-05T12:34:56Z"}`)}

	c := newMongoDBStrategyTestClient(t, backup, restoreJob)
	r := &RestoreJobReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(10)}

	if _, err := r.reconcileMongoDBRestore(context.Background(), restoreJob.DeepCopy(), backup); err != nil {
		t.Fatalf("reconcileMongoDBRestore: %v", err)
	}
	persisted := &backupsv1alpha1.RestoreJob{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: "rj-pitr"}, persisted); err != nil {
		t.Fatalf("get restore job: %v", err)
	}
	if persisted.Status.Phase != backupsv1alpha1.RestoreJobPhaseFailed {
		t.Fatalf("expected the RestoreJob to fail on a PITR request over a system-bucket backup, got phase=%q", persisted.Status.Phase)
	}
	cond := apimeta.FindStatusCondition(persisted.Status.Conditions, "Ready")
	if cond == nil || !strings.Contains(cond.Message, "point-in-time recovery is not available") {
		t.Errorf("expected a Ready condition explaining PITR is unavailable, got %+v", cond)
	}

	// Set after the operator has the restore, the option changes nothing in it.
	running := newMongoDBRestoreJob("rj-running", "tenant")
	running.Status, running.Spec.Options = restoreJob.Status, restoreJob.Spec.Options
	operatorRestore := &psmdbtypes.PerconaServerMongoDBRestore{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "tenant", Name: "rj-running-abc",
			Labels: map[string]string{
				backupsv1alpha1.OwningJobNameLabel:      running.Name,
				backupsv1alpha1.OwningJobNamespaceLabel: running.Namespace,
			},
		},
		Spec: psmdbtypes.PerconaServerMongoDBRestoreSpec{ClusterName: mongodbNameForApp("app1")},
	}
	for _, obj := range []client.Object{running, operatorRestore} {
		if err := c.Create(context.Background(), obj); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.reconcileMongoDBRestore(context.Background(), running, backup); err != nil {
		t.Fatalf("reconcileMongoDBRestore: %v", err)
	}
	if running.Status.Phase == backupsv1alpha1.RestoreJobPhaseFailed {
		t.Errorf("a running restore must not fail on an option set after it started: %+v", running.Status.Conditions)
	}
}

// The refusal keys on the snapshot flow flag, not on the credentialsSecret name:
// a legacy (non-system-bucket) backup that happens to resolve to cozy-backups-creds
// must NOT have its recoveryTime restore refused. Keeps the check honest — the
// Secret name is a proxy a BackupClass can defeat either way.
func TestReconcileMongoDBRestore_PITRAllowedForNonSystemBucketBackup(t *testing.T) {
	apps := mongodbapp.GroupName
	snap := &psmdbtypes.PerconaServerMongoDBBackup{
		Status: psmdbtypes.PerconaServerMongoDBBackupStatus{
			Destination: "s3://tenant-own/tenant/app1/2026",
			S3:          &psmdbtypes.BackupStorageS3{Bucket: "tenant-own", CredentialsSecret: psmdbDefaultCredentialsSecret},
		},
	}
	// useSystemBucket=false recorded on the snapshot despite the cozy-backups-creds name.
	raw, err := marshalMongoDBBackupSnapshot(snap, &strategyv1alpha1.MongoDBTemplate{Type: "logical"}, "s3-storage", nil, false)
	if err != nil {
		t.Fatalf("marshal snapshot: %v", err)
	}
	backup := &backupsv1alpha1.Backup{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "src-backup"},
		Spec: backupsv1alpha1.BackupSpec{
			ApplicationRef: corev1.TypedLocalObjectReference{Kind: "MongoDB", Name: "app1", APIGroup: &apps},
		},
		Status: backupsv1alpha1.BackupStatus{UnderlyingResources: raw},
	}
	restoreJob := newMongoDBRestoreJob("rj-pitr-legacy", "tenant")
	restoreJob.Status.StartedAt = &metav1.Time{Time: time.Now()}
	restoreJob.Status.Phase = backupsv1alpha1.RestoreJobPhaseRunning
	restoreJob.Spec.Options = &runtime.RawExtension{Raw: []byte(`{"recoveryTime":"2026-08-05T12:34:56Z"}`)}

	c := newMongoDBStrategyTestClient(t, backup, restoreJob)
	r := &RestoreJobReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(10)}

	// No target cluster exists, so the reconcile requeues on the target read — it
	// must get past the PITR refusal to reach it. A PITR-refusal failure here would
	// mean the check still keyed on the Secret name.
	if _, err := r.reconcileMongoDBRestore(context.Background(), restoreJob.DeepCopy(), backup); err != nil {
		t.Fatalf("reconcileMongoDBRestore: %v", err)
	}
	persisted := &backupsv1alpha1.RestoreJob{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: "rj-pitr-legacy"}, persisted); err != nil {
		t.Fatalf("get restore job: %v", err)
	}
	if persisted.Status.Phase == backupsv1alpha1.RestoreJobPhaseFailed {
		cond := apimeta.FindStatusCondition(persisted.Status.Conditions, "Ready")
		if cond != nil && strings.Contains(cond.Message, "point-in-time recovery is not available") {
			t.Errorf("PITR must not be refused for a non-system-bucket backup (keyed on Secret name, not the flow): %+v", cond)
		}
	}
}

// A recoveryTime restore must know which flow the backup was taken on; a
// snapshot that fails to decode leaves that unknown, and the refusal must fail
// closed rather than hand the operator a point-in-time target it may not serve.
// The live operator CR is present so source resolution succeeds on the live path
// (which never consults the snapshot) — exactly the case that reaches this guard.
func TestReconcileMongoDBRestore_PITRRefusedWhenSnapshotUndecodable(t *testing.T) {
	apps := mongodbapp.GroupName
	live := &psmdbtypes.PerconaServerMongoDBBackup{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "op-backup"},
		Status: psmdbtypes.PerconaServerMongoDBBackupStatus{
			State:       psmdbtypes.StateReady,
			Destination: "s3://cozy-backups/tenant/app1/2026",
			S3:          &psmdbtypes.BackupStorageS3{Bucket: "cozy-backups", CredentialsSecret: psmdbDefaultCredentialsSecret},
		},
	}
	backup := &backupsv1alpha1.Backup{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "src-backup"},
		Spec: backupsv1alpha1.BackupSpec{
			ApplicationRef: corev1.TypedLocalObjectReference{Kind: "MongoDB", Name: "app1", APIGroup: &apps},
			DriverMetadata: map[string]string{psmdbBackupNameKey: "op-backup"},
		},
		// Valid JSON, wrong shape: the flag field is not a bool, so the typed decode fails.
		Status: backupsv1alpha1.BackupStatus{UnderlyingResources: &runtime.RawExtension{Raw: []byte(`{"kind":"MongoDBBackupSnapshot","useSystemBucket":"not-a-bool"}`)}},
	}
	restoreJob := newMongoDBRestoreJob("rj-pitr-bad", "tenant")
	restoreJob.Status.StartedAt = &metav1.Time{Time: time.Now()}
	restoreJob.Status.Phase = backupsv1alpha1.RestoreJobPhaseRunning
	restoreJob.Spec.Options = &runtime.RawExtension{Raw: []byte(`{"recoveryTime":"2026-08-05T12:34:56Z"}`)}

	c := newMongoDBStrategyTestClient(t, backup, restoreJob, live)
	r := &RestoreJobReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(10)}

	if _, err := r.reconcileMongoDBRestore(context.Background(), restoreJob.DeepCopy(), backup); err != nil {
		t.Fatalf("reconcileMongoDBRestore: %v", err)
	}
	persisted := &backupsv1alpha1.RestoreJob{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: "rj-pitr-bad"}, persisted); err != nil {
		t.Fatalf("get restore job: %v", err)
	}
	if persisted.Status.Phase != backupsv1alpha1.RestoreJobPhaseFailed {
		t.Fatalf("a PITR request over an undecodable snapshot must fail closed, got phase=%q", persisted.Status.Phase)
	}
	cond := apimeta.FindStatusCondition(persisted.Status.Conditions, "Ready")
	if cond == nil || !strings.Contains(cond.Message, "cannot be decoded") {
		t.Errorf("expected a Ready condition naming the undecodable snapshot, got %+v", cond)
	}
}

// After an app opts into useSystemBucket the chart prunes its legacy
// <release>-s3-creds, and its live storage moves to the platform bucket, so a
// restore of an older legacy backup finds no same-bucket credential to adopt
// and keeps the source's — now deleted — Secret. It must fail with a legible,
// named reason before the operator sees a reference to a Secret that is gone.
func TestReconcileMongoDBRestore_FailsNamedWhenCredentialsSecretMissing(t *testing.T) {
	apps := mongodbapp.GroupName
	snap := &psmdbtypes.PerconaServerMongoDBBackup{
		Status: psmdbtypes.PerconaServerMongoDBBackupStatus{
			Destination: "s3://tenant-own/tenant/app1/2026",
			S3:          &psmdbtypes.BackupStorageS3{Bucket: "tenant-own", CredentialsSecret: "mongodb-app1-s3-creds"},
		},
	}
	raw, err := marshalMongoDBBackupSnapshot(snap, &strategyv1alpha1.MongoDBTemplate{Type: "logical"}, "s3-storage", nil, false)
	if err != nil {
		t.Fatalf("marshal snapshot: %v", err)
	}
	newBackup := func() *backupsv1alpha1.Backup {
		return &backupsv1alpha1.Backup{
			ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "src-backup"},
			Spec: backupsv1alpha1.BackupSpec{
				ApplicationRef: corev1.TypedLocalObjectReference{Kind: "MongoDB", Name: "app1", APIGroup: &apps},
			},
			Status: backupsv1alpha1.BackupStatus{UnderlyingResources: raw},
		}
	}
	// The same app, now on the system bucket: its only storage is on cozy-backups,
	// so nothing on tenant-own is adoptable.
	newTarget := func() *psmdbtypes.PerconaServerMongoDB {
		return &psmdbtypes.PerconaServerMongoDB{
			ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: mongodbNameForApp("app1")},
			Spec: psmdbtypes.PerconaServerMongoDBSpec{Backup: psmdbtypes.PerconaServerMongoDBBackupConfig{
				Enabled:  true,
				Storages: map[string]runtime.RawExtension{"s3-storage": {Raw: []byte(`{"type":"minio","minio":{"bucket":"cozy-backups","endpointUrl":"s3.example","secure":true,"region":"","prefix":"tenant/app1","credentialsSecret":"cozy-backups-creds","insecureSkipTLSVerify":false}}`)}},
			}},
			Status: psmdbtypes.PerconaServerMongoDBStatus{State: psmdbtypes.StateReady, BackupVersion: "2.11.0"},
		}
	}
	newRJ := func(name string) *backupsv1alpha1.RestoreJob {
		rj := newMongoDBRestoreJob(name, "tenant")
		rj.Status.StartedAt = &metav1.Time{Time: time.Now()}
		rj.Status.Phase = backupsv1alpha1.RestoreJobPhaseRunning
		return rj
	}

	getRJ := func(t *testing.T, c client.Client, name string) *backupsv1alpha1.RestoreJob {
		p := &backupsv1alpha1.RestoreJob{}
		if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: name}, p); err != nil {
			t.Fatalf("get restore job: %v", err)
		}
		return p
	}

	// Like the sibling preconditions (target absent, backups disabled) the check
	// waits until the restore deadline — the Secret can be re-created — naming
	// the reason on the job, and only then fails.
	t.Run("missing Secret waits with a named reason", func(t *testing.T) {
		backup, rj := newBackup(), newRJ("rj-nocred")
		c := newMongoDBStrategyTestClient(t, backup, rj, newTarget())
		r := &RestoreJobReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(10)}
		res, err := r.reconcileMongoDBRestore(context.Background(), rj.DeepCopy(), backup)
		if err != nil {
			t.Fatalf("reconcileMongoDBRestore: %v", err)
		}
		if res.RequeueAfter == 0 {
			t.Fatalf("a missing Secret within the deadline must requeue, got %+v", res)
		}
		p := getRJ(t, c, "rj-nocred")
		if p.Status.Phase == backupsv1alpha1.RestoreJobPhaseFailed {
			t.Errorf("must not fail before the restore deadline")
		}
		cond := apimeta.FindStatusCondition(p.Status.Conditions, "Ready")
		if cond == nil || cond.Reason != "RestoreCredentialsMissing" || !strings.Contains(cond.Message, "mongodb-app1-s3-creds") {
			t.Errorf("expected Ready=False RestoreCredentialsMissing naming the Secret, got %+v", cond)
		}
	})

	t.Run("missing Secret past the deadline fails with the named reason", func(t *testing.T) {
		backup, rj := newBackup(), newRJ("rj-nocred-late")
		rj.Status.StartedAt = &metav1.Time{Time: time.Now().Add(-2 * psmdbDefaultRestoreDeadline)}
		c := newMongoDBStrategyTestClient(t, backup, rj, newTarget())
		r := &RestoreJobReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(10)}
		if _, err := r.reconcileMongoDBRestore(context.Background(), rj.DeepCopy(), backup); err != nil {
			t.Fatalf("reconcileMongoDBRestore: %v", err)
		}
		p := getRJ(t, c, "rj-nocred-late")
		if p.Status.Phase != backupsv1alpha1.RestoreJobPhaseFailed {
			t.Fatalf("expected Failed past the deadline, got phase=%q", p.Status.Phase)
		}
		if cond := apimeta.FindStatusCondition(p.Status.Conditions, "Ready"); cond == nil || cond.Reason != "RestoreCredentialsMissing" {
			t.Errorf("expected RestoreCredentialsMissing, got %+v", cond)
		}
	})

	// Once the operator restore exists the reference has been handed over; a
	// Secret pruned mid-replay must not mark a restore still in progress Failed.
	t.Run("an existing operator restore skips the check", func(t *testing.T) {
		backup, rj := newBackup(), newRJ("rj-replaying")
		inflight := &psmdbtypes.PerconaServerMongoDBRestore{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "tenant", Name: "rj-replaying-abc",
				Labels: map[string]string{
					backupsv1alpha1.OwningJobNameLabel:      rj.Name,
					backupsv1alpha1.OwningJobNamespaceLabel: rj.Namespace,
				},
			},
			Status: psmdbtypes.PerconaServerMongoDBRestoreStatus{State: psmdbtypes.StateRunning},
		}
		c := newMongoDBStrategyTestClient(t, backup, rj, newTarget(), inflight)
		r := &RestoreJobReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(10)}
		if _, err := r.reconcileMongoDBRestore(context.Background(), rj.DeepCopy(), backup); err != nil {
			t.Fatalf("reconcileMongoDBRestore: %v", err)
		}
		p := getRJ(t, c, "rj-replaying")
		if cond := apimeta.FindStatusCondition(p.Status.Conditions, "Ready"); cond != nil && cond.Reason == "RestoreCredentialsMissing" {
			t.Errorf("a restore already replaying must not be reported as missing credentials: %+v", cond)
		}
		if p.Status.Phase == backupsv1alpha1.RestoreJobPhaseFailed {
			t.Errorf("a restore already replaying must not be failed by the pre-check")
		}
	})

	t.Run("present Secret lets the restore proceed", func(t *testing.T) {
		backup, rj := newBackup(), newRJ("rj-cred-ok")
		secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "mongodb-app1-s3-creds"}}
		c := newMongoDBStrategyTestClient(t, backup, rj, newTarget(), secret)
		r := &RestoreJobReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(10)}
		if _, err := r.reconcileMongoDBRestore(context.Background(), rj.DeepCopy(), backup); err != nil {
			t.Fatalf("reconcileMongoDBRestore: %v", err)
		}
		persisted := &backupsv1alpha1.RestoreJob{}
		if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: "rj-cred-ok"}, persisted); err != nil {
			t.Fatalf("get restore job: %v", err)
		}
		if cond := apimeta.FindStatusCondition(persisted.Status.Conditions, "Ready"); cond != nil && cond.Reason == "RestoreCredentialsMissing" {
			t.Errorf("an existing credentialsSecret must not be reported missing: %+v", cond)
		}
	})
}

// mongodbToCopyFixture returns the objects a to-copy restore of mongodb-src
// into mongodb-target needs to get through every precondition in one
// reconcile: a legacy Backup, a target cluster whose own storage is on the
// archive's bucket, that storage's Secret, the target application declaring
// databases (raw JSON, empty for none) and the RestoreJob.
func mongodbToCopyFixture(t *testing.T, databases string) (*backupsv1alpha1.Backup, *backupsv1alpha1.RestoreJob, []client.Object) {
	t.Helper()
	apps := mongodbapp.GroupName
	snap := &psmdbtypes.PerconaServerMongoDBBackup{
		Status: psmdbtypes.PerconaServerMongoDBBackupStatus{
			Destination: "s3://bkt/mongodb-src/2026-10-26T10:00:00Z",
			S3:          &psmdbtypes.BackupStorageS3{Bucket: "bkt", CredentialsSecret: "mongodb-mongodb-src-s3-creds"},
		},
	}
	raw, err := marshalMongoDBBackupSnapshot(snap, &strategyv1alpha1.MongoDBTemplate{Type: "logical"}, "s3-storage", nil, false)
	if err != nil {
		t.Fatalf("marshal snapshot: %v", err)
	}
	backup := &backupsv1alpha1.Backup{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "src-backup"},
		Spec: backupsv1alpha1.BackupSpec{
			ApplicationRef: corev1.TypedLocalObjectReference{Kind: "MongoDB", Name: "mongodb-src", APIGroup: &apps},
		},
		Status: backupsv1alpha1.BackupStatus{UnderlyingResources: raw},
	}
	cluster := &psmdbtypes.PerconaServerMongoDB{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: mongodbNameForApp("mongodb-target")},
		Spec: psmdbtypes.PerconaServerMongoDBSpec{Backup: psmdbtypes.PerconaServerMongoDBBackupConfig{
			Enabled:  true,
			Storages: map[string]runtime.RawExtension{"s3-storage": {Raw: []byte(`{"type":"s3","s3":{"bucket":"bkt","credentialsSecret":"mongodb-mongodb-target-s3-creds"}}`)}},
		}},
		Status: psmdbtypes.PerconaServerMongoDBStatus{State: psmdbtypes.StateReady, BackupVersion: "2.11.0"},
	}
	app := &mongodbapp.MongoDB{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "mongodb-target"}}
	if databases != "" {
		app.Spec.Databases = &runtime.RawExtension{Raw: []byte(databases)}
	}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "mongodb-mongodb-target-s3-creds"}}
	rj := newMongoDBRestoreJob("rj-copy", "tenant")
	rj.Spec.TargetApplicationRef = &corev1.TypedLocalObjectReference{Kind: "MongoDB", Name: "mongodb-target", APIGroup: &apps}
	rj.Status.StartedAt = &metav1.Time{Time: time.Now()}
	rj.Status.Phase = backupsv1alpha1.RestoreJobPhaseRunning
	return backup, rj, []client.Object{backup, rj, cluster, app, secret}
}

func mongodbRestoresIn(t *testing.T, c client.Client) []psmdbtypes.PerconaServerMongoDBRestore {
	t.Helper()
	list := &psmdbtypes.PerconaServerMongoDBRestoreList{}
	if err := c.List(context.Background(), list, client.InNamespace("tenant")); err != nil {
		t.Fatalf("list operator restores: %v", err)
	}
	return list.Items
}

func TestReconcileMongoDBRestore_WaitsForTargetAndBackupAgentsBeforeHandOver(t *testing.T) {
	for _, tc := range []struct {
		name, state, backupVersion string
		expired                    bool
	}{
		{name: "no status yet"},
		{name: "initializing with backup agents", state: "initializing", backupVersion: "2.11.0"},
		{name: "ready without backup agents", state: psmdbtypes.StateReady},
		{name: "error with backup agents", state: psmdbtypes.StateError, backupVersion: "2.11.0"},
		{name: "deadline expires before agents are ready", state: psmdbtypes.StateReady, expired: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backup, rj, objs := mongodbToCopyFixture(t, `{"demo":{}}`)
			if tc.expired {
				rj.Spec.Options = &runtime.RawExtension{Raw: []byte(`{"restoreTimeoutSeconds":1}`)}
				rj.Status.StartedAt = &metav1.Time{Time: time.Now().Add(-time.Minute)}
			}
			c := newMongoDBStrategyTestClient(t, objs...)
			r := &RestoreJobReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(10)}
			ctx := context.Background()
			cluster := &psmdbtypes.PerconaServerMongoDB{}
			if err := c.Get(ctx, types.NamespacedName{Namespace: "tenant", Name: mongodbNameForApp("mongodb-target")}, cluster); err != nil {
				t.Fatal(err)
			}
			cluster.Status.State, cluster.Status.BackupVersion = tc.state, tc.backupVersion
			if err := c.Update(ctx, cluster); err != nil {
				t.Fatal(err)
			}
			result, err := r.reconcileMongoDBRestore(ctx, rj.DeepCopy(), backup)
			if err != nil {
				t.Fatalf("reconcileMongoDBRestore: %v", err)
			}
			if n := len(mongodbRestoresIn(t, c)); n != 0 {
				t.Fatalf("an unready target must not reach the operator, got %d restores", n)
			}
			if err := c.Get(ctx, client.ObjectKeyFromObject(rj), rj); err != nil {
				t.Fatal(err)
			}
			cond := apimeta.FindStatusCondition(rj.Status.Conditions, "Ready")
			if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != "TargetPerconaServerMongoDBNotReady" {
				t.Fatalf("expected a target readiness condition, got %+v", cond)
			}
			if tc.expired {
				if rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseFailed || result.RequeueAfter != 0 {
					t.Fatalf("expired wait must fail, got phase=%q result=%+v", rj.Status.Phase, result)
				}
				return
			}
			if rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseRunning || result.RequeueAfter != psmdbPollInterval {
				t.Fatalf("target must be retried, got phase=%q result=%+v", rj.Status.Phase, result)
			}
			cluster.Status.State, cluster.Status.BackupVersion = psmdbtypes.StateReady, "2.11.0"
			if err := c.Update(ctx, cluster); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err := c.Get(ctx, client.ObjectKeyFromObject(rj), rj); err != nil {
					t.Fatal(err)
				}
				if _, err := r.reconcileMongoDBRestore(ctx, rj.DeepCopy(), backup); err != nil {
					t.Fatalf("reconcile ready target: %v", err)
				}
			}
			if n := len(mongodbRestoresIn(t, c)); n != 1 {
				t.Fatalf("ready target must get exactly one restore, got %d", n)
			}
		})
	}
}

// A full logical restore into another application replays the source's
// admin.system.users over the target's, and the target's own Secrets stop
// authenticating. A to-copy restore must therefore hand the operator a
// selective restore of the databases the target declares, with users and
// roles left out, and must say so explicitly in the CR.
func TestReconcileMongoDBRestore_ToCopyRestoresDeclaredDatabasesWithoutUsers(t *testing.T) {
	backup, rj, objs := mongodbToCopyFixture(t, `{"orders":{"roles":{"admin":["app"]}},"demo":{}}`)
	c := newMongoDBStrategyTestClient(t, objs...)
	r := &RestoreJobReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(10)}

	if _, err := r.reconcileMongoDBRestore(context.Background(), rj.DeepCopy(), backup); err != nil {
		t.Fatalf("reconcileMongoDBRestore: %v", err)
	}
	restores := mongodbRestoresIn(t, c)
	if len(restores) != 1 {
		t.Fatalf("expected one operator restore, got %d", len(restores))
	}
	got := restores[0].Spec
	if got.ClusterName != "mongodb-mongodb-target" {
		t.Errorf("clusterName: got %q want mongodb-mongodb-target", got.ClusterName)
	}
	if got.Selective == nil {
		t.Fatalf("a to-copy restore must be selective, got a full restore")
	}
	if got.Selective.WithUsersAndRoles {
		t.Errorf("a to-copy restore must not take users and roles from the backup")
	}
	if want := []string{"demo.*", "orders.*"}; !slices.Equal(got.Selective.Namespaces, want) {
		t.Errorf("namespaces: got %v want %v (every declared database, sorted)", got.Selective.Namespaces, want)
	}
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal restore spec: %v", err)
	}
	if !strings.Contains(string(raw), `"withUsersAndRoles":false`) {
		t.Errorf("withUsersAndRoles=false must be written into the CR, got %s", raw)
	}
	persisted := &backupsv1alpha1.RestoreJob{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: rj.Name}, persisted); err != nil {
		t.Fatalf("get restore job: %v", err)
	}
	if persisted.Status.Phase == backupsv1alpha1.RestoreJobPhaseFailed {
		t.Errorf("a target that declares its databases must not be refused: %+v", persisted.Status.Conditions)
	}
}

// An in-place restore puts the cluster back as the backup has it, users
// included, and does not depend on what the application declares.
func TestReconcileMongoDBRestore_InPlaceStaysFullRestore(t *testing.T) {
	apps := mongodbapp.GroupName
	sameSource := &corev1.TypedLocalObjectReference{Kind: "MongoDB", Name: "mongodb-src", APIGroup: &apps}
	for _, tc := range []struct {
		name      string
		state     string
		targetRef *corev1.TypedLocalObjectReference
	}{
		{"no targetApplicationRef", psmdbtypes.StateReady, nil},
		{"targetApplicationRef names the source", psmdbtypes.StateReady, sameSource},
		{"recover the original database", psmdbtypes.StateError, nil},
		{"explicitly recover the original database", psmdbtypes.StateError, sameSource},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backup, rj, _ := mongodbToCopyFixture(t, "")
			rj.Spec.TargetApplicationRef = tc.targetRef
			cluster := &psmdbtypes.PerconaServerMongoDB{
				ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: mongodbNameForApp("mongodb-src")},
				Spec: psmdbtypes.PerconaServerMongoDBSpec{Backup: psmdbtypes.PerconaServerMongoDBBackupConfig{
					Enabled:  true,
					Storages: map[string]runtime.RawExtension{"s3-storage": {Raw: []byte(`{"type":"s3","s3":{"bucket":"bkt","credentialsSecret":"mongodb-mongodb-src-s3-creds"}}`)}},
				}},
				Status: psmdbtypes.PerconaServerMongoDBStatus{State: tc.state, BackupVersion: "2.11.0"},
			}
			secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "mongodb-mongodb-src-s3-creds"}}
			// No application object at all, so a read of it would fail the job.
			c := newMongoDBStrategyTestClient(t, backup, rj, cluster, secret)
			r := &RestoreJobReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(10)}

			if _, err := r.reconcileMongoDBRestore(context.Background(), rj.DeepCopy(), backup); err != nil {
				t.Fatalf("reconcileMongoDBRestore: %v", err)
			}
			restores := mongodbRestoresIn(t, c)
			if len(restores) != 1 {
				t.Fatalf("expected one operator restore, got %d", len(restores))
			}
			if restores[0].Spec.Selective != nil {
				t.Errorf("an in-place restore must stay a full restore, got selective %+v", restores[0].Spec.Selective)
			}
			if restores[0].Spec.ClusterName != "mongodb-mongodb-src" {
				t.Errorf("clusterName: got %q want mongodb-mongodb-src", restores[0].Spec.ClusterName)
			}
		})
	}
}

// With nothing declared there is no restore that leaves the target usable, so
// the RestoreJob fails before the operator sees anything, naming what to add.
func TestReconcileMongoDBRestore_ToCopyWithoutDeclaredDatabasesFails(t *testing.T) {
	for name, databases := range map[string]string{
		"databases unset": "",
		"databases empty": `{}`,
	} {
		t.Run(name, func(t *testing.T) {
			backup, rj, objs := mongodbToCopyFixture(t, databases)
			c := newMongoDBStrategyTestClient(t, objs...)
			r := &RestoreJobReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(10)}

			if _, err := r.reconcileMongoDBRestore(context.Background(), rj.DeepCopy(), backup); err != nil {
				t.Fatalf("reconcileMongoDBRestore: %v", err)
			}
			persisted := &backupsv1alpha1.RestoreJob{}
			if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: rj.Name}, persisted); err != nil {
				t.Fatalf("get restore job: %v", err)
			}
			if persisted.Status.Phase != backupsv1alpha1.RestoreJobPhaseFailed {
				t.Fatalf("expected Failed, got phase=%q", persisted.Status.Phase)
			}
			cond := apimeta.FindStatusCondition(persisted.Status.Conditions, "Ready")
			if cond == nil || cond.Reason != mongodbReasonToCopyRefused ||
				!strings.Contains(cond.Message, "declares none") || !strings.Contains(cond.Message, "spec.databases") {
				t.Errorf("expected a ToCopyRestoreRefused condition naming spec.databases, got %+v", cond)
			}
			if n := len(mongodbRestoresIn(t, c)); n != 0 {
				t.Errorf("a refused restore must not reach the operator, found %d operator restores", n)
			}
		})
	}
}

// The database list comes from the target application, so a target cluster
// with no application behind it is refused rather than restored in full.
func TestReconcileMongoDBRestore_ToCopyWithoutTargetApplicationFails(t *testing.T) {
	backup, rj, objs := mongodbToCopyFixture(t, `{"demo":{}}`)
	var withoutApp []client.Object
	for _, o := range objs {
		if _, isApp := o.(*mongodbapp.MongoDB); !isApp {
			withoutApp = append(withoutApp, o)
		}
	}
	c := newMongoDBStrategyTestClient(t, withoutApp...)
	r := &RestoreJobReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(10)}

	if _, err := r.reconcileMongoDBRestore(context.Background(), rj.DeepCopy(), backup); err != nil {
		t.Fatalf("reconcileMongoDBRestore: %v", err)
	}
	persisted := &backupsv1alpha1.RestoreJob{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: rj.Name}, persisted); err != nil {
		t.Fatalf("get restore job: %v", err)
	}
	cond := apimeta.FindStatusCondition(persisted.Status.Conditions, "Ready")
	if persisted.Status.Phase != backupsv1alpha1.RestoreJobPhaseFailed || cond == nil || cond.Reason != mongodbReasonToCopyRefused {
		t.Fatalf("expected Failed with ToCopyRestoreRefused, got phase=%q cond=%+v", persisted.Status.Phase, cond)
	}
	if n := len(mongodbRestoresIn(t, c)); n != 0 {
		t.Errorf("a refused restore must not reach the operator, found %d operator restores", n)
	}
}

// The shape is decided only until the operator CR exists. A target edited
// while the operator is already writing into it must not fail that restore.
func TestReconcileMongoDBRestore_ToCopyShapeAndReadinessAreNotRecheckedAfterHandOver(t *testing.T) {
	backup, rj, objs := mongodbToCopyFixture(t, "")
	for _, o := range objs {
		if cluster, ok := o.(*psmdbtypes.PerconaServerMongoDB); ok {
			cluster.Status = psmdbtypes.PerconaServerMongoDBStatus{State: "initializing"}
		}
	}
	inflight := &psmdbtypes.PerconaServerMongoDBRestore{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "tenant", Name: "rj-copy-abc",
			Labels: map[string]string{
				backupsv1alpha1.OwningJobNameLabel:      rj.Name,
				backupsv1alpha1.OwningJobNamespaceLabel: rj.Namespace,
			},
		},
		Spec:   psmdbtypes.PerconaServerMongoDBRestoreSpec{ClusterName: "mongodb-mongodb-target", Selective: &psmdbtypes.SelectiveRestoreOpts{Namespaces: []string{"demo.*"}}},
		Status: psmdbtypes.PerconaServerMongoDBRestoreStatus{State: psmdbtypes.StateRunning},
	}
	c := newMongoDBStrategyTestClient(t, append(objs, inflight)...)
	r := &RestoreJobReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(10)}

	if _, err := r.reconcileMongoDBRestore(context.Background(), rj.DeepCopy(), backup); err != nil {
		t.Fatalf("reconcileMongoDBRestore: %v", err)
	}
	persisted := &backupsv1alpha1.RestoreJob{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: rj.Name}, persisted); err != nil {
		t.Fatalf("get restore job: %v", err)
	}
	if persisted.Status.Phase == backupsv1alpha1.RestoreJobPhaseFailed {
		t.Errorf("a restore already running must not be refused for what the target declares now: %+v", persisted.Status.Conditions)
	}
	if cond := apimeta.FindStatusCondition(persisted.Status.Conditions, "Ready"); cond != nil && cond.Reason == "TargetPerconaServerMongoDBNotReady" {
		t.Errorf("an in-flight restore must not wait on pre-restore readiness: %+v", cond)
	}
}

// Options broken before the hand-over fail the RestoreJob. Broken after it they
// must not: the operator restores either way, and a failed job stops tracking
// it. The cache may not have the operator restore yet, and then the job must
// not create another one without the recoveryTime.
func TestReconcileMongoDBRestore_BrokenRecoveryTimeFailsOnlyBeforeHandOver(t *testing.T) {
	for _, options := range []string{
		`{"recoveryTime":"2026-10-26T12:00:00Z","restoreTimeoutSeconds":"7200"}`,
		`{"recoveryTime":"yesterday"}`,
	} {
		for _, tc := range []struct {
			name       string
			handedOver bool
			jobUID     string
			replayed   bool
			staleCache bool
			wantFailed bool
		}{
			{name: "before the hand-over", wantFailed: true},
			{name: "only an earlier job of this name was handed over", handedOver: true, jobUID: "earlier-uid", wantFailed: true},
			{name: "operator restore running", handedOver: true, jobUID: "rj-copy-uid"},
			{name: "operator restore not in the cache yet", handedOver: true, jobUID: "rj-copy-uid", staleCache: true},
			{name: "replayed and the operator restore is gone", replayed: true},
		} {
			t.Run(options+" "+tc.name, func(t *testing.T) {
				backup, rj, objs := mongodbToCopyFixture(t, `{"demo":{}}`)
				rj.UID = "rj-copy-uid"
				rj.Spec.Options = &runtime.RawExtension{Raw: []byte(options)}
				want := 0
				if tc.replayed {
					apimeta.SetStatusCondition(&rj.Status.Conditions, metav1.Condition{
						Type: psmdbRestoreCondReplayed, Status: metav1.ConditionTrue, Reason: psmdbReasonFullReplayed,
					})
					for _, o := range objs {
						if cluster, ok := o.(*psmdbtypes.PerconaServerMongoDB); ok {
							cluster.Spec.Image = "percona/percona-server-mongodb:8.0.12-4"
							cluster.Spec.Secrets = &psmdbtypes.PerconaServerMongoDBSecrets{SSL: cluster.Name + "-ssl"}
						}
					}
				}
				if tc.handedOver {
					want = 1
					objs = append(objs, &psmdbtypes.PerconaServerMongoDBRestore{
						ObjectMeta: metav1.ObjectMeta{
							Namespace: "tenant", Name: "rj-copy-abc",
							Labels: map[string]string{
								backupsv1alpha1.OwningJobNameLabel:      rj.Name,
								backupsv1alpha1.OwningJobNamespaceLabel: rj.Namespace,
							},
							Annotations: map[string]string{psmdbRestoreJobUIDAnnotation: tc.jobUID},
						},
						Spec:   psmdbtypes.PerconaServerMongoDBRestoreSpec{ClusterName: mongodbNameForApp("mongodb-target")},
						Status: psmdbtypes.PerconaServerMongoDBRestoreStatus{State: psmdbtypes.StateRunning},
					})
				}
				c := newMongoDBStrategyTestClient(t, objs...)
				r := &RestoreJobReconciler{Client: c, APIReader: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(10)}
				if tc.staleCache {
					r.Client = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
						List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
							if _, ok := list.(*psmdbtypes.PerconaServerMongoDBRestoreList); ok {
								return nil
							}
							return cl.List(ctx, list, opts...)
						},
					})
				}

				if _, err := r.reconcileMongoDBRestore(context.Background(), rj.DeepCopy(), backup); err != nil {
					t.Fatalf("reconcileMongoDBRestore: %v", err)
				}
				got := &backupsv1alpha1.RestoreJob{}
				if err := c.Get(context.Background(), client.ObjectKeyFromObject(rj), got); err != nil {
					t.Fatalf("get RestoreJob: %v", err)
				}
				if failed := got.Status.Phase == backupsv1alpha1.RestoreJobPhaseFailed; failed != tc.wantFailed {
					t.Errorf("phase = %q (%s), want failed=%v", got.Status.Phase, got.Status.Message, tc.wantFailed)
				}
				if n := len(mongodbRestoresIn(t, c)); n != want {
					t.Errorf("found %d operator restores, want %d", n, want)
				}
			})
		}
	}
}

// An operator restore outlives its RestoreJob, and the next RestoreJob may take
// the same name. It must replay its own backup, not report the old replay.
func TestReconcileMongoDBRestore_IgnoresRestoreOfEarlierJobWithSameName(t *testing.T) {
	created := metav1.NewTime(time.Now().Truncate(time.Second))
	for _, tc := range []struct {
		name       string
		uid        string
		restoredAt time.Time
		wantReused bool
	}{
		{name: "another job", uid: "earlier-uid", restoredAt: created.Add(time.Minute)},
		{name: "this job, by a clock running behind", uid: "rj-copy-uid", restoredAt: created.Add(-time.Minute), wantReused: true},
		{name: "no UID, older than this job", restoredAt: created.Add(-time.Minute)},
		{name: "no UID, created during this job", restoredAt: created.Add(time.Minute), wantReused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backup, rj, objs := mongodbToCopyFixture(t, `{"demo":{}}`)
			rj.UID, rj.CreationTimestamp = "rj-copy-uid", created
			old := &psmdbtypes.PerconaServerMongoDBRestore{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "tenant", Name: "rj-copy-old", CreationTimestamp: metav1.NewTime(tc.restoredAt),
					Labels: map[string]string{
						backupsv1alpha1.OwningJobNameLabel:      rj.Name,
						backupsv1alpha1.OwningJobNamespaceLabel: rj.Namespace,
					},
				},
				Spec:   psmdbtypes.PerconaServerMongoDBRestoreSpec{ClusterName: mongodbNameForApp("mongodb-target")},
				Status: psmdbtypes.PerconaServerMongoDBRestoreStatus{State: psmdbtypes.StateRunning},
			}
			if tc.uid != "" {
				old.Annotations = map[string]string{psmdbRestoreJobUIDAnnotation: tc.uid}
			}
			c := newMongoDBStrategyTestClient(t, append(objs, old)...)
			r := &RestoreJobReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(10)}

			// The second pass must find what the first one created.
			for range 2 {
				if err := c.Get(context.Background(), client.ObjectKeyFromObject(rj), rj); err != nil {
					t.Fatalf("get RestoreJob: %v", err)
				}
				if _, err := r.reconcileMongoDBRestore(context.Background(), rj, backup); err != nil {
					t.Fatalf("reconcileMongoDBRestore: %v", err)
				}
			}
			want := 2
			if tc.wantReused {
				want = 1
			}
			if n := len(mongodbRestoresIn(t, c)); n != want {
				t.Errorf("found %d operator restores, want %d", n, want)
			}
		})
	}
}

// mongodbGateHarness keeps a to-copy RestoreJob whose operator restore has
// finished in a fake client, so a test can let one pass latch the replay, move
// the clock on the stored job and run the next pass over it.
type mongodbGateHarness struct {
	c      client.Client
	r      *RestoreJobReconciler
	backup *backupsv1alpha1.Backup
	name   string
}

func newMongoDBGateHarness(t *testing.T, clusterState, clusterMessage string, selective *psmdbtypes.SelectiveRestoreOpts) *mongodbGateHarness {
	t.Helper()
	backup, rj, objs := mongodbToCopyFixture(t, `{"demo":{}}`)
	rj.UID = "current-restore"
	for _, o := range objs {
		if cluster, ok := o.(*psmdbtypes.PerconaServerMongoDB); ok {
			cluster.Spec.Image = "percona/percona-server-mongodb:8.0.12-4"
			cluster.Spec.Secrets = &psmdbtypes.PerconaServerMongoDBSecrets{SSL: cluster.Name + "-ssl"}
			cluster.Status.State = clusterState
			cluster.Status.Message = clusterMessage
			cluster.Status.BackupVersion = "" // Only the hand-over waits for PBM's version.
		}
	}
	done := &psmdbtypes.PerconaServerMongoDBRestore{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "tenant", Name: "rj-copy-done",
			Labels: map[string]string{
				backupsv1alpha1.OwningJobNameLabel:      rj.Name,
				backupsv1alpha1.OwningJobNamespaceLabel: rj.Namespace,
			},
		},
		Spec:   psmdbtypes.PerconaServerMongoDBRestoreSpec{ClusterName: mongodbNameForApp("mongodb-target"), Selective: selective},
		Status: psmdbtypes.PerconaServerMongoDBRestoreStatus{State: psmdbtypes.StateReady},
	}
	c := newMongoDBStrategyTestClient(t, append(objs, done)...)
	return &mongodbGateHarness{
		c:      c,
		r:      &RestoreJobReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(10)},
		backup: backup,
		name:   rj.Name,
	}
}

func (h *mongodbGateHarness) job(t *testing.T) *backupsv1alpha1.RestoreJob {
	t.Helper()
	rj := &backupsv1alpha1.RestoreJob{}
	if err := h.c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: h.name}, rj); err != nil {
		t.Fatalf("get restore job: %v", err)
	}
	return rj
}

func (h *mongodbGateHarness) reconcile(t *testing.T) (ctrl.Result, *backupsv1alpha1.RestoreJob) {
	t.Helper()
	res, err := h.r.reconcileMongoDBRestore(context.Background(), h.job(t), h.backup)
	if err != nil {
		t.Fatalf("reconcileMongoDBRestore: %v", err)
	}
	return res, h.job(t)
}

// age puts the latched replay and the job's start that far in the past.
func (h *mongodbGateHarness) age(t *testing.T, sinceReplay, sinceStart time.Duration) {
	t.Helper()
	rj := h.job(t)
	cond := apimeta.FindStatusCondition(rj.Status.Conditions, psmdbRestoreCondReplayed)
	if cond == nil {
		t.Fatalf("no %s condition to age", psmdbRestoreCondReplayed)
	}
	cond.LastTransitionTime = metav1.NewTime(time.Now().Add(-sinceReplay))
	rj.Status.StartedAt = &metav1.Time{Time: time.Now().Add(-sinceStart)}
	if err := h.c.Status().Update(context.Background(), rj); err != nil {
		t.Fatalf("age restore job: %v", err)
	}
}

func (h *mongodbGateHarness) completeHealthCheck(t *testing.T) {
	t.Helper()
	job := &batchv1.Job{}
	if err := h.c.Get(context.Background(), client.ObjectKey{Namespace: "tenant", Name: "mongodb-health-current-restore"}, job); err != nil {
		t.Fatal(err)
	}
	cluster := mongodbNameForApp("mongodb-target")
	checkMongoDBHealthJob(t, job, cluster, cluster+"-rs0.tenant")
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	if err := h.c.Status().Update(context.Background(), job); err != nil {
		t.Fatal(err)
	}
}

// checkMongoDBHealthJob asserts that the check logs in as the cluster admin
// over verified TLS, with the users and TLS Secrets of that cluster, against
// the internal service its certificate covers.
func checkMongoDBHealthJob(t *testing.T, job *batchv1.Job, cluster, endpoint string) {
	t.Helper()
	pod := job.Spec.Template.Spec
	if len(pod.Containers) != 1 {
		t.Fatalf("expected one health-check container, got %d", len(pod.Containers))
	}
	c := pod.Containers[0]
	script := strings.Join(append(append([]string{}, c.Command...), c.Args...), " ")
	for _, want := range []string{
		`mongodb://${MONGODB_HOST}/admin?`,
		"--tls --tlsCAFile /tls/ca.crt --tlsCertificateKeyFile /tmp/client.pem",
		`--username "$MONGODB_CLUSTER_ADMIN_USER" --password "$MONGODB_CLUSTER_ADMIN_PASSWORD"`,
	} {
		if !strings.Contains(script, want) {
			t.Errorf("health check script lacks %q:\n%s", want, script)
		}
	}
	for _, insecure := range []string{"tlsAllowInvalid", "tlsInsecure", "tlsDisabledProtocols"} {
		if strings.Contains(script, insecure) {
			t.Errorf("health check must verify TLS, found %q", insecure)
		}
	}
	env := map[string]corev1.EnvVar{}
	for _, e := range c.Env {
		env[e.Name] = e
	}
	if got := env["MONGODB_HOST"].Value; got != endpoint {
		t.Errorf("MONGODB_HOST = %q, want %q", got, endpoint)
	}
	for _, key := range []string{"MONGODB_CLUSTER_ADMIN_USER", "MONGODB_CLUSTER_ADMIN_PASSWORD"} {
		from := env[key].ValueFrom
		if from == nil || from.SecretKeyRef == nil || from.SecretKeyRef.Name != "internal-"+cluster+"-users" || from.SecretKeyRef.Key != key {
			t.Errorf("%s must come from Secret internal-%s-users key %s, got %+v", key, cluster, key, from)
		}
	}
	if len(c.VolumeMounts) != 1 || c.VolumeMounts[0].Name != "tls" || c.VolumeMounts[0].MountPath != "/tls" || !c.VolumeMounts[0].ReadOnly {
		t.Errorf("expected the TLS Secret mounted read-only at /tls, got %+v", c.VolumeMounts)
	}
	if len(pod.Volumes) != 1 || pod.Volumes[0].Secret == nil || pod.Volumes[0].Secret.SecretName != cluster+"-ssl" {
		t.Fatalf("expected the cluster's TLS Secret %s-ssl as the only volume, got %+v", cluster, pod.Volumes)
	}
	items := map[string]bool{}
	for _, i := range pod.Volumes[0].Secret.Items {
		items[i.Key] = i.Key == i.Path
	}
	for _, key := range []string{"ca.crt", "tls.crt", "tls.key"} {
		if !items[key] {
			t.Errorf("TLS volume must project %s under its own name, got %+v", key, pod.Volumes[0].Secret.Items)
		}
	}
	if pod.AutomountServiceAccountToken == nil || *pod.AutomountServiceAccountToken {
		t.Error("the health check must not mount a service account token")
	}
}

func TestMongoDBHealthCheckJob(t *testing.T) {
	ctx := context.Background()
	load := func(t *testing.T, h *mongodbGateHarness) *psmdbtypes.PerconaServerMongoDB {
		cluster := &psmdbtypes.PerconaServerMongoDB{}
		if err := h.c.Get(ctx, client.ObjectKey{Namespace: "tenant", Name: mongodbNameForApp("mongodb-target")}, cluster); err != nil {
			t.Fatal(err)
		}
		return cluster
	}
	t.Run("sharded cluster is checked through mongos", func(t *testing.T) {
		h := newMongoDBGateHarness(t, psmdbtypes.StateReady, "", nil)
		cluster := load(t, h)
		cluster.Spec.Sharding = &psmdbtypes.PerconaServerMongoDBSharding{Enabled: true}
		job, err := h.r.ensureMongoDBHealthCheck(ctx, h.job(t), cluster, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		checkMongoDBHealthJob(t, job, cluster.Name, cluster.Name+"-mongos.tenant")
	})
	for _, tc := range []struct {
		name   string
		mutate func(*psmdbtypes.PerconaServerMongoDB)
	}{
		{"cluster in another namespace", func(c *psmdbtypes.PerconaServerMongoDB) { c.Namespace = "other" }},
		{"no Secrets section", func(c *psmdbtypes.PerconaServerMongoDB) { c.Spec.Secrets = nil }},
		{"no TLS Secret", func(c *psmdbtypes.PerconaServerMongoDB) { c.Spec.Secrets.SSL = "" }},
	} {
		t.Run("refuses "+tc.name, func(t *testing.T) {
			h := newMongoDBGateHarness(t, psmdbtypes.StateReady, "", nil)
			cluster := load(t, h)
			tc.mutate(cluster)
			if _, err := h.r.ensureMongoDBHealthCheck(ctx, h.job(t), cluster, time.Minute); err == nil {
				t.Fatal("expected the health check to be refused")
			}
			jobs := &batchv1.JobList{}
			if err := h.c.List(ctx, jobs, client.InNamespace("tenant")); err != nil {
				t.Fatal(err)
			}
			for _, j := range jobs.Items {
				if strings.HasPrefix(j.Name, "mongodb-health-") {
					t.Fatalf("a refused check created Job %s", j.Name)
				}
			}
		})
	}
}

func TestMongoDBHealthCheckSubsecondDeadline(t *testing.T) {
	h := newMongoDBGateHarness(t, psmdbtypes.StateReady, "", nil)
	cluster := &psmdbtypes.PerconaServerMongoDB{}
	ctx := context.Background()
	if err := h.c.Get(ctx, client.ObjectKey{Namespace: "tenant", Name: mongodbNameForApp("mongodb-target")}, cluster); err != nil {
		t.Fatal(err)
	}
	job, err := h.r.ensureMongoDBHealthCheck(ctx, h.job(t), cluster, 500*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	seconds := job.Spec.Template.Spec.ActiveDeadlineSeconds
	if seconds == nil {
		t.Fatal("health-check deadline is missing")
	}
	if *seconds != 1 {
		t.Errorf("expected a one-second health-check deadline, got %d", *seconds)
	}
}

// PSMDB's ready status can survive a replay that replaced its system users.
func TestReconcileMongoDBRestore_SucceedsOnlyOnceTheTargetIsReadyAgain(t *testing.T) {
	selective := &psmdbtypes.SelectiveRestoreOpts{Namespaces: []string{"demo.*"}}

	t.Run("the finished replay is latched and the job waits", func(t *testing.T) {
		h := newMongoDBGateHarness(t, psmdbtypes.StateReady, "", selective)
		res, got := h.reconcile(t)
		if got.Status.Phase == backupsv1alpha1.RestoreJobPhaseSucceeded {
			t.Fatalf("must not succeed on the operator's verdict alone")
		}
		latch := apimeta.FindStatusCondition(got.Status.Conditions, psmdbRestoreCondReplayed)
		if latch == nil || latch.Status != metav1.ConditionTrue || latch.Reason != psmdbReasonSelectiveReplayed || !strings.Contains(latch.Message, "copied the databases demo") {
			t.Errorf("expected %s=True %s naming the copied databases, got %+v", psmdbRestoreCondReplayed, psmdbReasonSelectiveReplayed, latch)
		}
		if cond := apimeta.FindStatusCondition(got.Status.Conditions, "Ready"); cond == nil || cond.Reason != psmdbReasonWaitingForTarget {
			t.Errorf("expected Ready=False %s, got %+v", psmdbReasonWaitingForTarget, cond)
		}
		if res.RequeueAfter == 0 {
			t.Errorf("a waiting job must requeue, got %+v", res)
		}
	})

	t.Run("stale ready never replaces an authenticated check", func(t *testing.T) {
		h := newMongoDBGateHarness(t, psmdbtypes.StateReady, "", selective)
		h.reconcile(t)
		h.age(t, 10*time.Minute, 0)
		if _, got := h.reconcile(t); got.Status.Phase == backupsv1alpha1.RestoreJobPhaseSucceeded {
			t.Fatal("stale ready must not complete a restore whose health check has not succeeded")
		}
	})

	t.Run("ready with a successful authenticated check succeeds", func(t *testing.T) {
		h := newMongoDBGateHarness(t, psmdbtypes.StateReady, "", selective)
		h.reconcile(t)
		h.completeHealthCheck(t)
		_, got := h.reconcile(t)
		if got.Status.Phase != backupsv1alpha1.RestoreJobPhaseSucceeded || got.Status.CompletedAt == nil {
			t.Fatalf("expected Succeeded with CompletedAt, got phase=%q completedAt=%v", got.Status.Phase, got.Status.CompletedAt)
		}
		cond := apimeta.FindStatusCondition(got.Status.Conditions, "Ready")
		if cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != "RestoreCompleted" ||
			!strings.Contains(cond.Message, "copied the databases demo") || !strings.Contains(cond.Message, "reports ready") {
			t.Errorf("expected Ready=True RestoreCompleted naming the copied databases and the ready target, got %+v", cond)
		}
	})

	t.Run("a failed check cannot be hidden by stale ready", func(t *testing.T) {
		h := newMongoDBGateHarness(t, psmdbtypes.StateReady, "", selective)
		h.reconcile(t)
		job := &batchv1.Job{}
		key := client.ObjectKey{Namespace: "tenant", Name: "mongodb-health-current-restore"}
		if err := h.c.Get(context.Background(), key, job); err != nil {
			t.Fatal(err)
		}
		job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: "DeadlineExceeded"}}
		if err := h.c.Status().Update(context.Background(), job); err != nil {
			t.Fatal(err)
		}
		_, got := h.reconcile(t)
		if got.Status.Phase != backupsv1alpha1.RestoreJobPhaseFailed {
			t.Fatalf("failed health check must fail the restore, got %s", got.Status.Phase)
		}
	})

	t.Run("not ready before the deadline keeps waiting", func(t *testing.T) {
		h := newMongoDBGateHarness(t, "error", "Error: dial: auth error", selective)
		h.reconcile(t)
		h.age(t, 2*psmdbRestoreTargetGrace, 0)
		res, got := h.reconcile(t)
		if got.Status.Phase == backupsv1alpha1.RestoreJobPhaseFailed || got.Status.Phase == backupsv1alpha1.RestoreJobPhaseSucceeded {
			t.Fatalf("must keep waiting until the deadline, got phase=%q", got.Status.Phase)
		}
		if cond := apimeta.FindStatusCondition(got.Status.Conditions, "Ready"); cond == nil || cond.Reason != psmdbReasonWaitingForTarget || !strings.Contains(cond.Message, "state now error") {
			t.Errorf("expected the wait to name the target's state, got %+v", cond)
		}
		if res.RequeueAfter == 0 {
			t.Errorf("a waiting job must requeue, got %+v", res)
		}
	})

	for name, tc := range map[string]struct {
		selective *psmdbtypes.SelectiveRestoreOpts
		cause     string
	}{
		"full restore names the replayed users":  {nil, "no longer match the target's users Secret"},
		"selective restore does not blame users": {selective, "left the target's users as they were"},
	} {
		t.Run("never ready by the deadline fails, "+name, func(t *testing.T) {
			h := newMongoDBGateHarness(t, "error", "Error: dial: (AuthenticationFailed) SCRAM authentication failed, storedKey mismatch", tc.selective)
			h.reconcile(t)
			h.age(t, 2*psmdbRestoreTargetGrace, 2*psmdbDefaultRestoreDeadline)
			_, got := h.reconcile(t)
			if got.Status.Phase != backupsv1alpha1.RestoreJobPhaseFailed {
				t.Fatalf("expected Failed past the deadline, got phase=%q", got.Status.Phase)
			}
			cond := apimeta.FindStatusCondition(got.Status.Conditions, "Ready")
			if cond == nil || cond.Reason != psmdbReasonTargetNotReady {
				t.Fatalf("expected Ready=False %s, got %+v", psmdbReasonTargetNotReady, cond)
			}
			for _, want := range []string{"did not pass the post-restore readiness check", "storedKey mismatch", "state error", tc.cause} {
				if !strings.Contains(cond.Message, want) {
					t.Errorf("message must contain %q, got %q", want, cond.Message)
				}
			}
		})
	}

	t.Run("a replay that ends past the deadline still gets time for its check", func(t *testing.T) {
		h := newMongoDBGateHarness(t, "error", "", selective)
		h.reconcile(t)
		h.age(t, time.Second, 2*psmdbDefaultRestoreDeadline)
		if _, got := h.reconcile(t); got.Status.Phase == backupsv1alpha1.RestoreJobPhaseFailed {
			t.Fatalf("a target must get time for its health check: %+v", got.Status.Conditions)
		}
	})

	// The operator restore can be deleted while the job waits. Creating it again
	// would replay the backup over whatever the target took in since.
	t.Run("a finished restore whose CR is deleted is not run again", func(t *testing.T) {
		h := newMongoDBGateHarness(t, psmdbtypes.StateReady, "", selective)
		h.reconcile(t)
		for _, restore := range mongodbRestoresIn(t, h.c) {
			if err := h.c.Delete(context.Background(), &restore); err != nil {
				t.Fatalf("delete operator restore: %v", err)
			}
		}
		if _, got := h.reconcile(t); got.Status.Phase == backupsv1alpha1.RestoreJobPhaseFailed {
			t.Fatalf("a missing CR after the replay must not fail the job: %+v", got.Status.Conditions)
		}
		h.completeHealthCheck(t)
		_, got := h.reconcile(t)
		if n := len(mongodbRestoresIn(t, h.c)); n != 0 {
			t.Fatalf("the restore was handed to the operator again, %d operator restores exist", n)
		}
		if got.Status.Phase != backupsv1alpha1.RestoreJobPhaseSucceeded {
			t.Errorf("the wait must go on to Succeeded without the CR, got phase=%q", got.Status.Phase)
		}
	})

	for name, deleted := range map[string]bool{
		"with the operator restore in place": false,
		"with the operator restore deleted":  true,
	} {
		t.Run("an edited target is not the one judged, "+name, func(t *testing.T) {
			h := newMongoDBGateHarness(t, "error", "", selective)
			replayedInto := &psmdbtypes.PerconaServerMongoDB{}
			if err := h.c.Get(context.Background(), client.ObjectKey{Namespace: "tenant", Name: mongodbNameForApp("mongodb-target")}, replayedInto); err != nil {
				t.Fatal(err)
			}
			other := replayedInto.DeepCopy()
			other.Name, other.ResourceVersion = mongodbNameForApp("mongodb-other"), ""
			other.Status.State = psmdbtypes.StateReady
			if err := h.c.Create(context.Background(), other); err != nil {
				t.Fatal(err)
			}
			rj := h.job(t)
			rj.Spec.TargetApplicationRef.Name = "mongodb-other"
			if err := h.c.Update(context.Background(), rj); err != nil {
				t.Fatal(err)
			}

			h.reconcile(t)
			if deleted {
				for _, restore := range mongodbRestoresIn(t, h.c) {
					if err := h.c.Delete(context.Background(), &restore); err != nil {
						t.Fatal(err)
					}
				}
			}
			h.completeHealthCheck(t)
			if _, got := h.reconcile(t); got.Status.Phase == backupsv1alpha1.RestoreJobPhaseSucceeded {
				t.Fatalf("succeeded on a cluster the backup was not replayed into: %+v", got.Status.Conditions)
			}
			replayedInto.Status.State = psmdbtypes.StateReady
			if err := h.c.Update(context.Background(), replayedInto); err != nil {
				t.Fatal(err)
			}
			_, got := h.reconcile(t)
			cond := apimeta.FindStatusCondition(got.Status.Conditions, "Ready")
			if got.Status.Phase != backupsv1alpha1.RestoreJobPhaseSucceeded || cond == nil || !strings.Contains(cond.Message, replayedInto.Name) {
				t.Errorf("want Succeeded naming %s, got phase=%q %+v", replayedInto.Name, got.Status.Phase, cond)
			}
		})
	}
}

func TestMongoDBToCopySelective(t *testing.T) {
	app := func(databases string) *mongodbapp.MongoDB {
		a := &mongodbapp.MongoDB{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "mongodb-target"}}
		a.Spec.Databases = &runtime.RawExtension{Raw: []byte(databases)}
		return a
	}
	refused := []struct {
		name, databases string
		sharded, pitr   bool
		want            string
	}{
		{"wildcard would widen to a full restore", `{"*":{}}`, false, false, "not a database name"},
		{"dot", `{"a.b":{}}`, false, false, "not a database name"},
		{"whitespace", `{"a b":{}}`, false, false, "not a database name"},
		{"dollar", `{"a$b":{}}`, false, false, "not a database name"},
		{"empty name", `{"":{}}`, false, false, "not a database name"},
		{"no-break space", `{"a\u00a0b":{}}`, false, false, "not a database name"},
		{"control character", `{"a\u0000b":{}}`, false, false, "not a database name"},
		{"longer than 63 bytes", `{"` + strings.Repeat("a", 64) + `":{}}`, false, false, "not a database name"},
		{"admin", `{"admin":{},"demo":{}}`, false, false, "are not restored selectively"},
		{"config", `{"config":{}}`, false, false, "are not restored selectively"},
		{"local", `{"local":{}}`, false, false, "are not restored selectively"},
		{"not a map", `["demo"]`, false, false, "not a map"},
		{"point in time on a sharded cluster", `{"demo":{}}`, true, true, "replica sets only"},
	}
	for _, tc := range refused {
		t.Run(tc.name, func(t *testing.T) {
			sel, err := mongodbToCopySelective(app(tc.databases), tc.sharded, tc.pitr)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected a refusal containing %q, got selective=%+v err=%v", tc.want, sel, err)
			}
		})
	}
	if sel, err := mongodbToCopySelective(app(`{"`+strings.Repeat("a", 63)+`":{}}`), false, false); err != nil {
		t.Errorf("a 63-byte database name must be accepted, got selective=%+v err=%v", sel, err)
	}
	for name, tc := range map[string]struct{ sharded, pitr bool }{
		"point in time on a replica set": {false, true},
		"sharded without point in time":  {true, false},
	} {
		t.Run(name, func(t *testing.T) {
			sel, err := mongodbToCopySelective(app(`{"demo":{}}`), tc.sharded, tc.pitr)
			if err != nil {
				t.Fatalf("unexpected refusal: %v", err)
			}
			if sel.WithUsersAndRoles || !slices.Equal(sel.Namespaces, []string{"demo.*"}) {
				t.Errorf("got %+v, want demo.* without users and roles", sel)
			}
		})
	}
}

// Opting out (useSystemBucket true→false) stops the injection but leaves the
// driver's storage on the live cluster until the chart re-renders. A BackupJob
// in that window must not mint a CR — it would carry no delete-backup finalizer
// and write an object nothing owns into the platform bucket. The wait is named
// and deadline-bounded like the others.
func TestReconcileMongoDB_OptOutRefusesStalePlatformStorage(t *testing.T) {
	setup := func(t *testing.T, startedAt time.Time) (*BackupJobReconciler, client.Client, *ResolvedBackupConfig, *backupsv1alpha1.BackupJob) {
		job, strategy, app, cluster, resolved := mongodbInjectFixture(true)
		app.Spec.Backup.UseSystemBucket = false // opted back out; the strategy still names cozy-backups
		job.Status.StartedAt = &metav1.Time{Time: startedAt}
		// Live cluster still carries the entry the driver injected.
		cluster.Spec.Backup.Storages = map[string]runtime.RawExtension{
			"s3-storage": {Raw: []byte(`{"type":"minio","minio":{"bucket":"cozy-backups","endpointUrl":"s3.example","secure":true,"region":"","prefix":"tenant/app1","credentialsSecret":"cozy-backups-creds","insecureSkipTLSVerify":false}}`)},
		}
		c := newMongoDBStrategyTestClient(t, job, strategy, app, cluster)
		return &BackupJobReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(10)}, c, resolved, job
	}
	countCRs := func(t *testing.T, c client.Client) int {
		list := &psmdbtypes.PerconaServerMongoDBBackupList{}
		if err := c.List(context.Background(), list, client.InNamespace("tenant")); err != nil {
			t.Fatalf("list: %v", err)
		}
		return len(list.Items)
	}

	t.Run("within the deadline: no mint, named wait", func(t *testing.T) {
		r, c, resolved, job := setup(t, time.Now())
		res, err := r.reconcileMongoDB(context.Background(), job.DeepCopy(), resolved)
		if err != nil {
			t.Fatalf("reconcileMongoDB: %v", err)
		}
		if res.RequeueAfter == 0 {
			t.Fatalf("expected a waiting requeue while the platform storage lingers, got %+v", res)
		}
		if n := countCRs(t, c); n != 0 {
			t.Errorf("no operator Backup must be minted onto the platform bucket with useSystemBucket=false, got %d", n)
		}
		persisted := &backupsv1alpha1.BackupJob{}
		if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: job.Name}, persisted); err != nil {
			t.Fatalf("get job: %v", err)
		}
		cond := apimeta.FindStatusCondition(persisted.Status.Conditions, "Ready")
		if cond == nil || cond.Reason != "PerconaServerMongoDBStorageStale" {
			t.Errorf("expected Ready=False PerconaServerMongoDBStorageStale, got %+v", cond)
		}
	})

	t.Run("past the deadline: fails, still no mint", func(t *testing.T) {
		r, c, resolved, job := setup(t, time.Now().Add(-2*psmdbDefaultBackupDeadline))
		if _, err := r.reconcileMongoDB(context.Background(), job.DeepCopy(), resolved); err != nil {
			t.Fatalf("reconcileMongoDB: %v", err)
		}
		if n := countCRs(t, c); n != 0 {
			t.Errorf("no operator Backup must be minted on the deadline failure either, got %d", n)
		}
		persisted := &backupsv1alpha1.BackupJob{}
		if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: job.Name}, persisted); err != nil {
			t.Fatalf("get job: %v", err)
		}
		if persisted.Status.Phase != backupsv1alpha1.BackupJobPhaseFailed {
			t.Errorf("expected the BackupJob to fail once the stale storage outlives the deadline, got phase=%q", persisted.Status.Phase)
		}
	})

	// A CR minted while the flag was true carries the delete-backup finalizer and
	// is still streaming into the platform bucket; flipping the flag must not
	// route later polls into the refusal and fail it at the deadline.
	t.Run("a dump already in flight is not pre-empted by the refusal", func(t *testing.T) {
		r, c, resolved, job := setup(t, time.Now().Add(-2*psmdbDefaultBackupDeadline))
		running := &psmdbtypes.PerconaServerMongoDBBackup{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "tenant", Name: "op-inflight",
				Finalizers: []string{psmdbDeleteBackupFinalizer},
				Labels: map[string]string{
					backupsv1alpha1.OwningJobNameLabel:      job.Name,
					backupsv1alpha1.OwningJobNamespaceLabel: job.Namespace,
				},
			},
			Status: psmdbtypes.PerconaServerMongoDBBackupStatus{State: psmdbtypes.StateRunning},
		}
		if err := c.Create(context.Background(), running); err != nil {
			t.Fatalf("seed in-flight CR: %v", err)
		}
		res, err := r.reconcileMongoDB(context.Background(), job.DeepCopy(), resolved)
		if err != nil {
			t.Fatalf("reconcileMongoDB: %v", err)
		}
		if res.RequeueAfter == 0 {
			t.Fatalf("an in-flight system-bucket dump must keep polling, got %+v", res)
		}
		persisted := &backupsv1alpha1.BackupJob{}
		if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: job.Name}, persisted); err != nil {
			t.Fatalf("get job: %v", err)
		}
		if persisted.Status.Phase == backupsv1alpha1.BackupJobPhaseFailed {
			t.Errorf("the opt-out refusal must not fail a dump already streaming (flow comes from the CR's finalizer)")
		}
		cond := apimeta.FindStatusCondition(persisted.Status.Conditions, "Ready")
		if cond == nil || cond.Reason != "PerconaServerMongoDBBackupRunning" {
			t.Errorf("expected the running wait, not the stale-storage refusal, got %+v", cond)
		}
		got := &psmdbtypes.PerconaServerMongoDBBackup{}
		if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: "op-inflight"}, got); err != nil || !got.DeletionTimestamp.IsZero() {
			t.Errorf("the in-flight CR must be left alone, err=%v deleted=%v", err, err == nil && !got.DeletionTimestamp.IsZero())
		}
	})

	// The injected entry is identified by its credentialsSecret, not by bucket
	// name: a legacy tenant whose own bucket happens to carry the platform's name
	// (external S3, admin-chosen name) must not be refused.
	t.Run("a legacy storage on a same-named bucket with its own Secret is not refused", func(t *testing.T) {
		job, strategy, app, cluster, resolved := mongodbInjectFixture(true)
		app.Spec.Backup.UseSystemBucket = false
		job.Status.StartedAt = &metav1.Time{Time: time.Now()}
		cluster.Spec.Backup.Storages = map[string]runtime.RawExtension{
			"s3-storage": {Raw: []byte(`{"type":"s3","s3":{"bucket":"cozy-backups","credentialsSecret":"mongodb-app1-s3-creds"}}`)},
		}
		c := newMongoDBStrategyTestClient(t, job, strategy, app, cluster)
		r := &BackupJobReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(10)}
		if _, err := r.reconcileMongoDB(context.Background(), job.DeepCopy(), resolved); err != nil {
			t.Fatalf("reconcileMongoDB: %v", err)
		}
		if n := countCRs(t, c); n != 1 {
			t.Errorf("a legacy storage with the tenant's own Secret must mint normally, got %d CRs", n)
		}
	})
}

// A running dump polls through requeueMongoDBBackupWaiting for hours; the
// condition it writes is stable, so only the first reconcile may write status.
// Counts status updates on the BackupJob across two reconciles of the same
// fixture and requires exactly one.
func TestRequeueMongoDBBackupWaiting_WritesStatusOnlyOnChange(t *testing.T) {
	job, strategy, app, cluster, resolved := mongodbInjectFixture(true)
	job.Status.StartedAt = &metav1.Time{Time: time.Now().Add(-4 * psmdbDefaultBackupDeadline)}
	cluster.Spec.Backup.Storages = map[string]runtime.RawExtension{
		"s3-storage": {Raw: []byte(`{"type":"minio","minio":{"bucket":"cozy-backups","endpointUrl":"s3.example","secure":true,"region":"","prefix":"tenant/app1","credentialsSecret":"cozy-backups-creds","insecureSkipTLSVerify":false}}`)},
	}
	running := &psmdbtypes.PerconaServerMongoDBBackup{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "tenant", Name: "op-running",
			Finalizers: []string{psmdbDeleteBackupFinalizer},
			Labels: map[string]string{
				backupsv1alpha1.OwningJobNameLabel:      job.Name,
				backupsv1alpha1.OwningJobNamespaceLabel: job.Namespace,
			},
		},
		Status: psmdbtypes.PerconaServerMongoDBBackupStatus{State: psmdbtypes.StateRunning},
	}
	sch := runtime.NewScheme()
	_ = scheme.AddToScheme(sch)
	_ = backupsv1alpha1.AddToScheme(sch)
	_ = strategyv1alpha1.AddToScheme(sch)
	_ = psmdbtypes.AddToScheme(sch)
	_ = mongodbapp.AddToScheme(sch)
	statusWrites := 0
	c := clientfake.NewClientBuilder().
		WithScheme(sch).
		WithObjects(job, strategy, app, cluster, running).
		WithStatusSubresource(&backupsv1alpha1.BackupJob{}).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceUpdate: func(ctx context.Context, cl client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				if _, ok := obj.(*backupsv1alpha1.BackupJob); ok && sub == "status" {
					statusWrites++
				}
				return cl.SubResource(sub).Update(ctx, obj, opts...)
			},
		}).
		Build()
	r := &BackupJobReconciler{Client: c, Scheme: sch, Recorder: record.NewFakeRecorder(10)}

	for pass := 1; pass <= 2; pass++ {
		fresh := &backupsv1alpha1.BackupJob{}
		if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: job.Name}, fresh); err != nil {
			t.Fatalf("get job: %v", err)
		}
		if _, err := r.reconcileMongoDB(context.Background(), fresh, resolved); err != nil {
			t.Fatalf("reconcileMongoDB pass %d: %v", pass, err)
		}
	}
	// Pass 1 also flips Phase to Running (one write) and writes the condition;
	// pass 2 must add nothing.
	if statusWrites < 1 {
		t.Fatalf("expected the first reconcile to write status, got %d writes", statusWrites)
	}
	first := statusWrites
	fresh := &backupsv1alpha1.BackupJob{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: job.Name}, fresh); err != nil {
		t.Fatalf("get job: %v", err)
	}
	if _, err := r.reconcileMongoDB(context.Background(), fresh, resolved); err != nil {
		t.Fatalf("reconcileMongoDB pass 3: %v", err)
	}
	if statusWrites != first {
		t.Errorf("an unchanged running wait must not write status again: %d writes before, %d after", first, statusWrites)
	}
}

// The flow a backup ran on is fixed at mint time by its CR's finalizer, and the
// artifact must record that — not the app flag re-read on the completing
// reconcile. Flip the flag to false while the system-bucket dump completes: the
// snapshot must still say useSystemBucket, or the PITR refusal and the S3
// backfill both switch off for an archive that lives in cozy-backups.
func TestReconcileMongoDB_ArtifactRecordsTheCRsFlowNotTheFlag(t *testing.T) {
	job, strategy, app, cluster, resolved := mongodbInjectFixture(true)
	app.Spec.Backup.UseSystemBucket = false // flipped after the mint
	job.Status.StartedAt = &metav1.Time{Time: time.Now()}
	cluster.Spec.Backup.Storages = map[string]runtime.RawExtension{
		"s3-storage": {Raw: []byte(`{"type":"minio","minio":{"bucket":"cozy-backups","endpointUrl":"s3.example","secure":true,"region":"","prefix":"tenant/app1","credentialsSecret":"cozy-backups-creds","insecureSkipTLSVerify":false}}`)},
	}
	ready := &psmdbtypes.PerconaServerMongoDBBackup{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "tenant", Name: "op-ready",
			Finalizers: []string{psmdbDeleteBackupFinalizer}, // minted on the system-bucket flow
			Labels: map[string]string{
				backupsv1alpha1.OwningJobNameLabel:      job.Name,
				backupsv1alpha1.OwningJobNamespaceLabel: job.Namespace,
			},
		},
		Status: psmdbtypes.PerconaServerMongoDBBackupStatus{
			State:       psmdbtypes.StateReady,
			Destination: "s3://cozy-backups/tenant/app1/2026-09-20",
			S3:          &psmdbtypes.BackupStorageS3{Bucket: "cozy-backups", CredentialsSecret: psmdbDefaultCredentialsSecret},
		},
	}
	c := newMongoDBStrategyTestClient(t, job, strategy, app, cluster, ready)
	r := &BackupJobReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(10)}
	if _, err := r.reconcileMongoDB(context.Background(), job.DeepCopy(), resolved); err != nil {
		t.Fatalf("reconcileMongoDB: %v", err)
	}
	persisted := &backupsv1alpha1.BackupJob{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: job.Name}, persisted); err != nil {
		t.Fatalf("get job: %v", err)
	}
	if persisted.Status.BackupRef == nil {
		t.Fatalf("expected a Backup artifact, got phase=%q conditions=%+v", persisted.Status.Phase, persisted.Status.Conditions)
	}
	artifact := &backupsv1alpha1.Backup{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: persisted.Status.BackupRef.Name}, artifact); err != nil {
		t.Fatalf("get artifact: %v", err)
	}
	snap, err := unmarshalMongoDBBackupSnapshot(artifact.Status.UnderlyingResources)
	if err != nil || snap == nil {
		t.Fatalf("snapshot: %v (%+v)", err, snap)
	}
	if !snap.UseSystemBucket {
		t.Errorf("the snapshot must record the flow the CR ran on (useSystemBucket), not the app flag re-read at completion")
	}
}

// On useSystemBucket the chart refuses backup.enabled=false, so a missing storage
// means the strategy carried nothing to inject; the wait must say that rather
// than send the tenant to a value they already have set.
func TestReconcileMongoDB_StrategyWithoutS3NamesTheCause(t *testing.T) {
	cases := []struct {
		name     string
		storages map[string]runtime.RawExtension
	}{
		{"no storage on the cluster", nil},
		// The cluster still holds a legacy entry pointing at the tenant's own
		// bucket. Nothing was injected, so a CR minted here would carry the prune
		// finalizer against that bucket, and deleting the Backup would delete the
		// tenant's archive. The refusal must not depend on the storage being absent.
		{"legacy tenant-bucket storage still on the cluster", map[string]runtime.RawExtension{
			"s3-storage": {Raw: []byte(`{"type":"s3","s3":{"bucket":"tenant-private-bucket","credentialsSecret":"mongodb-app1-s3-creds"}}`)},
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			job, strategy, app, cluster, resolved := mongodbInjectFixture(true)
			strategy.Spec.Template.S3 = nil
			job.Status.StartedAt = &metav1.Time{Time: time.Now()}
			cluster.Spec.Backup.Storages = tc.storages
			c := newMongoDBStrategyTestClient(t, job, strategy, app, cluster)
			r := &BackupJobReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(10)}
			if _, err := r.reconcileMongoDB(context.Background(), job.DeepCopy(), resolved); err != nil {
				t.Fatalf("reconcileMongoDB: %v", err)
			}
			list := &psmdbtypes.PerconaServerMongoDBBackupList{}
			if err := c.List(context.Background(), list, client.InNamespace("tenant")); err != nil {
				t.Fatalf("list: %v", err)
			}
			if len(list.Items) != 0 {
				t.Errorf("no operator Backup may be minted without s3 coordinates to own, got %d (finalizers=%v)", len(list.Items), list.Items[0].Finalizers)
			}
			persisted := &backupsv1alpha1.BackupJob{}
			if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: job.Name}, persisted); err != nil {
				t.Fatalf("get job: %v", err)
			}
			cond := apimeta.FindStatusCondition(persisted.Status.Conditions, "Ready")
			if cond == nil || cond.Reason != "MongoDBStrategyHasNoS3" || !strings.Contains(cond.Message, "no s3 coordinates") {
				t.Errorf("expected Ready=False MongoDBStrategyHasNoS3 naming the missing coordinates, got %+v", cond)
			}
		})
	}
}

// The app flag is a desired value: it reads true as soon as the tenant writes
// it, before helm-controller renders the revision. A cluster still carrying the
// chart's scheduled tasks and PITR stream was rendered without the flag, and
// they write to the storage key the driver would rewrite, so injecting would
// redirect the tenant's own nightly dump and oplog into the shared bucket. The
// driver must leave that cluster alone and hold the job, bounded by the deadline.
func TestReconcileMongoDB_LegacyRenderIsNotInjectedOver(t *testing.T) {
	setup := func(t *testing.T, startedAt time.Time, pitrOnly bool) (*BackupJobReconciler, client.Client, *ResolvedBackupConfig, *backupsv1alpha1.BackupJob) {
		job, strategy, app, cluster, resolved := mongodbInjectFixture(true)
		job.Status.StartedAt = &metav1.Time{Time: startedAt}
		cluster.Spec.Backup.Storages = map[string]runtime.RawExtension{
			"s3-storage": {Raw: []byte(`{"type":"s3","s3":{"bucket":"tenant-own","credentialsSecret":"mongodb-app1-s3-creds"}}`)},
		}
		if pitrOnly {
			cluster.Spec.Backup.PITR = &psmdbtypes.PerconaServerMongoDBPITR{Enabled: true}
		} else {
			cluster.Spec.Backup.Tasks = []runtime.RawExtension{{Raw: []byte(`{"name":"daily-backup","enabled":true,"schedule":"0 2 * * *","keep":30,"storageName":"s3-storage","type":"logical"}`)}}
		}
		c := newMongoDBStrategyTestClient(t, job, strategy, app, cluster)
		return &BackupJobReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(10)}, c, resolved, job
	}
	assertUntouched := func(t *testing.T, c client.Client) {
		got := &psmdbtypes.PerconaServerMongoDB{}
		if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: "mongodb-app1"}, got); err != nil {
			t.Fatalf("get cluster: %v", err)
		}
		if bucket, _ := psmdbStorageBucket(got.Spec.Backup.Storages["s3-storage"]); bucket != "tenant-own" {
			t.Errorf("a legacy-rendered cluster must not be injected over; storage now points at %q", bucket)
		}
		list := &psmdbtypes.PerconaServerMongoDBBackupList{}
		if err := c.List(context.Background(), list, client.InNamespace("tenant")); err != nil {
			t.Fatalf("list: %v", err)
		}
		if len(list.Items) != 0 {
			t.Errorf("no operator Backup may be minted against a legacy render, got %d", len(list.Items))
		}
	}
	getJob := func(t *testing.T, c client.Client, name string) *backupsv1alpha1.BackupJob {
		p := &backupsv1alpha1.BackupJob{}
		if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: name}, p); err != nil {
			t.Fatalf("get job: %v", err)
		}
		return p
	}

	for _, pitrOnly := range []bool{false, true} {
		name := "tasks still rendered"
		if pitrOnly {
			name = "pitr still rendered"
		}
		t.Run(name+": held, cluster untouched", func(t *testing.T) {
			r, c, resolved, job := setup(t, time.Now(), pitrOnly)
			res, err := r.reconcileMongoDB(context.Background(), job.DeepCopy(), resolved)
			if err != nil {
				t.Fatalf("reconcileMongoDB: %v", err)
			}
			if res.RequeueAfter == 0 {
				t.Fatalf("expected a named wait for the release to render, got %+v", res)
			}
			assertUntouched(t, c)
			p := getJob(t, c, job.Name)
			if cond := apimeta.FindStatusCondition(p.Status.Conditions, "Ready"); cond == nil || cond.Reason != "PerconaServerMongoDBLegacyRender" {
				t.Errorf("expected Ready=False PerconaServerMongoDBLegacyRender, got %+v", cond)
			}
		})
	}

	t.Run("past the deadline: fails, cluster still untouched", func(t *testing.T) {
		r, c, resolved, job := setup(t, time.Now().Add(-2*psmdbDefaultBackupDeadline), false)
		if _, err := r.reconcileMongoDB(context.Background(), job.DeepCopy(), resolved); err != nil {
			t.Fatalf("reconcileMongoDB: %v", err)
		}
		assertUntouched(t, c)
		if p := getJob(t, c, job.Name); p.Status.Phase != backupsv1alpha1.BackupJobPhaseFailed {
			t.Errorf("a release that never renders the flag must fail the job on the deadline, got phase=%q", p.Status.Phase)
		}
	})
}

// The prune finalizer means "the platform owns this archive", so it must follow
// where the storage actually points, not the flag: if the apply's merged view
// carries anything but the strategy's coordinates on the entry (a mutating
// webhook, a concurrent writer), no CR may be minted against it. Each term is
// varied on its own: the credentialsSecret is what tells a tenant's entry from
// the platform's when a bucket name collides, so a foreign credential on the
// platform bucket must be refused just as a foreign bucket is.
func TestReconcileMongoDB_ForeignStorageIsNotOwned(t *testing.T) {
	cases := []struct {
		name    string
		foreign string
		named   string
	}{
		{"foreign bucket, platform credential", `{"type":"s3","s3":{"bucket":"somebody-elses","credentialsSecret":"cozy-backups-creds"}}`, "somebody-elses"},
		{"platform bucket, foreign credential", `{"type":"s3","s3":{"bucket":"cozy-backups","credentialsSecret":"mongodb-app1-s3-creds"}}`, "mongodb-app1-s3-creds"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			job, strategy, app, cluster, resolved := mongodbInjectFixture(true)
			job.Status.StartedAt = &metav1.Time{Time: time.Now()}
			cluster.Spec.Backup.Storages = map[string]runtime.RawExtension{
				"s3-storage": {Raw: []byte(`{"type":"minio","minio":{"bucket":"cozy-backups","endpointUrl":"s3.example","secure":true,"region":"","prefix":"tenant/app1","credentialsSecret":"cozy-backups-creds","insecureSkipTLSVerify":false}}`)},
			}
			sch := runtime.NewScheme()
			_ = scheme.AddToScheme(sch)
			_ = backupsv1alpha1.AddToScheme(sch)
			_ = strategyv1alpha1.AddToScheme(sch)
			_ = psmdbtypes.AddToScheme(sch)
			_ = mongodbapp.AddToScheme(sch)
			foreign := runtime.RawExtension{Raw: []byte(tc.foreign)}
			c := clientfake.NewClientBuilder().WithScheme(sch).WithObjects(job, strategy, app, cluster).
				WithStatusSubresource(&backupsv1alpha1.BackupJob{}).
				WithInterceptorFuncs(interceptor.Funcs{
					Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						err := cl.Patch(ctx, obj, patch, opts...)
						if psmdb, ok := obj.(*psmdbtypes.PerconaServerMongoDB); ok && err == nil {
							psmdb.Spec.Backup.Storages["s3-storage"] = foreign
						}
						return err
					},
				}).Build()
			r := &BackupJobReconciler{Client: c, Scheme: sch, Recorder: record.NewFakeRecorder(10)}
			res, err := r.reconcileMongoDB(context.Background(), job.DeepCopy(), resolved)
			if err != nil {
				t.Fatalf("reconcileMongoDB: %v", err)
			}
			if res.RequeueAfter == 0 {
				t.Fatalf("expected a named wait on the foreign storage, got %+v", res)
			}
			list := &psmdbtypes.PerconaServerMongoDBBackupList{}
			if err := c.List(context.Background(), list, client.InNamespace("tenant")); err != nil {
				t.Fatalf("list: %v", err)
			}
			if len(list.Items) != 0 {
				t.Errorf("no operator Backup may be minted against a storage that does not carry the platform coordinates, got %d (finalizers=%v)", len(list.Items), list.Items[0].Finalizers)
			}
			p := &backupsv1alpha1.BackupJob{}
			if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: job.Name}, p); err != nil {
				t.Fatalf("get job: %v", err)
			}
			if cond := apimeta.FindStatusCondition(p.Status.Conditions, "Ready"); cond == nil || cond.Reason != "PerconaServerMongoDBStorageForeign" || !strings.Contains(cond.Message, tc.named) {
				t.Errorf("expected Ready=False PerconaServerMongoDBStorageForeign naming %q, got %+v", tc.named, cond)
			}
		})
	}
}

// Once a job has its operator CR the storage that CR names is fixed for the
// dump, so the polls that follow must not touch the cluster or fail the job on
// anything decided at mint time: not the legacy-render hold (a cluster that
// re-acquired the chart's tasks and pitr after the mint), not the precondition
// (backups disabled on the cluster mid-dump), and not the no-coordinates hold
// (the strategy's s3 block dropped mid-dump). Each hold fails a job at the
// 30-minute deadline, so the job is aged past it: a streaming system-bucket
// dump must still be left to the state switch and its 24h ceiling, with the
// finalized CR reachable through the job that owns it.
func TestReconcileMongoDB_ExistingCRIsNotInjectedOver(t *testing.T) {
	cases := []struct {
		name  string
		shape func(cluster *psmdbtypes.PerconaServerMongoDB, strategy *strategyv1alpha1.MongoDB)
	}{
		{"tasks re-acquired after the mint", func(cluster *psmdbtypes.PerconaServerMongoDB, _ *strategyv1alpha1.MongoDB) {
			cluster.Spec.Backup.Tasks = []runtime.RawExtension{{Raw: []byte(`{"name":"daily-backup","enabled":true,"schedule":"0 2 * * *","storageName":"s3-storage"}`)}}
		}},
		{"backups disabled after the mint", func(cluster *psmdbtypes.PerconaServerMongoDB, _ *strategyv1alpha1.MongoDB) {
			cluster.Spec.Backup.Enabled = false
		}},
		{"strategy lost its s3 block after the mint", func(_ *psmdbtypes.PerconaServerMongoDB, strategy *strategyv1alpha1.MongoDB) {
			strategy.Spec.Template.S3 = nil
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			job, strategy, app, cluster, resolved := mongodbInjectFixture(true)
			job.Status.StartedAt = &metav1.Time{Time: time.Now().Add(-2 * psmdbDefaultBackupDeadline)}
			// The release rendered back to the legacy flow after the CR was minted:
			// the tenant's own storage is on the cluster again.
			cluster.Spec.Backup.Storages = map[string]runtime.RawExtension{
				"s3-storage": {Raw: []byte(`{"type":"s3","s3":{"bucket":"tenant-own","credentialsSecret":"mongodb-app1-s3-creds"}}`)},
			}
			tc.shape(cluster, strategy)
			minted := &psmdbtypes.PerconaServerMongoDBBackup{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "tenant", Name: "op-minted", Finalizers: []string{psmdbDeleteBackupFinalizer},
					Labels: map[string]string{
						backupsv1alpha1.OwningJobNameLabel:      job.Name,
						backupsv1alpha1.OwningJobNamespaceLabel: job.Namespace,
					},
				},
				Status: psmdbtypes.PerconaServerMongoDBBackupStatus{State: psmdbtypes.StateRunning},
			}
			sch := runtime.NewScheme()
			_ = scheme.AddToScheme(sch)
			_ = backupsv1alpha1.AddToScheme(sch)
			_ = strategyv1alpha1.AddToScheme(sch)
			_ = psmdbtypes.AddToScheme(sch)
			_ = mongodbapp.AddToScheme(sch)
			applies := 0
			c := clientfake.NewClientBuilder().WithScheme(sch).WithObjects(job, strategy, app, cluster, minted).
				WithStatusSubresource(&backupsv1alpha1.BackupJob{}).
				WithInterceptorFuncs(interceptor.Funcs{
					Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						if _, ok := obj.(*psmdbtypes.PerconaServerMongoDB); ok {
							applies++
						}
						return cl.Patch(ctx, obj, patch, opts...)
					},
				}).Build()
			r := &BackupJobReconciler{Client: c, Scheme: sch, Recorder: record.NewFakeRecorder(10)}
			res, err := r.reconcileMongoDB(context.Background(), job.DeepCopy(), resolved)
			if err != nil {
				t.Fatalf("reconcileMongoDB: %v", err)
			}
			if res.RequeueAfter == 0 {
				t.Fatalf("a job with a running CR must keep polling it, got %+v", res)
			}
			if applies != 0 {
				t.Errorf("no storage may be applied once the job has its CR, got %d apply patch(es) on the cluster", applies)
			}
			got := &psmdbtypes.PerconaServerMongoDB{}
			if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: "mongodb-app1"}, got); err != nil {
				t.Fatalf("get cluster: %v", err)
			}
			if bucket, _ := psmdbStorageBucket(got.Spec.Backup.Storages["s3-storage"]); bucket != "tenant-own" {
				t.Errorf("the tenant's storage was rewritten to %q", bucket)
			}
			p := &backupsv1alpha1.BackupJob{}
			if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: job.Name}, p); err != nil {
				t.Fatalf("get job: %v", err)
			}
			if p.Status.Phase == backupsv1alpha1.BackupJobPhaseFailed {
				t.Errorf("a streaming CR must not be failed by a mint-time hold past the deadline, got %q", p.Status.Message)
			}
			cr := &psmdbtypes.PerconaServerMongoDBBackup{}
			if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: "op-minted"}, cr); err != nil || !cr.DeletionTimestamp.IsZero() {
				t.Errorf("the running CR must be left alone, err=%v", err)
			}
		})
	}
}

// A change to the strategy coordinates rewrites an entry the operator has
// already cached, so the next mint must wait a poll for the cache to observe
// the new entry exactly as the first injection does; otherwise the operator
// may resolve the previous coordinates and write the dump there. Only a real
// change waits: an entry already as applied mints in the same pass.
func TestReconcileMongoDB_CoordinateChangeRequeuesBeforeMinting(t *testing.T) {
	mint := func(t *testing.T, seeded string) (ctrl.Result, int, string) {
		job, strategy, app, cluster, resolved := mongodbInjectFixture(true)
		cluster.Spec.Backup.Storages = map[string]runtime.RawExtension{"s3-storage": {Raw: []byte(seeded)}}
		c := newMongoDBStrategyTestClient(t, job, strategy, app, cluster)
		r := &BackupJobReconciler{Client: c, Scheme: c.Scheme()}
		res, err := r.reconcileMongoDB(context.Background(), job.DeepCopy(), resolved)
		if err != nil {
			t.Fatalf("reconcileMongoDB: %v", err)
		}
		list := &psmdbtypes.PerconaServerMongoDBBackupList{}
		if err := c.List(context.Background(), list, client.InNamespace("tenant")); err != nil {
			t.Fatalf("list: %v", err)
		}
		p := &backupsv1alpha1.BackupJob{}
		if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: job.Name}, p); err != nil {
			t.Fatalf("get job: %v", err)
		}
		reason := ""
		if cond := apimeta.FindStatusCondition(p.Status.Conditions, "Ready"); cond != nil {
			reason = cond.Reason
		}
		return res, len(list.Items), reason
	}
	asApplied := `{"type":"minio","minio":{"bucket":"cozy-backups","endpointUrl":"s3.example","secure":true,"region":"","prefix":"tenant/app1","credentialsSecret":"cozy-backups-creds","insecureSkipTLSVerify":false}}`
	movedBucket := `{"type":"minio","minio":{"bucket":"cozy-backups-old","endpointUrl":"s3.example","secure":true,"region":"","prefix":"tenant/app1","credentialsSecret":"cozy-backups-creds","insecureSkipTLSVerify":false}}`

	t.Run("entry already as applied: mints in the same pass", func(t *testing.T) {
		_, minted, reason := mint(t, asApplied)
		if minted != 1 {
			t.Errorf("an entry already carrying the current coordinates must mint without waiting, got %d CRs (reason=%q)", minted, reason)
		}
	})
	// forcePathStyle is omitted from the apply when the strategy leaves it
	// unset, so an entry still carrying it is about to change too.
	t.Run("strategy dropped forcePathStyle since the last injection: waits a poll first", func(t *testing.T) {
		withPathStyle := `{"type":"minio","minio":{"bucket":"cozy-backups","endpointUrl":"s3.example","secure":true,"region":"","prefix":"tenant/app1","credentialsSecret":"cozy-backups-creds","insecureSkipTLSVerify":false,"forcePathStyle":true}}`
		res, minted, reason := mint(t, withPathStyle)
		if res.RequeueAfter == 0 || minted != 0 || reason != "PerconaServerMongoDBStorageInjected" {
			t.Errorf("an entry about to lose forcePathStyle must wait a poll, got res=%+v minted=%d reason=%q", res, minted, reason)
		}
	})
	t.Run("bucket moved since the last injection: waits a poll first", func(t *testing.T) {
		res, minted, reason := mint(t, movedBucket)
		if res.RequeueAfter == 0 {
			t.Fatalf("expected a requeue after the coordinates changed, got %+v", res)
		}
		if minted != 0 {
			t.Errorf("no CR may be minted in the pass that rewrote the coordinates, got %d", minted)
		}
		if reason != "PerconaServerMongoDBStorageInjected" {
			t.Errorf("the wait must be named PerconaServerMongoDBStorageInjected, got %q", reason)
		}
	})
}

// The mint-time reads decide from the apiserver, not the manager's cache: a
// cache lagging a re-render back to the legacy flow shows the flag true with
// the tasks absent, and the apply would force-own the entry the tenant's
// restored tasks name. With a dynamic client the live cluster wins.
func TestReconcileMongoDB_MintTimeReadsTheClusterLive(t *testing.T) {
	job, strategy, app, cached, resolved := mongodbInjectFixture(true)
	// The cache still shows the useSystemBucket render: enabled, no storage.
	live := cached.DeepCopy()
	live.Spec.Backup.Storages = map[string]runtime.RawExtension{
		"s3-storage": {Raw: []byte(`{"type":"s3","s3":{"bucket":"tenant-own","credentialsSecret":"mongodb-app1-s3-creds"}}`)},
	}
	live.Spec.Backup.Tasks = []runtime.RawExtension{{Raw: []byte(`{"name":"daily-backup","enabled":true,"storageName":"s3-storage"}`)}}
	liveObj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(live)
	if err != nil {
		t.Fatalf("to unstructured: %v", err)
	}
	u := &unstructured.Unstructured{Object: liveObj}
	u.SetGroupVersionKind(psmdbtypes.GroupVersion.WithKind("PerconaServerMongoDB"))
	dyn := newPsmdbBackupDynamicClient(u)

	sch := runtime.NewScheme()
	_ = scheme.AddToScheme(sch)
	_ = backupsv1alpha1.AddToScheme(sch)
	_ = strategyv1alpha1.AddToScheme(sch)
	_ = psmdbtypes.AddToScheme(sch)
	_ = mongodbapp.AddToScheme(sch)
	applies := 0
	c := clientfake.NewClientBuilder().WithScheme(sch).WithObjects(job, strategy, app, cached).
		WithStatusSubresource(&backupsv1alpha1.BackupJob{}).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if _, ok := obj.(*psmdbtypes.PerconaServerMongoDB); ok {
					applies++
				}
				return cl.Patch(ctx, obj, patch, opts...)
			},
		}).Build()
	r := &BackupJobReconciler{Client: c, Interface: dyn, Scheme: sch, Recorder: record.NewFakeRecorder(10)}
	res, err := r.reconcileMongoDB(context.Background(), job.DeepCopy(), resolved)
	if err != nil {
		t.Fatalf("reconcileMongoDB: %v", err)
	}
	if res.RequeueAfter == 0 {
		t.Fatalf("expected the legacy-render hold off the live read, got %+v", res)
	}
	if applies != 0 {
		t.Errorf("the live cluster carries tasks; nothing may be applied on the cached view, got %d patch(es)", applies)
	}
	p := &backupsv1alpha1.BackupJob{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: job.Name}, p); err != nil {
		t.Fatalf("get job: %v", err)
	}
	if cond := apimeta.FindStatusCondition(p.Status.Conditions, "Ready"); cond == nil || cond.Reason != "PerconaServerMongoDBLegacyRender" {
		t.Errorf("expected Ready=False PerconaServerMongoDBLegacyRender from the live read, got %+v", cond)
	}
}

// The storage-race retry recognises one operator error and only that. Any other
// failure of a system-bucket CR is the tenant's to see: terminal, with the
// operator's own text, the CR left in place and no retry spent.
func TestReconcileMongoDB_NonStorageErrorIsTerminal(t *testing.T) {
	job, strategy, app, cluster, resolved := mongodbInjectFixture(true)
	job.Status.StartedAt = &metav1.Time{Time: time.Now()}
	cluster.Spec.Backup.Storages = map[string]runtime.RawExtension{
		"s3-storage": {Raw: []byte(`{"type":"minio","minio":{"bucket":"cozy-backups","endpointUrl":"s3.example","secure":true,"region":"","prefix":"tenant/app1","credentialsSecret":"cozy-backups-creds","insecureSkipTLSVerify":false}}`)},
	}
	errored := &psmdbtypes.PerconaServerMongoDBBackup{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "tenant", Name: "op-pbm-failed", Finalizers: []string{psmdbDeleteBackupFinalizer},
			Labels: map[string]string{
				backupsv1alpha1.OwningJobNameLabel:      job.Name,
				backupsv1alpha1.OwningJobNamespaceLabel: job.Namespace,
			},
		},
		Status: psmdbtypes.PerconaServerMongoDBBackupStatus{State: psmdbtypes.StateError, Error: "pbm-agent: connection refused"},
	}
	c := newMongoDBStrategyTestClient(t, job, strategy, app, cluster, errored)
	r := &BackupJobReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(10)}
	if _, err := r.reconcileMongoDB(context.Background(), job.DeepCopy(), resolved); err != nil {
		t.Fatalf("reconcileMongoDB: %v", err)
	}
	p := &backupsv1alpha1.BackupJob{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: job.Name}, p); err != nil {
		t.Fatalf("get job: %v", err)
	}
	if p.Status.Phase != backupsv1alpha1.BackupJobPhaseFailed || !strings.Contains(p.Status.Message, "connection refused") {
		t.Errorf("an operator error other than the storage race must fail the job with the operator's text, got phase=%q msg=%q", p.Status.Phase, p.Status.Message)
	}
	if got := psmdbStorageRaceRetries(p); got != 0 {
		t.Errorf("no storage-race retry may be spent on an unrelated error, got %d", got)
	}
	got := &psmdbtypes.PerconaServerMongoDBBackup{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: "op-pbm-failed"}, got); err != nil || !got.DeletionTimestamp.IsZero() {
		t.Errorf("the errored CR must be left in place for the tenant to inspect, err=%v", err)
	}
}

// The storage-race retry deletes the errored CR and mints a fresh one; at the
// pinned operator version the deleted CR is reaped at once (delete-backup is
// dropped without pruning on a non-ready CR), so nothing about the surviving
// CRs records how many retries were spent. The budget must survive that reap:
// this drives the loop with the operator simulated between polls, reaping the
// deleted CR and erroring the fresh one, and expects the job to stop at the
// budget with the operator's error rather than churn a CR per poll.
func TestReconcileMongoDB_StorageRaceRetryBudgetExhausted(t *testing.T) {
	job, strategy, app, cluster, resolved := mongodbInjectFixture(true)
	job.Status.StartedAt = &metav1.Time{Time: time.Now()}
	cluster.Spec.Backup.Storages = map[string]runtime.RawExtension{
		"s3-storage": {Raw: []byte(`{"type":"minio","minio":{"bucket":"cozy-backups","endpointUrl":"s3.example","secure":true,"region":"","prefix":"tenant/app1","credentialsSecret":"cozy-backups-creds","insecureSkipTLSVerify":false}}`)},
	}
	first := &psmdbtypes.PerconaServerMongoDBBackup{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "tenant", Name: "op-try-1", Finalizers: []string{psmdbDeleteBackupFinalizer},
			Labels: map[string]string{
				backupsv1alpha1.OwningJobNameLabel:      job.Name,
				backupsv1alpha1.OwningJobNamespaceLabel: job.Namespace,
			},
		},
		Status: psmdbtypes.PerconaServerMongoDBBackupStatus{State: psmdbtypes.StateError, Error: `unable to get storage "s3-storage": not found`},
	}
	c := newMongoDBStrategyTestClient(t, job, strategy, app, cluster, first)
	r := &BackupJobReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(10)}

	listCRs := func(t *testing.T) []psmdbtypes.PerconaServerMongoDBBackup {
		list := &psmdbtypes.PerconaServerMongoDBBackupList{}
		if err := c.List(context.Background(), list, client.InNamespace("tenant")); err != nil {
			t.Fatalf("list: %v", err)
		}
		return list.Items
	}
	// The operator between polls: a deleted CR loses its finalizer and goes
	// away, and the fresh CR resolves the storage from a stale cache and errors.
	operator := func(t *testing.T) {
		for _, cr := range listCRs(t) {
			cr := cr
			if !cr.DeletionTimestamp.IsZero() {
				base := cr.DeepCopy()
				cr.Finalizers = nil
				if err := c.Patch(context.Background(), &cr, client.MergeFrom(base)); err != nil && !apierrors.IsNotFound(err) {
					t.Fatalf("reap %s: %v", cr.Name, err)
				}
				continue
			}
			if cr.Status.State == "" {
				cr.Status.State = psmdbtypes.StateError
				cr.Status.Error = `unable to get storage "s3-storage": not found`
				if err := c.Update(context.Background(), &cr); err != nil {
					t.Fatalf("error %s: %v", cr.Name, err)
				}
			}
		}
	}
	getJob := func(t *testing.T) *backupsv1alpha1.BackupJob {
		p := &backupsv1alpha1.BackupJob{}
		if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: job.Name}, p); err != nil {
			t.Fatalf("get job: %v", err)
		}
		return p
	}

	// Each retry: one reconcile deletes the errored CR, the operator reaps it,
	// the next reconcile mints a fresh one, and the operator errors that too.
	for retry := 1; retry <= psmdbStorageRaceRetryBudget; retry++ {
		res, err := r.reconcileMongoDB(context.Background(), getJob(t), resolved)
		if err != nil {
			t.Fatalf("retry %d: reconcileMongoDB: %v", retry, err)
		}
		if res.RequeueAfter == 0 {
			t.Fatalf("retry %d: expected a retry requeue, got %+v", retry, res)
		}
		if p := getJob(t); p.Status.Phase == backupsv1alpha1.BackupJobPhaseFailed {
			t.Fatalf("retry %d: the job must not fail inside the budget", retry)
		} else if got := psmdbStorageRaceRetries(p); got != retry {
			t.Fatalf("retry %d: the BackupJob must carry the retry count, got %d", retry, got)
		}
		operator(t)
		// Nothing survives the reap: the count lives on the job or nowhere.
		if crs := listCRs(t); len(crs) != 0 {
			t.Fatalf("retry %d: expected no CR after the operator reaped the deleted one, got %d", retry, len(crs))
		}
		if _, err := r.reconcileMongoDB(context.Background(), getJob(t), resolved); err != nil {
			t.Fatalf("retry %d: re-mint reconcileMongoDB: %v", retry, err)
		}
		if crs := listCRs(t); len(crs) != 1 || crs[0].Status.State != "" {
			t.Fatalf("retry %d: expected exactly one fresh CR minted, got %+v", retry, crs)
		}
		operator(t)
	}

	// Budget spent: the next error is terminal, with the operator's message, and
	// the live errored CR is not deleted.
	if _, err := r.reconcileMongoDB(context.Background(), getJob(t), resolved); err != nil {
		t.Fatalf("reconcileMongoDB past the budget: %v", err)
	}
	p := getJob(t)
	if p.Status.Phase != backupsv1alpha1.BackupJobPhaseFailed {
		t.Fatalf("with the retry budget spent the job must fail, got phase=%q", p.Status.Phase)
	}
	if !strings.Contains(p.Status.Message, "unable to get storage") || !strings.Contains(p.Status.Message, fmt.Sprintf("after %d retries", psmdbStorageRaceRetryBudget)) {
		t.Errorf("the terminal message must carry the operator's error and the spent budget, got %q", p.Status.Message)
	}
	crs := listCRs(t)
	if len(crs) != 1 || !crs[0].DeletionTimestamp.IsZero() {
		t.Errorf("the terminal path must leave the live errored CR in place and mint no other, got %d CRs", len(crs))
	}
}

// The archive exists once the operator CR is ready; the Backup object is the
// only thing that can ever reach it. A transient Create failure must retry (the
// job stays Running) rather than fail terminally with no artifact, and when the
// window is spent the failure names the CR that still holds the archive.
func TestReconcileMongoDB_ArtifactCreateFailureRetriesThenNamesTheCR(t *testing.T) {
	build := func(t *testing.T, startedAgo time.Duration, completed *time.Time) (*BackupJobReconciler, client.Client, *record.FakeRecorder, *ResolvedBackupConfig, *backupsv1alpha1.BackupJob) {
		job, strategy, app, cluster, resolved := mongodbInjectFixture(true)
		job.Status.StartedAt = &metav1.Time{Time: time.Now().Add(-startedAgo)}
		cluster.Spec.Backup.Storages = map[string]runtime.RawExtension{
			"s3-storage": {Raw: []byte(`{"type":"minio","minio":{"bucket":"cozy-backups","endpointUrl":"s3.example","secure":true,"region":"","prefix":"tenant/app1","credentialsSecret":"cozy-backups-creds","insecureSkipTLSVerify":false}}`)},
		}
		ready := &psmdbtypes.PerconaServerMongoDBBackup{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "tenant", Name: "op-ready", Finalizers: []string{psmdbDeleteBackupFinalizer},
				Labels: map[string]string{
					backupsv1alpha1.OwningJobNameLabel:      job.Name,
					backupsv1alpha1.OwningJobNamespaceLabel: job.Namespace,
				},
			},
			Status: psmdbtypes.PerconaServerMongoDBBackupStatus{
				State:       psmdbtypes.StateReady,
				Destination: "s3://cozy-backups/tenant/app1/2026-09-20",
				S3:          &psmdbtypes.BackupStorageS3{Bucket: "cozy-backups", CredentialsSecret: psmdbDefaultCredentialsSecret},
			},
		}
		if completed != nil {
			ready.Status.Completed = &metav1.Time{Time: *completed}
		}
		sch := runtime.NewScheme()
		_ = scheme.AddToScheme(sch)
		_ = backupsv1alpha1.AddToScheme(sch)
		_ = strategyv1alpha1.AddToScheme(sch)
		_ = psmdbtypes.AddToScheme(sch)
		_ = mongodbapp.AddToScheme(sch)
		c := clientfake.NewClientBuilder().WithScheme(sch).WithObjects(job, strategy, app, cluster, ready).
			WithStatusSubresource(&backupsv1alpha1.BackupJob{}, &backupsv1alpha1.Backup{}).
			WithInterceptorFuncs(interceptor.Funcs{
				Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if _, ok := obj.(*backupsv1alpha1.Backup); ok {
						return apierrors.NewServiceUnavailable("etcd timeout")
					}
					return cl.Create(ctx, obj, opts...)
				},
			}).Build()
		rec := record.NewFakeRecorder(10)
		return &BackupJobReconciler{Client: c, Scheme: sch, Recorder: rec}, c, rec, resolved, job
	}
	getJob := func(t *testing.T, c client.Client, name string) *backupsv1alpha1.BackupJob {
		p := &backupsv1alpha1.BackupJob{}
		if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: name}, p); err != nil {
			t.Fatalf("get job: %v", err)
		}
		return p
	}

	t.Run("inside the window: retried, not failed", func(t *testing.T) {
		now := time.Now()
		r, c, _, resolved, job := build(t, 10*time.Minute, &now)
		if _, err := r.reconcileMongoDB(context.Background(), job.DeepCopy(), resolved); err == nil {
			t.Fatalf("a transient artifact Create failure must be returned for backoff, got nil")
		}
		if p := getJob(t, c, job.Name); p.Status.Phase == backupsv1alpha1.BackupJobPhaseFailed {
			t.Errorf("a transient artifact Create failure must not fail the job while the window is open")
		}
	})

	t.Run("window spent: fails and names the CR holding the archive", func(t *testing.T) {
		completed := time.Now().Add(-2 * psmdbLiveReadGrace)
		r, c, rec, resolved, job := build(t, 10*time.Minute, &completed)
		if _, err := r.reconcileMongoDB(context.Background(), job.DeepCopy(), resolved); err != nil {
			t.Fatalf("reconcileMongoDB: %v", err)
		}
		p := getJob(t, c, job.Name)
		if p.Status.Phase != backupsv1alpha1.BackupJobPhaseFailed {
			t.Fatalf("expected Failed once the artifact window is spent, got phase=%q", p.Status.Phase)
		}
		if cond := apimeta.FindStatusCondition(p.Status.Conditions, "Ready"); cond == nil || !strings.Contains(cond.Message, "op-ready") || !strings.Contains(cond.Message, psmdbLiveReadGrace.String()) {
			t.Errorf("the terminal message must name the CR that still holds the archive and the window it retried for, got %+v", cond)
		}
		select {
		case ev := <-rec.Events:
			if !strings.Contains(ev, "BackupArtifactNotCreated") || !strings.Contains(ev, "op-ready") {
				t.Errorf("expected a BackupArtifactNotCreated Warning naming the CR, got %q", ev)
			}
		default:
			t.Errorf("expected a Warning naming the orphaned archive's CR, got none")
		}
	})

	// With no completion time on the CR the window runs from the job's start,
	// the deadline plus the grace, and the failure must say which window it was.
	t.Run("no completion time: window is deadline plus grace, and named", func(t *testing.T) {
		r, c, _, resolved, job := build(t, 2*(psmdbDefaultBackupDeadline+psmdbLiveReadGrace), nil)
		if _, err := r.reconcileMongoDB(context.Background(), job.DeepCopy(), resolved); err != nil {
			t.Fatalf("reconcileMongoDB: %v", err)
		}
		p := getJob(t, c, job.Name)
		if p.Status.Phase != backupsv1alpha1.BackupJobPhaseFailed {
			t.Fatalf("expected Failed once the start-based window is spent, got phase=%q", p.Status.Phase)
		}
		if want := (psmdbDefaultBackupDeadline + psmdbLiveReadGrace).String(); !strings.Contains(p.Status.Message, want) {
			t.Errorf("the failure must name the window in force (%s), got %q", want, p.Status.Message)
		}
	})
}

// A legacy Backup owns nothing on the shared bucket; before this driver its
// cleanup was an unconditional no-op. With the flow recorded on the snapshot,
// cleanup must release a legacy Backup without any apiserver read, so a throttle
// or revoked verb on a CR the driver does not own cannot hold it Terminating.
func TestCleanupMongoDBBackup_LegacySnapshotSkipsTheRead(t *testing.T) {
	legacySnap := &psmdbtypes.PerconaServerMongoDBBackup{Status: psmdbtypes.PerconaServerMongoDBBackupStatus{
		Destination: "s3://tenant-own/x", S3: &psmdbtypes.BackupStorageS3{Bucket: "tenant-own", CredentialsSecret: "mongodb-app1-s3-creds"},
	}}
	raw, err := marshalMongoDBBackupSnapshot(legacySnap, &strategyv1alpha1.MongoDBTemplate{Type: "logical"}, "s3-storage", nil, false)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	s := runtime.NewScheme()
	_ = scheme.AddToScheme(s)
	_ = backupsv1alpha1.AddToScheme(s)
	_ = psmdbtypes.AddToScheme(s)
	reads := 0
	c := clientfake.NewClientBuilder().WithScheme(s).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*psmdbtypes.PerconaServerMongoDBBackup); ok {
				reads++
				return apierrors.NewTooManyRequests("apiserver throttled", 1)
			}
			return cl.Get(ctx, key, obj, opts...)
		},
	}).Build()
	r := &BackupReconciler{Client: c, Recorder: record.NewFakeRecorder(10)}
	backup := &backupsv1alpha1.Backup{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "legacy-bk"},
		Spec:       backupsv1alpha1.BackupSpec{DriverMetadata: map[string]string{psmdbBackupNameKey: "op-legacy"}},
		Status:     backupsv1alpha1.BackupStatus{UnderlyingResources: raw},
	}
	res, err := r.cleanupMongoDBBackup(context.Background(), backup)
	if err != nil || res.RequeueAfter != 0 {
		t.Fatalf("a legacy Backup must release without depending on the operator CR read, got res=%+v err=%v", res, err)
	}
	if reads != 0 {
		t.Errorf("a legacy Backup must not read the operator CR at all, got %d reads", reads)
	}

	// The shortcut is for this driver's own snapshot shape only: a snapshot of
	// another kind says nothing about the flow, so cleanup must fall through to
	// the read rather than release on it.
	t.Run("foreign snapshot kind falls through to the read", func(t *testing.T) {
		foreign := &runtime.RawExtension{Raw: []byte(`{"kind":"SomethingElse","apiVersion":"v1","useSystemBucket":false}`)}
		reads = 0
		other := &backupsv1alpha1.Backup{
			ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "foreign-bk"},
			Spec:       backupsv1alpha1.BackupSpec{DriverMetadata: map[string]string{psmdbBackupNameKey: "op-foreign"}},
			Status:     backupsv1alpha1.BackupStatus{UnderlyingResources: foreign},
		}
		if _, err := r.cleanupMongoDBBackup(context.Background(), other); err == nil {
			t.Fatalf("a snapshot of another kind must not release without reading the operator CR")
		}
		if reads != 1 {
			t.Errorf("expected the operator CR to be read once for a foreign snapshot kind, got %d reads", reads)
		}
	})
}

// The other direction of the snapshot gate: a Backup whose snapshot records the
// system-bucket flow must go on to the operator CR and delete it, so the prune
// finalizer frees the archive. Releasing it the way a legacy one is released
// would leave the object in the shared bucket with nothing left to prune it.
func TestCleanupMongoDBBackup_SystemBucketSnapshotReachesThePrune(t *testing.T) {
	sbSnap := &psmdbtypes.PerconaServerMongoDBBackup{Status: psmdbtypes.PerconaServerMongoDBBackupStatus{
		Destination: "s3://cozy-backups/tenant/app1/x", S3: &psmdbtypes.BackupStorageS3{Bucket: "cozy-backups", CredentialsSecret: psmdbDefaultCredentialsSecret},
	}}
	raw, err := marshalMongoDBBackupSnapshot(sbSnap, &strategyv1alpha1.MongoDBTemplate{Type: "logical"}, "s3-storage", nil, true)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	owned := &psmdbtypes.PerconaServerMongoDBBackup{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "op-sb", Finalizers: []string{psmdbDeleteBackupFinalizer}},
	}
	c := newMongoDBStrategyTestClient(t, owned, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant"}})
	r := &BackupReconciler{Client: c, Recorder: record.NewFakeRecorder(10)}
	backup := &backupsv1alpha1.Backup{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "sb-bk"},
		Spec:       backupsv1alpha1.BackupSpec{DriverMetadata: map[string]string{psmdbBackupNameKey: "op-sb"}},
		Status:     backupsv1alpha1.BackupStatus{UnderlyingResources: raw},
	}
	res, err := r.cleanupMongoDBBackup(context.Background(), backup)
	if err != nil {
		t.Fatalf("cleanupMongoDBBackup: %v", err)
	}
	if res.RequeueAfter == 0 {
		t.Fatalf("a system-bucket Backup must wait for the operator to prune, got %+v", res)
	}
	got := &psmdbtypes.PerconaServerMongoDBBackup{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: "op-sb"}, got); err != nil {
		t.Fatalf("get operator CR: %v", err)
	}
	if got.DeletionTimestamp.IsZero() {
		t.Errorf("a system-bucket Backup must delete its operator CR so the delete-backup finalizer prunes the archive")
	}
}

// Once the application is gone the operator prunes the archive with a client
// built from the CR's status.minio alone, from a Pod that mounts no caBundle,
// so an archive behind a private CA is marked as skipping verification there
// before the CR is deleted. Every other storage keeps what it recorded.
func TestCleanupMongoDBBackup_PruneBehindCASkipsVerification(t *testing.T) {
	sbSnap := &psmdbtypes.PerconaServerMongoDBBackup{Status: psmdbtypes.PerconaServerMongoDBBackupStatus{
		Destination: "s3://cozy-backups/tenant/app1/x", S3: &psmdbtypes.BackupStorageS3{Bucket: "cozy-backups", CredentialsSecret: psmdbDefaultCredentialsSecret},
	}}
	raw, err := marshalMongoDBBackupSnapshot(sbSnap, &strategyv1alpha1.MongoDBTemplate{Type: "logical"}, "s3-storage", nil, true)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	ca := &psmdbtypes.SecretKeySelector{Name: "s3-ca", Key: "ca.crt"}
	for _, tc := range []struct {
		name     string
		minio    *psmdbtypes.BackupStorageMinio
		wantSkip bool
	}{
		{name: "https with a caBundle", minio: &psmdbtypes.BackupStorageMinio{Secure: true, CABundle: ca}, wantSkip: true},
		{name: "https without a caBundle", minio: &psmdbtypes.BackupStorageMinio{Secure: true}},
		{name: "http with a caBundle", minio: &psmdbtypes.BackupStorageMinio{CABundle: ca}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			owned := &psmdbtypes.PerconaServerMongoDBBackup{
				ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "op-sb", Finalizers: []string{psmdbDeleteBackupFinalizer}},
				Status:     psmdbtypes.PerconaServerMongoDBBackupStatus{Minio: tc.minio},
			}
			s := runtime.NewScheme()
			_ = scheme.AddToScheme(s)
			_ = backupsv1alpha1.AddToScheme(s)
			_ = psmdbtypes.AddToScheme(s)
			c := clientfake.NewClientBuilder().WithScheme(s).
				WithObjects(owned, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant"}}).
				WithStatusSubresource(&psmdbtypes.PerconaServerMongoDBBackup{}).
				Build()
			r := &BackupReconciler{Client: c, Recorder: record.NewFakeRecorder(10)}
			backup := &backupsv1alpha1.Backup{
				ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "sb-bk"},
				Spec:       backupsv1alpha1.BackupSpec{DriverMetadata: map[string]string{psmdbBackupNameKey: "op-sb"}},
				Status:     backupsv1alpha1.BackupStatus{UnderlyingResources: raw},
			}
			if _, err := r.cleanupMongoDBBackup(context.Background(), backup); err != nil {
				t.Fatalf("cleanupMongoDBBackup: %v", err)
			}
			got := &psmdbtypes.PerconaServerMongoDBBackup{}
			if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: "op-sb"}, got); err != nil {
				t.Fatalf("get operator CR: %v", err)
			}
			if got.DeletionTimestamp.IsZero() {
				t.Errorf("the operator CR must be deleted so its finalizer prunes the archive")
			}
			if got.Status.Minio.InsecureSkipTLSVerify != tc.wantSkip {
				t.Errorf("status.minio.insecureSkipTLSVerify = %v, want %v", got.Status.Minio.InsecureSkipTLSVerify, tc.wantSkip)
			}
			if !reflect.DeepEqual(got.Status.Minio.CABundle, tc.minio.CABundle) {
				t.Errorf("status.minio.caBundle changed to %+v", got.Status.Minio.CABundle)
			}
		})
	}
}

// The status patch comes after the delete, so a CR whose delete fails is left
// as it recorded rather than marked as skipping verification.
func TestCleanupMongoDBBackup_FailedDeleteLeavesStatusAlone(t *testing.T) {
	sbSnap := &psmdbtypes.PerconaServerMongoDBBackup{Status: psmdbtypes.PerconaServerMongoDBBackupStatus{
		Destination: "s3://cozy-backups/tenant/app1/x", S3: &psmdbtypes.BackupStorageS3{Bucket: "cozy-backups", CredentialsSecret: psmdbDefaultCredentialsSecret},
	}}
	raw, err := marshalMongoDBBackupSnapshot(sbSnap, &strategyv1alpha1.MongoDBTemplate{Type: "logical"}, "s3-storage", nil, true)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	owned := &psmdbtypes.PerconaServerMongoDBBackup{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "op-sb", Finalizers: []string{psmdbDeleteBackupFinalizer}},
		Status: psmdbtypes.PerconaServerMongoDBBackupStatus{Minio: &psmdbtypes.BackupStorageMinio{
			Secure: true, CABundle: &psmdbtypes.SecretKeySelector{Name: "s3-ca", Key: "ca.crt"},
		}},
	}
	s := runtime.NewScheme()
	_ = scheme.AddToScheme(s)
	_ = backupsv1alpha1.AddToScheme(s)
	_ = psmdbtypes.AddToScheme(s)
	c := clientfake.NewClientBuilder().WithScheme(s).
		WithObjects(owned, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant"}}).
		WithStatusSubresource(&psmdbtypes.PerconaServerMongoDBBackup{}).
		WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				return errors.New("delete refused")
			},
		}).
		Build()
	r := &BackupReconciler{Client: c, Recorder: record.NewFakeRecorder(10)}
	backup := &backupsv1alpha1.Backup{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "sb-bk"},
		Spec:       backupsv1alpha1.BackupSpec{DriverMetadata: map[string]string{psmdbBackupNameKey: "op-sb"}},
		Status:     backupsv1alpha1.BackupStatus{UnderlyingResources: raw},
	}
	if _, err := r.cleanupMongoDBBackup(context.Background(), backup); err == nil {
		t.Fatal("expected the delete error to be returned")
	}
	got := &psmdbtypes.PerconaServerMongoDBBackup{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: "op-sb"}, got); err != nil {
		t.Fatalf("get operator CR: %v", err)
	}
	if got.Status.Minio.InsecureSkipTLSVerify {
		t.Errorf("a CR that was not deleted must keep verification on in its status")
	}
}

// After a tenant opts out, the platform may drop or rename the strategy's s3
// block; the lingering injected entry still carries the platform default Secret
// and must still be refused, or a legacy CR is minted onto the platform bucket.
func TestReconcileMongoDB_OptOutRefusalSurvivesStrategyWithoutS3(t *testing.T) {
	job, strategy, app, cluster, resolved := mongodbInjectFixture(true)
	app.Spec.Backup.UseSystemBucket = false
	strategy.Spec.Template.S3 = nil // platform dropped the coordinates after the opt-out
	job.Status.StartedAt = &metav1.Time{Time: time.Now()}
	cluster.Spec.Backup.Storages = map[string]runtime.RawExtension{
		"s3-storage": {Raw: []byte(`{"type":"minio","minio":{"bucket":"cozy-backups","endpointUrl":"s3.example","secure":true,"region":"","prefix":"tenant/app1","credentialsSecret":"cozy-backups-creds","insecureSkipTLSVerify":false}}`)},
	}
	c := newMongoDBStrategyTestClient(t, job, strategy, app, cluster)
	r := &BackupJobReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(10)}
	if _, err := r.reconcileMongoDB(context.Background(), job.DeepCopy(), resolved); err != nil {
		t.Fatalf("reconcileMongoDB: %v", err)
	}
	list := &psmdbtypes.PerconaServerMongoDBBackupList{}
	if err := c.List(context.Background(), list, client.InNamespace("tenant")); err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(list.Items) != 0 {
		t.Errorf("the lingering injected entry must still be refused when the strategy carries no s3, got %d CRs minted", len(list.Items))
	}
	persisted := &backupsv1alpha1.BackupJob{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: job.Name}, persisted); err != nil {
		t.Fatalf("get job: %v", err)
	}
	if cond := apimeta.FindStatusCondition(persisted.Status.Conditions, "Ready"); cond == nil || cond.Reason != "PerconaServerMongoDBStorageStale" {
		t.Errorf("expected Ready=False PerconaServerMongoDBStorageStale, got %+v", cond)
	}
}

// settledPlatformEntry is the storage entry exactly as the driver applies it
// for mongodbInjectFixture's strategy, so a cluster seeded with it mints
// without the settle wait.
const settledPlatformEntry = `{"type":"minio","minio":{"bucket":"cozy-backups","endpointUrl":"s3.example","secure":true,"region":"","prefix":"tenant/app1","credentialsSecret":"cozy-backups-creds","insecureSkipTLSVerify":false}}`

// The entry on the spec is not the storage pbm writes to: the operator pushes
// spec.backup into pbm's own config in the cluster reconcile, stamping
// observedGeneration at its end and flipping PBMReady False then True around
// the push. A CR minted before both hold is resolved against the previous
// coordinates, so the mint must wait for both, bounded by the deadline.
func TestReconcileMongoDB_MintWaitsForPBMConfig(t *testing.T) {
	run := func(t *testing.T, shape func(c *psmdbtypes.PerconaServerMongoDB), startedAgo time.Duration) (ctrl.Result, int, *backupsv1alpha1.BackupJob) {
		job, strategy, app, cluster, resolved := mongodbInjectFixture(true)
		job.Status.StartedAt = &metav1.Time{Time: time.Now().Add(-startedAgo)}
		cluster.Spec.Backup.Storages = map[string]runtime.RawExtension{"s3-storage": {Raw: []byte(settledPlatformEntry)}}
		shape(cluster)
		c := newMongoDBStrategyTestClient(t, job, strategy, app, cluster)
		r := &BackupJobReconciler{Client: c, Scheme: c.Scheme()}
		res, err := r.reconcileMongoDB(context.Background(), job.DeepCopy(), resolved)
		if err != nil {
			t.Fatalf("reconcileMongoDB: %v", err)
		}
		list := &psmdbtypes.PerconaServerMongoDBBackupList{}
		if err := c.List(context.Background(), list, client.InNamespace("tenant")); err != nil {
			t.Fatalf("list: %v", err)
		}
		p := &backupsv1alpha1.BackupJob{}
		if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: job.Name}, p); err != nil {
			t.Fatalf("get job: %v", err)
		}
		return res, len(list.Items), p
	}
	held := func(t *testing.T, res ctrl.Result, minted int, p *backupsv1alpha1.BackupJob) {
		if res.RequeueAfter == 0 || minted != 0 {
			t.Fatalf("the mint must wait for the operator, got res=%+v minted=%d", res, minted)
		}
		if cond := apimeta.FindStatusCondition(p.Status.Conditions, "Ready"); cond == nil || cond.Reason != "PerconaServerMongoDBPBMConfigPending" {
			t.Errorf("expected Ready=False PerconaServerMongoDBPBMConfigPending, got %+v", cond)
		}
	}

	t.Run("operator has not seen this generation: held", func(t *testing.T) {
		res, minted, p := run(t, func(c *psmdbtypes.PerconaServerMongoDB) {
			c.Generation = 5
			c.Status.ObservedGeneration = 4
		}, 0)
		held(t, res, minted, p)
	})
	t.Run("PBMReady False while the config is pushed: held", func(t *testing.T) {
		res, minted, p := run(t, func(c *psmdbtypes.PerconaServerMongoDB) {
			c.Status.Conditions = []psmdbtypes.PerconaServerMongoDBCondition{{Type: psmdbtypes.ConditionPBMReady, Status: "False"}}
		}, 0)
		held(t, res, minted, p)
	})
	t.Run("PBMReady never set (cluster never had a backup config): held", func(t *testing.T) {
		res, minted, p := run(t, func(c *psmdbtypes.PerconaServerMongoDB) { c.Status.Conditions = nil }, 0)
		held(t, res, minted, p)
	})
	t.Run("generation observed and PBMReady True: mints", func(t *testing.T) {
		_, minted, _ := run(t, func(c *psmdbtypes.PerconaServerMongoDB) {
			c.Generation = 5
			c.Status.ObservedGeneration = 5
		}, 0)
		if minted != 1 {
			t.Errorf("with the config applied the CR must be minted, got %d", minted)
		}
	})
	t.Run("config applied but the replica set is still rolling: held", func(t *testing.T) {
		res, minted, p := run(t, func(c *psmdbtypes.PerconaServerMongoDB) { c.Status.State = "initializing" }, 0)
		if res.RequeueAfter == 0 || minted != 0 {
			t.Fatalf("a CR minted mid-roll misses the operator's starting deadline, got res=%+v minted=%d", res, minted)
		}
		if cond := apimeta.FindStatusCondition(p.Status.Conditions, "Ready"); cond == nil || cond.Reason != psmdbReasonClusterNotReady {
			t.Errorf("expected Ready=False %s, got %+v", psmdbReasonClusterNotReady, cond)
		}
	})
	t.Run("never ready past the deadline: fails, nothing minted", func(t *testing.T) {
		_, minted, p := run(t, func(c *psmdbtypes.PerconaServerMongoDB) { c.Status.State = "initializing" }, 2*psmdbDefaultBackupDeadline)
		if minted != 0 || p.Status.Phase != backupsv1alpha1.BackupJobPhaseFailed || !strings.Contains(p.Status.Message, "did not become ready") {
			t.Errorf("got minted=%d phase=%q msg=%q", minted, p.Status.Phase, p.Status.Message)
		}
	})
	t.Run("never applied past the deadline: fails, nothing minted", func(t *testing.T) {
		_, minted, p := run(t, func(c *psmdbtypes.PerconaServerMongoDB) { c.Status.Conditions = nil }, 2*psmdbDefaultBackupDeadline)
		if minted != 0 || p.Status.Phase != backupsv1alpha1.BackupJobPhaseFailed || !strings.Contains(p.Status.Message, "backup configuration applied") {
			t.Errorf("an operator that never applies the config must fail the job at the deadline with nothing minted, got minted=%d phase=%q msg=%q", minted, p.Status.Phase, p.Status.Message)
		}
	})
}

// The reads the state switch still needs once a CR exists (strategy, app) are
// bounded by the running ceiling, not the backup deadline: a strategy absent
// for one reconcile 40 minutes into a streaming dump must not fail the job and
// leave the finalized CR unreachable. Past the ceiling the failure names the CR.
func TestReconcileMongoDB_ReadsBehindExistingCRDoNotFailAtDeadline(t *testing.T) {
	build := func(t *testing.T, startedAgo time.Duration, withStrategy, withApp bool) (*BackupJobReconciler, client.Client, *ResolvedBackupConfig, *backupsv1alpha1.BackupJob) {
		job, strategy, app, cluster, resolved := mongodbInjectFixture(true)
		job.Status.StartedAt = &metav1.Time{Time: time.Now().Add(-startedAgo)}
		running := &psmdbtypes.PerconaServerMongoDBBackup{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "tenant", Name: "op-running", Finalizers: []string{psmdbDeleteBackupFinalizer},
				Labels: map[string]string{
					backupsv1alpha1.OwningJobNameLabel:      job.Name,
					backupsv1alpha1.OwningJobNamespaceLabel: job.Namespace,
				},
			},
			Status: psmdbtypes.PerconaServerMongoDBBackupStatus{State: psmdbtypes.StateRunning},
		}
		objs := []client.Object{job, cluster, running}
		if withStrategy {
			objs = append(objs, strategy)
		}
		if withApp {
			objs = append(objs, app)
		}
		c := newMongoDBStrategyTestClient(t, objs...)
		return &BackupJobReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(10)}, c, resolved, job
	}
	getJob := func(t *testing.T, c client.Client, name string) *backupsv1alpha1.BackupJob {
		p := &backupsv1alpha1.BackupJob{}
		if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: name}, p); err != nil {
			t.Fatalf("get job: %v", err)
		}
		return p
	}
	crIntact := func(t *testing.T, c client.Client) {
		cr := &psmdbtypes.PerconaServerMongoDBBackup{}
		if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: "op-running"}, cr); err != nil || !cr.DeletionTimestamp.IsZero() {
			t.Errorf("the running CR must be left alone, err=%v", err)
		}
	}

	for _, tc := range []struct {
		name                  string
		withStrategy, withApp bool
		reason                string
	}{
		{"strategy absent", false, true, "MongoDBStrategyNotReady"},
		{"app absent", true, false, "MongoDBApplicationNotReady"},
	} {
		t.Run(tc.name+" past the deadline: held, not failed", func(t *testing.T) {
			r, c, resolved, job := build(t, 40*time.Minute, tc.withStrategy, tc.withApp)
			res, err := r.reconcileMongoDB(context.Background(), job.DeepCopy(), resolved)
			if err != nil {
				t.Fatalf("reconcileMongoDB: %v", err)
			}
			if res.RequeueAfter == 0 {
				t.Fatalf("expected a named wait behind the running CR, got %+v", res)
			}
			p := getJob(t, c, job.Name)
			if p.Status.Phase == backupsv1alpha1.BackupJobPhaseFailed {
				t.Fatalf("a job with a streaming CR must not fail on the backup deadline, got %q", p.Status.Message)
			}
			if cond := apimeta.FindStatusCondition(p.Status.Conditions, "Ready"); cond == nil || cond.Reason != tc.reason || !strings.Contains(cond.Message, "op-running") {
				t.Errorf("expected Ready=False %s naming the CR, got %+v", tc.reason, cond)
			}
			crIntact(t, c)
		})
	}

	t.Run("strategy absent past the ceiling: fails naming the CR left in place", func(t *testing.T) {
		r, c, resolved, job := build(t, 2*psmdbRunningCeiling, false, true)
		if _, err := r.reconcileMongoDB(context.Background(), job.DeepCopy(), resolved); err != nil {
			t.Fatalf("reconcileMongoDB: %v", err)
		}
		p := getJob(t, c, job.Name)
		if p.Status.Phase != backupsv1alpha1.BackupJobPhaseFailed || !strings.Contains(p.Status.Message, "op-running") || !strings.Contains(p.Status.Message, "left in place") {
			t.Errorf("past the ceiling the job must fail naming the CR left in place, got phase=%q msg=%q", p.Status.Phase, p.Status.Message)
		}
		crIntact(t, c)
	})
}

// The settle check compares the entry with what the apply writes, field by
// field: a non-empty value the entry lacks is a change the apply adds, a
// different type is a change, and a zero value the entry lacks is not.
func TestPsmdbStorageEntrySettled(t *testing.T) {
	s3 := &strategyv1alpha1.MongoDBStorageS3{Bucket: "cozy-backups", EndpointURL: "https://s3.example", Prefix: "tenant/app1", CredentialsSecret: "cozy-backups-creds"}
	withCA := *s3
	withCA.EndpointCASecretName = "s3-ca"
	withCAAndInsecure := withCA
	withCAAndInsecure.InsecureSkipTLSVerify = true
	insecure := *s3
	insecure.InsecureSkipTLSVerify = true
	on := true
	const caEntry = `{"type":"minio","minio":{"bucket":"cozy-backups","endpointUrl":"s3.example","secure":true,"region":"","prefix":"tenant/app1","credentialsSecret":"cozy-backups-creds","insecureSkipTLSVerify":false,"caBundle":{"name":"s3-ca","key":"ca.crt"}}}`
	cases := []struct {
		name string
		live string
		s3   *strategyv1alpha1.MongoDBStorageS3
		want bool
	}{
		{"as applied", settledPlatformEntry, s3, true},
		{"operator rewrote it without the empty region and the false flag", `{"type":"minio","minio":{"bucket":"cozy-backups","endpointUrl":"s3.example","secure":true,"prefix":"tenant/app1","credentialsSecret":"cozy-backups-creds"}}`, s3, true},
		{"entry lacks the endpoint the apply adds", `{"type":"minio","minio":{"bucket":"cozy-backups","secure":true,"prefix":"tenant/app1","credentialsSecret":"cozy-backups-creds"}}`, s3, false},
		{"entry lacks forcePathStyle the strategy now sets", settledPlatformEntry, &strategyv1alpha1.MongoDBStorageS3{Bucket: "cozy-backups", EndpointURL: "https://s3.example", Prefix: "tenant/app1", CredentialsSecret: "cozy-backups-creds", ForcePathStyle: &on}, false},
		{"entry carries forcePathStyle the strategy dropped", `{"type":"minio","minio":{"bucket":"cozy-backups","endpointUrl":"s3.example","secure":true,"prefix":"tenant/app1","credentialsSecret":"cozy-backups-creds","forcePathStyle":true}}`, s3, false},
		{"bucket moved", `{"type":"minio","minio":{"bucket":"old","endpointUrl":"s3.example","secure":true,"prefix":"tenant/app1","credentialsSecret":"cozy-backups-creds"}}`, s3, false},
		{"different storage type", `{"type":"azure","minio":{"bucket":"cozy-backups","endpointUrl":"s3.example","secure":true,"prefix":"tenant/app1","credentialsSecret":"cozy-backups-creds"}}`, s3, false},
		{"entry the driver injected as type s3 before it switched to minio", `{"type":"s3","s3":{"bucket":"cozy-backups","endpointUrl":"https://s3.example","region":"","prefix":"tenant/app1","credentialsSecret":"cozy-backups-creds","insecureSkipTLSVerify":false}}`, s3, false},
		{"CA as applied", caEntry, &withCA, true},
		{"CA wins over insecure, as applied", caEntry, &withCAAndInsecure, true},
		{"entry lacks the CA the strategy now sets", settledPlatformEntry, &withCA, false},
		{"entry carries a CA the strategy dropped", caEntry, s3, false},
		{"entry carries a CA the strategy replaced", strings.Replace(caEntry, `"s3-ca"`, `"old-ca"`, 1), &withCA, false},
		{"entry verifies while the strategy now skips verification", settledPlatformEntry, &insecure, false},
		{"absent", ``, s3, false},
	}
	for _, tc := range cases {
		if got := psmdbStorageEntrySettled(runtime.RawExtension{Raw: []byte(tc.live)}, tc.s3); got != tc.want {
			t.Errorf("%s: settled=%v, want %v", tc.name, got, tc.want)
		}
	}
}

// A to-copy restore checks its selective options only before it creates the
// operator restore. If the restore found at the start of a pass is gone by the
// time it is followed, the pass must not create a full one in its place, which
// would replace the target's users.
func TestReconcileMongoDBRestore_ToCopyFollowsTheRestoreItFound(t *testing.T) {
	backup, rj, objs := mongodbToCopyFixture(t, `{"demo":{}}`)
	inflight := &psmdbtypes.PerconaServerMongoDBRestore{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "tenant", Name: "rj-copy-abc",
			Labels: map[string]string{
				backupsv1alpha1.OwningJobNameLabel:      rj.Name,
				backupsv1alpha1.OwningJobNamespaceLabel: rj.Namespace,
			},
		},
		Spec:   psmdbtypes.PerconaServerMongoDBRestoreSpec{ClusterName: mongodbNameForApp("mongodb-target"), Selective: &psmdbtypes.SelectiveRestoreOpts{Namespaces: []string{"demo.*"}}},
		Status: psmdbtypes.PerconaServerMongoDBRestoreStatus{State: psmdbtypes.StateRunning},
	}
	s := newMongoDBStrategyTestClient(t).Scheme()
	lists, created := 0, 0
	c := clientfake.NewClientBuilder().
		WithScheme(s).
		WithObjects(append(objs, inflight)...).
		WithStatusSubresource(&backupsv1alpha1.BackupJob{}, &backupsv1alpha1.RestoreJob{}, &backupsv1alpha1.Backup{}, &batchv1.Job{}).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*psmdbtypes.PerconaServerMongoDBRestoreList); ok {
					lists++
					if lists > 1 {
						return nil // deleted after the first lookup
					}
				}
				return cl.List(ctx, list, opts...)
			},
			Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, ok := obj.(*psmdbtypes.PerconaServerMongoDBRestore); ok {
					created++
				}
				return cl.Create(ctx, obj, opts...)
			},
		}).
		Build()
	r := &RestoreJobReconciler{Client: c, Scheme: s, Recorder: record.NewFakeRecorder(10)}

	if _, err := r.reconcileMongoDBRestore(context.Background(), rj.DeepCopy(), backup); err != nil {
		t.Fatalf("reconcileMongoDBRestore: %v", err)
	}
	if created != 0 {
		t.Fatalf("a pass that found an operator restore must not create another one, created %d", created)
	}
}

// The replay latch is what keeps a deleted operator restore from being
// created again, and its transition time anchors the grace window. A pass
// that latches it and then fails must still leave it saved.
func TestReconcileMongoDBRestore_ReplayLatchIsSavedBeforeTheHealthCheck(t *testing.T) {
	selective := &psmdbtypes.SelectiveRestoreOpts{Namespaces: []string{"demo.*"}}
	h := newMongoDBGateHarness(t, psmdbtypes.StateReady, "", selective)
	cluster := &psmdbtypes.PerconaServerMongoDB{}
	if err := h.c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: mongodbNameForApp("mongodb-target")}, cluster); err != nil {
		t.Fatal(err)
	}
	cluster.Spec.Image = "" // the health check cannot be set up
	if err := h.c.Update(context.Background(), cluster); err != nil {
		t.Fatal(err)
	}

	if _, err := h.r.reconcileMongoDBRestore(context.Background(), h.job(t), h.backup); err == nil {
		t.Fatal("expected the health check setup to fail")
	}
	first := apimeta.FindStatusCondition(h.job(t).Status.Conditions, psmdbRestoreCondReplayed)
	if first == nil || first.Status != metav1.ConditionTrue {
		t.Fatalf("the replay must be latched on the stored job before the health check, got %+v", first)
	}
	h.age(t, 5*time.Minute, 5*time.Minute)
	aged := apimeta.FindStatusCondition(h.job(t).Status.Conditions, psmdbRestoreCondReplayed).LastTransitionTime

	_, _ = h.r.reconcileMongoDBRestore(context.Background(), h.job(t), h.backup)
	again := apimeta.FindStatusCondition(h.job(t).Status.Conditions, psmdbRestoreCondReplayed)
	if again == nil || !again.LastTransitionTime.Equal(&aged) {
		t.Fatalf("a retry must keep the latched transition time %v, got %+v", aged, again)
	}
}

// A target that has never run a BackupJob carries no injected storage, so the
// operator mounts no endpoint CA into its backup agents and pbm-agent cannot
// read a platform-bucket archive behind a private CA. The restore path must
// inject the storage the target's own BackupJob would, wait until it has
// settled, and only then hand the restore to the operator, for backups of both
// storage generations. A target on its own bucket is left alone.
func TestReconcileMongoDBRestore_InjectsPlatformStorageIntoTarget(t *testing.T) {
	apps := mongodbapp.GroupName
	strategyGroup := strategyv1alpha1.GroupVersion.Group
	oldS3 := &psmdbtypes.BackupStorageS3{Bucket: "cozy-backups", CredentialsSecret: "cozy-backups-creds", EndpointURL: "https://s3.example", Prefix: "tenant/src"}
	newMinio := &psmdbtypes.BackupStorageMinio{
		Bucket: "cozy-backups", CredentialsSecret: "cozy-backups-creds", EndpointURL: "s3.example", Secure: true, Prefix: "tenant/src",
		CABundle: &psmdbtypes.SecretKeySelector{Name: "s3-ca", Key: "ca.crt"},
	}
	ownStorage := `{"type":"s3","s3":{"bucket":"tenant-own","credentialsSecret":"cozy-backups-creds"}}`
	build := func(t *testing.T, s3 *psmdbtypes.BackupStorageS3, minio *psmdbtypes.BackupStorageMinio, targetUsesSystemBucket, withCASecret bool) (*RestoreJobReconciler, client.Client, *backupsv1alpha1.Backup, *backupsv1alpha1.RestoreJob) {
		t.Helper()
		raw, err := marshalMongoDBBackupSnapshot(&psmdbtypes.PerconaServerMongoDBBackup{Status: psmdbtypes.PerconaServerMongoDBBackupStatus{
			Destination: "s3://cozy-backups/tenant/src/2026-12-01T00:00:00Z", S3: s3, Minio: minio,
		}}, &strategyv1alpha1.MongoDBTemplate{Type: "logical"}, "s3-storage", nil, true)
		if err != nil {
			t.Fatalf("marshal snapshot: %v", err)
		}
		backup := &backupsv1alpha1.Backup{
			ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "src-backup"},
			Spec: backupsv1alpha1.BackupSpec{
				ApplicationRef: corev1.TypedLocalObjectReference{Kind: "MongoDB", Name: "src", APIGroup: &apps},
				StrategyRef:    corev1.TypedLocalObjectReference{APIGroup: &strategyGroup, Kind: strategyv1alpha1.MongoDBStrategyKind, Name: "cozy-default-mongodb"},
			},
			Status: backupsv1alpha1.BackupStatus{UnderlyingResources: raw},
		}
		strategy := &strategyv1alpha1.MongoDB{
			ObjectMeta: metav1.ObjectMeta{Name: "cozy-default-mongodb"},
			Spec: strategyv1alpha1.MongoDBSpec{Template: strategyv1alpha1.MongoDBTemplate{
				StorageName: "s3-storage", Type: "logical",
				S3: &strategyv1alpha1.MongoDBStorageS3{
					Bucket: "cozy-backups", EndpointURL: "https://s3.example", CredentialsSecret: "cozy-backups-creds",
					Prefix:               "{{ .Application.metadata.namespace }}/{{ .Application.metadata.name }}",
					EndpointCASecretName: "s3-ca",
				},
			}},
		}
		app := &mongodbapp.MongoDB{
			ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "target"},
			Spec: mongodbapp.MongoDBSpec{
				Backup:    mongodbapp.MongoDBBackupSpec{UseSystemBucket: targetUsesSystemBucket},
				Databases: &runtime.RawExtension{Raw: []byte(`{"demo":{}}`)},
			},
		}
		cluster := &psmdbtypes.PerconaServerMongoDB{
			ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: mongodbNameForApp("target")},
			Spec:       psmdbtypes.PerconaServerMongoDBSpec{Backup: psmdbtypes.PerconaServerMongoDBBackupConfig{Enabled: true}},
			Status: psmdbtypes.PerconaServerMongoDBStatus{
				State: psmdbtypes.StateReady, BackupVersion: "2.15.0",
				Conditions: []psmdbtypes.PerconaServerMongoDBCondition{{Type: psmdbtypes.ConditionPBMReady, Status: "True"}},
			},
		}
		if !targetUsesSystemBucket {
			cluster.Spec.Backup.Storages = map[string]runtime.RawExtension{"s3-storage": {Raw: []byte(ownStorage)}}
		}
		rj := newMongoDBRestoreJob("rj-ca", "tenant")
		rj.Spec.TargetApplicationRef = &corev1.TypedLocalObjectReference{Kind: "MongoDB", Name: "target", APIGroup: &apps}
		rj.Status.StartedAt = &metav1.Time{Time: time.Now()}
		rj.Status.Phase = backupsv1alpha1.RestoreJobPhaseRunning
		objs := []client.Object{backup, rj, strategy, app, cluster,
			&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "cozy-backups-creds"}}}
		if withCASecret {
			objs = append(objs, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "s3-ca"}, Data: map[string][]byte{"ca.crt": []byte("x")}})
		}
		c := newMongoDBStrategyTestClient(t, objs...)
		return &RestoreJobReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(10)}, c, backup, rj
	}
	reconcile := func(t *testing.T, r *RestoreJobReconciler, c client.Client, backup *backupsv1alpha1.Backup, rj *backupsv1alpha1.RestoreJob) *metav1.Condition {
		t.Helper()
		ctx := context.Background()
		if err := c.Get(ctx, client.ObjectKeyFromObject(rj), rj); err != nil {
			t.Fatal(err)
		}
		if _, err := r.reconcileMongoDBRestore(ctx, rj.DeepCopy(), backup); err != nil {
			t.Fatalf("reconcileMongoDBRestore: %v", err)
		}
		if err := c.Get(ctx, client.ObjectKeyFromObject(rj), rj); err != nil {
			t.Fatal(err)
		}
		return apimeta.FindStatusCondition(rj.Status.Conditions, "Ready")
	}
	targetStorage := func(t *testing.T, c client.Client) string {
		t.Helper()
		cluster := &psmdbtypes.PerconaServerMongoDB{}
		if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: mongodbNameForApp("target")}, cluster); err != nil {
			t.Fatal(err)
		}
		return string(cluster.Spec.Backup.Storages["s3-storage"].Raw)
	}

	for _, tc := range []struct {
		name  string
		s3    *psmdbtypes.BackupStorageS3
		minio *psmdbtypes.BackupStorageMinio
	}{
		{name: "new backup on minio storage", minio: newMinio},
		{name: "old backup on s3 storage", s3: oldS3},
	} {
		t.Run(tc.name+": injected, settled, then restored", func(t *testing.T) {
			r, c, backup, rj := build(t, tc.s3, tc.minio, true, true)
			if cond := reconcile(t, r, c, backup, rj); cond == nil || cond.Reason != "PerconaServerMongoDBStorageInjected" {
				t.Fatalf("expected the restore to wait for the injected storage, got %+v", cond)
			}
			if n := len(mongodbRestoresIn(t, c)); n != 0 {
				t.Fatalf("no restore may reach the operator before the injected storage settles, got %d", n)
			}
			var entry struct {
				Type  string                        `json:"type"`
				Minio psmdbtypes.BackupStorageMinio `json:"minio"`
			}
			if raw := targetStorage(t, c); json.Unmarshal([]byte(raw), &entry) != nil || entry.Type != "minio" ||
				entry.Minio.CABundle == nil || entry.Minio.CABundle.Name != "s3-ca" || entry.Minio.Prefix != "tenant/target" {
				t.Fatalf("target must carry the minio storage its own BackupJob would inject, got %s", raw)
			}
			reconcile(t, r, c, backup, rj)
			restores := mongodbRestoresIn(t, c)
			if len(restores) != 1 {
				t.Fatalf("a settled target must get exactly one restore, got %d", len(restores))
			}
			src := restores[0].Spec.BackupSource
			if tc.minio != nil && (src.Minio == nil || src.S3 != nil) || tc.s3 != nil && (src.S3 == nil || src.Minio != nil) {
				t.Fatalf("backupSource must keep the backup's own storage block, got s3=%#v minio=%#v", src.S3, src.Minio)
			}
		})
	}

	t.Run("settled entry the operator has not pushed into pbm: waits", func(t *testing.T) {
		r, c, backup, rj := build(t, nil, newMinio, true, true)
		reconcile(t, r, c, backup, rj)
		cluster := &psmdbtypes.PerconaServerMongoDB{}
		if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: mongodbNameForApp("target")}, cluster); err != nil {
			t.Fatal(err)
		}
		cluster.Status.Conditions = []psmdbtypes.PerconaServerMongoDBCondition{{Type: psmdbtypes.ConditionPBMReady, Status: "False"}}
		if err := c.Update(context.Background(), cluster); err != nil {
			t.Fatal(err)
		}
		if cond := reconcile(t, r, c, backup, rj); cond == nil || cond.Reason != "PerconaServerMongoDBPBMConfigPending" {
			t.Fatalf("expected PerconaServerMongoDBPBMConfigPending, got %+v", cond)
		}
		if n := len(mongodbRestoresIn(t, c)); n != 0 {
			t.Fatalf("no restore may reach the operator before pbm holds the storage, got %d", n)
		}
	})

	t.Run("CA Secret missing: no injection, no restore", func(t *testing.T) {
		r, c, backup, rj := build(t, nil, newMinio, true, false)
		if cond := reconcile(t, r, c, backup, rj); cond == nil || cond.Reason != "EndpointCASecretMissing" {
			t.Fatalf("expected EndpointCASecretMissing, got %+v", cond)
		}
		if raw := targetStorage(t, c); raw != "" {
			t.Fatalf("nothing may be injected without the CA Secret, got %s", raw)
		}
		if n := len(mongodbRestoresIn(t, c)); n != 0 {
			t.Fatalf("no restore may reach the operator, got %d", n)
		}
	})

	t.Run("CA Secret missing with skip-verify: injected without the CA, then restored", func(t *testing.T) {
		r, c, backup, rj := build(t, nil, newMinio, true, false)
		strategy := &strategyv1alpha1.MongoDB{}
		if err := c.Get(context.Background(), client.ObjectKey{Name: "cozy-default-mongodb"}, strategy); err != nil {
			t.Fatal(err)
		}
		strategy.Spec.Template.S3.InsecureSkipTLSVerify = true
		if err := c.Update(context.Background(), strategy); err != nil {
			t.Fatal(err)
		}
		if cond := reconcile(t, r, c, backup, rj); cond == nil || cond.Reason != "PerconaServerMongoDBStorageInjected" {
			t.Fatalf("expected the restore to wait for the injected storage, got %+v", cond)
		}
		var entry struct {
			Minio psmdbtypes.BackupStorageMinio `json:"minio"`
		}
		if raw := targetStorage(t, c); json.Unmarshal([]byte(raw), &entry) != nil || entry.Minio.CABundle != nil || !entry.Minio.InsecureSkipTLSVerify {
			t.Fatalf("target must skip verification rather than name a missing CA, got %s", raw)
		}
		reconcile(t, r, c, backup, rj)
		restores := mongodbRestoresIn(t, c)
		if len(restores) != 1 {
			t.Fatalf("a settled target must get exactly one restore, got %d", len(restores))
		}
		if src := restores[0].Spec.BackupSource.Minio; src == nil || src.CABundle != nil || !src.InsecureSkipTLSVerify || src.Prefix != "tenant/src" {
			t.Fatalf("the source taken with the CA must skip verification as the target does, keeping its prefix, got %#v", src)
		}
	})

	for _, tc := range []struct {
		name     string
		insecure bool
		legacy   bool
	}{
		{name: "own bucket, skip-verify", insecure: true},
		{name: "own bucket, no skip-verify"},
		{name: "legacy render, skip-verify", insecure: true, legacy: true},
	} {
		t.Run("CA-verified backup into a target with no injected storage, "+tc.name, func(t *testing.T) {
			r, c, backup, rj := build(t, nil, newMinio, tc.legacy, true)
			ctx := context.Background()
			strategy := &strategyv1alpha1.MongoDB{}
			if err := c.Get(ctx, client.ObjectKey{Name: "cozy-default-mongodb"}, strategy); err != nil {
				t.Fatal(err)
			}
			strategy.Spec.Template.S3.InsecureSkipTLSVerify = tc.insecure
			if err := c.Update(ctx, strategy); err != nil {
				t.Fatal(err)
			}
			if tc.legacy {
				cluster := &psmdbtypes.PerconaServerMongoDB{}
				if err := c.Get(ctx, types.NamespacedName{Namespace: "tenant", Name: mongodbNameForApp("target")}, cluster); err != nil {
					t.Fatal(err)
				}
				cluster.Spec.Backup.Tasks = []runtime.RawExtension{{Raw: []byte(`{"name":"daily","enabled":true}`)}}
				cluster.Spec.Backup.Storages = map[string]runtime.RawExtension{"s3-storage": {Raw: []byte(ownStorage)}}
				if err := c.Update(ctx, cluster); err != nil {
					t.Fatal(err)
				}
			}
			reconcile(t, r, c, backup, rj)
			restores := mongodbRestoresIn(t, c)
			if len(restores) != 1 {
				t.Fatalf("a target left alone must get its restore at once, got %d", len(restores))
			}
			src := restores[0].Spec.BackupSource.Minio
			if tc.insecure && (src == nil || src.CABundle != nil || !src.InsecureSkipTLSVerify) {
				t.Fatalf("a target that mounts no CA must read the source skipping verification, got %#v", src)
			}
			if !tc.insecure && (src == nil || src.CABundle == nil || src.InsecureSkipTLSVerify) {
				t.Fatalf("without the opt-in the source must keep its recorded CA, got %#v", src)
			}
		})
	}

	t.Run("CA-verified backup into an own-bucket target, strategy endpoint a minio storage cannot address: recorded source kept", func(t *testing.T) {
		r, c, backup, rj := build(t, nil, newMinio, false, true)
		ctx := context.Background()
		strategy := &strategyv1alpha1.MongoDB{}
		if err := c.Get(ctx, client.ObjectKey{Name: "cozy-default-mongodb"}, strategy); err != nil {
			t.Fatal(err)
		}
		strategy.Spec.Template.S3.InsecureSkipTLSVerify = true
		strategy.Spec.Template.S3.EndpointURL = "https://s3.example/sub"
		if err := c.Update(ctx, strategy); err != nil {
			t.Fatal(err)
		}
		if _, err := r.reconcileMongoDBRestore(ctx, rj.DeepCopy(), backup); err != nil {
			t.Fatalf("a strategy that cannot address the source must not hold a restore that injects nothing: %v", err)
		}
		restores := mongodbRestoresIn(t, c)
		if len(restores) != 1 {
			t.Fatalf("expected the restore to go ahead, got %d", len(restores))
		}
		if src := restores[0].Spec.BackupSource.Minio; src == nil || src.CABundle == nil || src.InsecureSkipTLSVerify {
			t.Fatalf("the source must keep what the backup recorded, got %#v", src)
		}
	})

	t.Run("backup taken skipping verification, CA Secret present now: source verifies against it", func(t *testing.T) {
		skipped := newMinio.DeepCopy()
		skipped.CABundle = nil
		skipped.InsecureSkipTLSVerify = true
		r, c, backup, rj := build(t, nil, skipped, true, true)
		reconcile(t, r, c, backup, rj)
		reconcile(t, r, c, backup, rj)
		restores := mongodbRestoresIn(t, c)
		if len(restores) != 1 {
			t.Fatalf("a settled target must get exactly one restore, got %d", len(restores))
		}
		if src := restores[0].Spec.BackupSource.Minio; src == nil || src.InsecureSkipTLSVerify ||
			src.CABundle == nil || *src.CABundle != (psmdbtypes.SecretKeySelector{Name: "s3-ca", Key: "ca.crt"}) {
			t.Fatalf("the source must verify against the CA the target now mounts, got %#v", src)
		}
	})

	t.Run("source on another endpoint: recorded trust kept", func(t *testing.T) {
		other := newMinio.DeepCopy()
		other.EndpointURL = "other.example"
		r, c, backup, rj := build(t, nil, other, true, false)
		strategy := &strategyv1alpha1.MongoDB{}
		if err := c.Get(context.Background(), client.ObjectKey{Name: "cozy-default-mongodb"}, strategy); err != nil {
			t.Fatal(err)
		}
		strategy.Spec.Template.S3.InsecureSkipTLSVerify = true
		if err := c.Update(context.Background(), strategy); err != nil {
			t.Fatal(err)
		}
		reconcile(t, r, c, backup, rj)
		reconcile(t, r, c, backup, rj)
		restores := mongodbRestoresIn(t, c)
		if len(restores) != 1 {
			t.Fatalf("a settled target must get exactly one restore, got %d", len(restores))
		}
		if src := restores[0].Spec.BackupSource.Minio; src == nil || src.InsecureSkipTLSVerify || src.CABundle == nil {
			t.Fatalf("a source the strategy does not address must keep what the backup recorded, got %#v", src)
		}
	})

	t.Run("CA Secret still missing past the restore deadline: Failed", func(t *testing.T) {
		r, c, backup, rj := build(t, nil, newMinio, true, false)
		rj.Status.StartedAt = &metav1.Time{Time: time.Now().Add(-2 * psmdbDefaultRestoreDeadline)}
		if err := c.Status().Update(context.Background(), rj); err != nil {
			t.Fatal(err)
		}
		if cond := reconcile(t, r, c, backup, rj); cond == nil || cond.Reason != "EndpointCASecretMissing" || rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseFailed {
			t.Fatalf("expected Failed with EndpointCASecretMissing, got phase %q, %+v", rj.Status.Phase, cond)
		}
		if n := len(mongodbRestoresIn(t, c)); n != 0 {
			t.Fatalf("no restore may reach the operator, got %d", n)
		}
	})

	t.Run("endpoint the storage cannot address: Failed at once", func(t *testing.T) {
		r, c, backup, rj := build(t, nil, newMinio, true, true)
		ctx := context.Background()
		strategy := &strategyv1alpha1.MongoDB{}
		if err := c.Get(ctx, client.ObjectKey{Name: "cozy-default-mongodb"}, strategy); err != nil {
			t.Fatal(err)
		}
		strategy.Spec.Template.S3.EndpointURL = "https://s3.example/bucket-path"
		if err := c.Update(ctx, strategy); err != nil {
			t.Fatal(err)
		}
		if cond := reconcile(t, r, c, backup, rj); rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseFailed || cond == nil ||
			cond.Reason != psmdbReasonEndpointUnsupported || !strings.Contains(cond.Message, "https://s3.example/bucket-path") {
			t.Fatalf("expected Failed with %s naming the endpoint, got phase %q, %+v", psmdbReasonEndpointUnsupported, rj.Status.Phase, cond)
		}
		if raw := targetStorage(t, c); raw != "" {
			t.Fatalf("nothing may be injected, got %s", raw)
		}
		if n := len(mongodbRestoresIn(t, c)); n != 0 {
			t.Fatalf("no restore may reach the operator, got %d", n)
		}
	})

	t.Run("storage apply failing: retried, then Failed past the restore deadline", func(t *testing.T) {
		r, c, backup, rj := build(t, nil, newMinio, true, true)
		ctx := context.Background()
		r.Client = patchFailingClient{Client: c}
		if _, err := r.reconcileMongoDBRestore(ctx, rj.DeepCopy(), backup); err == nil {
			t.Fatal("expected the apply error to be retried within the deadline")
		}
		rj.Status.StartedAt = &metav1.Time{Time: time.Now().Add(-2 * psmdbDefaultRestoreDeadline)}
		if err := c.Status().Update(ctx, rj); err != nil {
			t.Fatal(err)
		}
		if cond := reconcile(t, r, c, backup, rj); rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseFailed || cond == nil || !strings.Contains(cond.Message, "apply refused") {
			t.Fatalf("expected Failed naming the apply error, got phase %q, %+v", rj.Status.Phase, cond)
		}
		if n := len(mongodbRestoresIn(t, c)); n != 0 {
			t.Fatalf("no restore may reach the operator, got %d", n)
		}
	})

	t.Run("to-copy restore that will be refused: target left as it was", func(t *testing.T) {
		r, c, backup, rj := build(t, nil, newMinio, true, true)
		app := &mongodbapp.MongoDB{}
		if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: "target"}, app); err != nil {
			t.Fatal(err)
		}
		app.Spec.Databases = nil
		if err := c.Update(context.Background(), app); err != nil {
			t.Fatal(err)
		}
		if cond := reconcile(t, r, c, backup, rj); rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseFailed || cond == nil || cond.Reason != mongodbReasonToCopyRefused {
			t.Fatalf("expected Failed with %s, got phase %q, %+v", mongodbReasonToCopyRefused, rj.Status.Phase, cond)
		}
		if raw := targetStorage(t, c); raw != "" {
			t.Fatalf("a refused restore must not touch the target's storage, got %s", raw)
		}
	})

	t.Run("strategy removed since the backup: restored without injection", func(t *testing.T) {
		r, c, backup, rj := build(t, nil, newMinio, true, true)
		if err := c.Delete(context.Background(), &strategyv1alpha1.MongoDB{ObjectMeta: metav1.ObjectMeta{Name: "cozy-default-mongodb"}}); err != nil {
			t.Fatal(err)
		}
		reconcile(t, r, c, backup, rj)
		if raw := targetStorage(t, c); raw != "" {
			t.Fatalf("nothing can be injected without the strategy, got %s", raw)
		}
		if n := len(mongodbRestoresIn(t, c)); n != 1 {
			t.Fatalf("the restore must proceed from the recorded backupSource, got %d restores", n)
		}
	})

	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, c client.Client)
		own   bool
	}{
		{name: "strategy removed", setup: func(t *testing.T, c client.Client) {
			if err := c.Delete(context.Background(), &strategyv1alpha1.MongoDB{ObjectMeta: metav1.ObjectMeta{Name: "cozy-default-mongodb"}}); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "target on its own bucket", own: true},
	} {
		t.Run("minio source, target on a pbm without minio, "+tc.name+": no restore", func(t *testing.T) {
			r, c, backup, rj := build(t, nil, newMinio, !tc.own, true)
			if tc.setup != nil {
				tc.setup(t, c)
			}
			cluster := &psmdbtypes.PerconaServerMongoDB{}
			if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: mongodbNameForApp("target")}, cluster); err != nil {
				t.Fatal(err)
			}
			cluster.Status.BackupVersion = "2.11.0"
			if err := c.Update(context.Background(), cluster); err != nil {
				t.Fatal(err)
			}
			if cond := reconcile(t, r, c, backup, rj); cond == nil || cond.Reason != psmdbReasonBackupAgentTooOld {
				t.Fatalf("expected %s, got %+v", psmdbReasonBackupAgentTooOld, cond)
			}
			if n := len(mongodbRestoresIn(t, c)); n != 0 {
				t.Fatalf("a minio source must not reach agents that cannot read it, got %d restores", n)
			}
		})
	}

	t.Run("operator restore already running: storage preparation does not hold it", func(t *testing.T) {
		r, c, backup, rj := build(t, nil, newMinio, true, false)
		inflight := &psmdbtypes.PerconaServerMongoDBRestore{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "tenant", Name: "rj-ca-running",
				Labels: map[string]string{
					backupsv1alpha1.OwningJobNameLabel:      rj.Name,
					backupsv1alpha1.OwningJobNamespaceLabel: rj.Namespace,
				},
			},
			Status: psmdbtypes.PerconaServerMongoDBRestoreStatus{State: psmdbtypes.StateRunning},
		}
		if err := c.Create(context.Background(), inflight); err != nil {
			t.Fatal(err)
		}
		cond := reconcile(t, r, c, backup, rj)
		if cond != nil && cond.Reason == "EndpointCASecretMissing" || rj.Status.Phase == backupsv1alpha1.RestoreJobPhaseFailed {
			t.Fatalf("a restore the operator is running must be followed, not held on the target's storage, got phase %q, %+v", rj.Status.Phase, cond)
		}
		if raw := targetStorage(t, c); raw != "" {
			t.Fatalf("the target's storage must not be touched under a running restore, got %s", raw)
		}
	})

	t.Run("cache behind a re-render that brought the chart's tasks back: no injection", func(t *testing.T) {
		r, c, backup, rj := build(t, nil, newMinio, true, true)
		cluster := &psmdbtypes.PerconaServerMongoDB{}
		if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: mongodbNameForApp("target")}, cluster); err != nil {
			t.Fatal(err)
		}
		cluster.Spec.Backup.Tasks = []runtime.RawExtension{{Raw: []byte(`{"name":"daily","enabled":true}`)}}
		obj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(cluster)
		if err != nil {
			t.Fatal(err)
		}
		live := &unstructured.Unstructured{Object: obj}
		live.SetAPIVersion(psmdbtypes.GroupVersion.String())
		live.SetKind("PerconaServerMongoDB")
		r.Interface = dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
			map[schema.GroupVersionResource]string{psmdbClusterGVR: "PerconaServerMongoDBList"}, live)
		reconcile(t, r, c, backup, rj)
		if raw := targetStorage(t, c); raw != "" {
			t.Fatalf("the storage the live cluster's tasks name must not be written over, got %s", raw)
		}
	})

	t.Run("target still on a pbm without minio: no injection, no restore", func(t *testing.T) {
		r, c, backup, rj := build(t, nil, newMinio, true, true)
		cluster := &psmdbtypes.PerconaServerMongoDB{}
		if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: mongodbNameForApp("target")}, cluster); err != nil {
			t.Fatal(err)
		}
		cluster.Status.BackupVersion = "2.11.0"
		if err := c.Update(context.Background(), cluster); err != nil {
			t.Fatal(err)
		}
		if cond := reconcile(t, r, c, backup, rj); cond == nil || cond.Reason != psmdbReasonBackupAgentTooOld {
			t.Fatalf("expected %s, got %+v", psmdbReasonBackupAgentTooOld, cond)
		}
		if raw := targetStorage(t, c); raw != "" {
			t.Fatalf("a minio storage must not reach agents that cannot read it, got %s", raw)
		}
		if n := len(mongodbRestoresIn(t, c)); n != 0 {
			t.Fatalf("no restore may reach the operator, got %d", n)
		}
	})

	t.Run("target on its own bucket is left alone", func(t *testing.T) {
		r, c, backup, rj := build(t, oldS3, nil, false, true)
		reconcile(t, r, c, backup, rj)
		if raw := targetStorage(t, c); raw != ownStorage {
			t.Fatalf("the target's own storage must not be written over, got %s", raw)
		}
		if n := len(mongodbRestoresIn(t, c)); n != 1 {
			t.Fatalf("the restore must proceed as before, got %d restores", n)
		}
	})

	t.Run("useSystemBucket target still carrying the chart's tasks is left alone", func(t *testing.T) {
		r, c, backup, rj := build(t, nil, newMinio, true, true)
		cluster := &psmdbtypes.PerconaServerMongoDB{}
		if err := c.Get(context.Background(), types.NamespacedName{Namespace: "tenant", Name: mongodbNameForApp("target")}, cluster); err != nil {
			t.Fatal(err)
		}
		cluster.Spec.Backup.Tasks = []runtime.RawExtension{{Raw: []byte(`{"name":"daily","enabled":true,"storageName":"s3-storage"}`)}}
		if err := c.Update(context.Background(), cluster); err != nil {
			t.Fatal(err)
		}
		reconcile(t, r, c, backup, rj)
		if raw := targetStorage(t, c); raw != "" {
			t.Fatalf("the storage the chart's tasks write to must not be taken over, got %s", raw)
		}
		if n := len(mongodbRestoresIn(t, c)); n != 1 {
			t.Fatalf("the restore must proceed as before, got %d restores", n)
		}
	})

	t.Run("own-bucket backup into a useSystemBucket target is left alone", func(t *testing.T) {
		r, c, backup, rj := build(t, oldS3, nil, true, true)
		raw, err := marshalMongoDBBackupSnapshot(&psmdbtypes.PerconaServerMongoDBBackup{Status: psmdbtypes.PerconaServerMongoDBBackupStatus{
			Destination: "s3://cozy-backups/tenant/src/2026-12-01T00:00:00Z", S3: oldS3,
		}}, &strategyv1alpha1.MongoDBTemplate{Type: "logical"}, "s3-storage", nil, false)
		if err != nil {
			t.Fatalf("marshal snapshot: %v", err)
		}
		backup.Status.UnderlyingResources = raw
		reconcile(t, r, c, backup, rj)
		if raw := targetStorage(t, c); raw != "" {
			t.Fatalf("a restore of an own-bucket backup must not inject the platform storage, got %s", raw)
		}
		if n := len(mongodbRestoresIn(t, c)); n != 1 {
			t.Fatalf("the restore must proceed as before, got %d restores", n)
		}
	})
}

// patchFailingClient refuses every Patch, standing in for a server-side apply
// that keeps failing.
type patchFailingClient struct{ client.Client }

func (patchFailingClient) Patch(context.Context, client.Object, client.Patch, ...client.PatchOption) error {
	return errors.New("apply refused")
}
