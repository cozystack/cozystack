// SPDX-License-Identifier: Apache-2.0
package backupcontroller

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	strategyv1alpha1 "github.com/cozystack/cozystack/api/backups/strategy/v1alpha1"
	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
	"github.com/cozystack/cozystack/internal/backupcontroller/mariadbapp"
	"github.com/cozystack/cozystack/internal/backupcontroller/mariadbtypes"
)

// ---------------------------------------------------------------------------
// Validation
// ---------------------------------------------------------------------------

func TestValidateMariaDBApplicationRef(t *testing.T) {
	apps := mariadbapp.GroupName
	other := "other.example.com"
	cases := []struct {
		name    string
		ref     corev1.TypedLocalObjectReference
		wantErr bool
	}{
		{"happy path with apps group", corev1.TypedLocalObjectReference{Kind: "MariaDB", Name: "x", APIGroup: &apps}, false},
		{"empty apiGroup is accepted", corev1.TypedLocalObjectReference{Kind: "MariaDB", Name: "x"}, false},
		{"foreign apiGroup rejected", corev1.TypedLocalObjectReference{Kind: "MariaDB", Name: "x", APIGroup: &other}, true},
		{"wrong kind rejected", corev1.TypedLocalObjectReference{Kind: "Postgres", Name: "x", APIGroup: &apps}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateMariaDBApplicationRef(tc.ref)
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
// Storage builder
// ---------------------------------------------------------------------------

func TestBuildMariaDBBackupStorage_S3(t *testing.T) {
	tlsEnabled := true
	in := strategyv1alpha1.MariaDBStorageTemplate{
		S3: &strategyv1alpha1.MariaDBS3Template{
			Bucket:   "bkt",
			Endpoint: "s3.example:9000",
			Prefix:   "mariadb/",
			Region:   "us-east-1",
			AccessKeyIDSecretKeyRef: strategyv1alpha1.MariaDBSecretKeySelector{
				Name: "creds", Key: "AWS_ACCESS_KEY_ID",
			},
			SecretAccessKeySecretKeyRef: strategyv1alpha1.MariaDBSecretKeySelector{
				Name: "creds", Key: "AWS_SECRET_ACCESS_KEY",
			},
			TLS: &strategyv1alpha1.MariaDBS3TLS{
				Enabled: tlsEnabled,
				CASecretKeyRef: &strategyv1alpha1.MariaDBSecretKeySelector{
					Name: "ca", Key: "ca.crt",
				},
			},
		},
	}
	got, err := buildMariaDBBackupStorage(in)
	if err != nil {
		t.Fatalf("buildMariaDBBackupStorage: %v", err)
	}
	want := mariadbtypes.BackupStorage{
		S3: &mariadbtypes.S3Storage{
			Bucket:                      "bkt",
			Endpoint:                    "s3.example:9000",
			Prefix:                      "mariadb/",
			Region:                      "us-east-1",
			AccessKeyIdSecretKeyRef:     mariadbtypes.SecretKeySelector{Name: "creds", Key: "AWS_ACCESS_KEY_ID"},
			SecretAccessKeySecretKeyRef: mariadbtypes.SecretKeySelector{Name: "creds", Key: "AWS_SECRET_ACCESS_KEY"},
			TLS: &mariadbtypes.S3TLS{
				Enabled:        true,
				CASecretKeyRef: &mariadbtypes.SecretKeySelector{Name: "ca", Key: "ca.crt"},
			},
		},
	}
	if !apiequality.Semantic.DeepEqual(got, want) {
		t.Fatalf("S3 storage mismatch\n got: %#v\nwant: %#v", got, want)
	}
}

func TestBuildMariaDBBackupStorage_PVC(t *testing.T) {
	pvc := &corev1.PersistentVolumeClaimSpec{
		AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
	}
	got, err := buildMariaDBBackupStorage(strategyv1alpha1.MariaDBStorageTemplate{
		PersistentVolumeClaim: pvc,
	})
	if err != nil {
		t.Fatalf("buildMariaDBBackupStorage: %v", err)
	}
	if got.PersistentVolumeClaim == nil || got.S3 != nil || got.Volume != nil {
		t.Fatalf("expected only PVC branch populated, got %#v", got)
	}
}

func TestBuildMariaDBBackupStorage_RejectsEmpty(t *testing.T) {
	if _, err := buildMariaDBBackupStorage(strategyv1alpha1.MariaDBStorageTemplate{}); err == nil {
		t.Fatalf("expected error for empty storage block, got nil")
	}
}

// TestBuildMariaDBBackupStorage_RejectsMultiple pins the defence-in-depth
// check against a strategy CR that names more than one storage branch. The
// CRD's XValidation rule rejects this at admission, but a strategy CR that
// pre-dates the rule (or one applied with --force or by an actor bypassing
// admission) must still surface a clean validation error instead of having
// the driver silently pick whichever branch comes first in source order.
func TestBuildMariaDBBackupStorage_RejectsMultiple(t *testing.T) {
	in := strategyv1alpha1.MariaDBStorageTemplate{
		S3:                    &strategyv1alpha1.MariaDBS3Template{Bucket: "b", Endpoint: "e"},
		PersistentVolumeClaim: &corev1.PersistentVolumeClaimSpec{},
	}
	if _, err := buildMariaDBBackupStorage(in); err == nil {
		t.Fatalf("expected error when both s3 and persistentVolumeClaim are set, got nil")
	}
}

// ---------------------------------------------------------------------------
// Templating
// ---------------------------------------------------------------------------

func TestRenderMariaDBTemplate_TemplatingApplicationName(t *testing.T) {
	tmpl := strategyv1alpha1.MariaDBTemplate{
		Storage: strategyv1alpha1.MariaDBStorageTemplate{
			S3: &strategyv1alpha1.MariaDBS3Template{
				Bucket:   "{{ .Parameters.bucket }}",
				Endpoint: "s3.example:9000",
				Prefix:   "{{ .Application.metadata.name }}/",
				AccessKeyIDSecretKeyRef: strategyv1alpha1.MariaDBSecretKeySelector{
					Name: "{{ .Application.metadata.name }}-creds", Key: "AWS_ACCESS_KEY_ID",
				},
				SecretAccessKeySecretKeyRef: strategyv1alpha1.MariaDBSecretKeySelector{
					Name: "{{ .Application.metadata.name }}-creds", Key: "AWS_SECRET_ACCESS_KEY",
				},
			},
		},
	}
	app := newMariaDBApp("mariadb-src", "tenant")
	got, err := renderMariaDBTemplate(tmpl, app, map[string]string{"bucket": "shared-bucket"})
	if err != nil {
		t.Fatalf("renderMariaDBTemplate: %v", err)
	}
	if got.Storage.S3.Bucket != "shared-bucket" {
		t.Errorf("Bucket parameter not templated: got %q", got.Storage.S3.Bucket)
	}
	if got.Storage.S3.Prefix != "mariadb-src/" {
		t.Errorf("Prefix not templated: got %q", got.Storage.S3.Prefix)
	}
	if got.Storage.S3.AccessKeyIDSecretKeyRef.Name != "mariadb-src-creds" {
		t.Errorf("AccessKey Secret name not templated: got %q", got.Storage.S3.AccessKeyIDSecretKeyRef.Name)
	}
}

// ---------------------------------------------------------------------------
// Backup-side "operator MariaDB CR not found" branch — transient + deadline
// ---------------------------------------------------------------------------

// TestReconcileMariaDBBackup_TargetMariaDBNotFoundIsTransient mirrors the
// RestoreJob counterpart (TestReconcileMariaDBRestore_TargetMariaDBNotFound
// IsTransient). PR #2605 FU-1: the BackupJob path used to requeue
// forever when the operator-side k8s.mariadb.com/MariaDB CR never came
// up; the fix adds a wall-clock deadline so a permanently-missing CR
// eventually marks the BackupJob Failed instead of pinning it Running.
func TestReconcileMariaDBBackup_TargetMariaDBNotFoundIsTransient(t *testing.T) {
	strategyAPIGroup := strategyv1alpha1.GroupVersion.Group

	mkResolved := func() *ResolvedBackupConfig {
		return &ResolvedBackupConfig{
			StrategyRef: corev1.TypedLocalObjectReference{
				APIGroup: &strategyAPIGroup,
				Kind:     strategyv1alpha1.MariaDBStrategyKind,
				Name:     "mdb-strategy",
			},
		}
	}
	mkStrategy := func() *strategyv1alpha1.MariaDB {
		return &strategyv1alpha1.MariaDB{
			ObjectMeta: metav1.ObjectMeta{Name: "mdb-strategy"},
			Spec:       strategyv1alpha1.MariaDBSpec{Template: *newRenderedMariaDBTemplate()},
		}
	}

	t.Run("fresh StartedAt → transient requeue, no terminal failure", func(t *testing.T) {
		now := metav1.Now()
		bj := newMariaDBBackupJob("bj-fresh", "tenant")
		bj.Status.StartedAt = &now
		app := newMariaDBApp("mariadb-src", "tenant")
		// NO operator-side mariadbtypes.MariaDB CR seeded — that drives
		// the NotFound branch under test.
		c := newMariaDBStrategyTestClient(t, bj, app, mkStrategy())
		r := &BackupJobReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(10)}

		res, err := r.reconcileMariaDB(context.Background(), bj, mkResolved())
		if err != nil {
			t.Fatalf("reconcileMariaDB: %v", err)
		}
		if res.RequeueAfter == 0 {
			t.Errorf("expected transient requeue, got %+v", res)
		}
		if bj.Status.Phase == backupsv1alpha1.BackupJobPhaseFailed {
			t.Errorf("fresh BackupJob must NOT be marked Failed: phase=%q", bj.Status.Phase)
		}
		cond := apimeta.FindStatusCondition(bj.Status.Conditions, "Ready")
		if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != "MariaDBNotReady" {
			t.Errorf("expected Ready=False/MariaDBNotReady, got %+v", cond)
		}
	})

	t.Run("StartedAt > deadline → terminal Failed", func(t *testing.T) {
		expired := metav1.NewTime(time.Now().Add(-(mariadbDefaultBackupDeadline + time.Minute)))
		bj := newMariaDBBackupJob("bj-expired", "tenant")
		bj.Status.StartedAt = &expired
		app := newMariaDBApp("mariadb-src", "tenant")
		c := newMariaDBStrategyTestClient(t, bj, app, mkStrategy())
		r := &BackupJobReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(10)}

		res, err := r.reconcileMariaDB(context.Background(), bj, mkResolved())
		if err != nil {
			t.Fatalf("reconcileMariaDB: %v", err)
		}
		if res.RequeueAfter != 0 {
			t.Errorf("expected terminal failure with no requeue, got %+v", res)
		}
		if bj.Status.Phase != backupsv1alpha1.BackupJobPhaseFailed {
			t.Fatalf("expected Phase=Failed after deadline, got %q", bj.Status.Phase)
		}
		if !strings.Contains(bj.Status.Message, "never reached existence within") {
			t.Errorf("expected timeout message, got %q", bj.Status.Message)
		}
	})
}

// ---------------------------------------------------------------------------
// Backup-side ensure idempotency
// ---------------------------------------------------------------------------

func TestEnsureMariaDBBackup_IdempotentByLabel(t *testing.T) {
	c := newMariaDBStrategyTestClient(t)
	r := &BackupJobReconciler{Client: c, Scheme: c.Scheme()}
	job := newMariaDBBackupJob("bj-1", "tenant")
	if err := c.Create(context.Background(), job); err != nil {
		t.Fatalf("seed BackupJob: %v", err)
	}
	rendered := newRenderedMariaDBTemplate()

	first, err := r.ensureMariaDBBackup(context.Background(), job, rendered)
	if err != nil {
		t.Fatalf("first ensureMariaDBBackup: %v", err)
	}
	second, err := r.ensureMariaDBBackup(context.Background(), job, rendered)
	if err != nil {
		t.Fatalf("second ensureMariaDBBackup: %v", err)
	}
	if first.Name != second.Name {
		t.Errorf("expected idempotent reuse: first=%q second=%q", first.Name, second.Name)
	}

	list := &mariadbtypes.BackupList{}
	if err := c.List(context.Background(), list, client.InNamespace("tenant")); err != nil {
		t.Fatalf("list backups: %v", err)
	}
	if len(list.Items) != 1 {
		t.Fatalf("expected exactly one operator Backup CR, got %d", len(list.Items))
	}
	got := &list.Items[0]
	// The cozystack mariadb ApplicationDefinition prefixes the release name
	// with "mariadb-", so a BackupJob targeting applicationRef.name=mariadb-src
	// is reconciled against k8s.mariadb.com/MariaDB named mariadb-mariadb-src.
	if got.Spec.MariaDBRef.Name != "mariadb-mariadb-src" {
		t.Errorf("MariaDBRef.Name: got %q want mariadb-mariadb-src", got.Spec.MariaDBRef.Name)
	}
	if got.Spec.Storage.S3 == nil || got.Spec.Storage.S3.Bucket != "bkt" {
		t.Errorf("storage S3 bucket: got %#v want bkt", got.Spec.Storage)
	}
	if got.Labels[backupsv1alpha1.OwningJobNameLabel] != "bj-1" {
		t.Errorf("OwningJobName label missing or wrong: %v", got.Labels)
	}
	// The grant table must be excluded from the dump: the operator otherwise
	// ships mysql.global_priv even for a scoped backup, and a restore into a
	// copy would then overwrite the target's chart-managed users and root with
	// the source's hashes, which never match <release>-credentials.
	if got.Spec.IgnoreGlobalPriv == nil || !*got.Spec.IgnoreGlobalPriv {
		t.Errorf("IgnoreGlobalPriv: got %v want true", got.Spec.IgnoreGlobalPriv)
	}
}

// ---------------------------------------------------------------------------
// Restore-side ensure idempotency + target rewrite
// ---------------------------------------------------------------------------

func TestFindMariaDBRestoreForJob_FindsTheCreatedRestore(t *testing.T) {
	c := newMariaDBStrategyTestClient(t)
	r := &RestoreJobReconciler{Client: c, Scheme: c.Scheme()}
	rj := newMariaDBRestoreJob("rj-1", "tenant")
	if err := c.Create(context.Background(), rj); err != nil {
		t.Fatalf("seed RestoreJob: %v", err)
	}

	if none, _, err := r.findMariaDBRestoreForJob(context.Background(), rj, "mariadb-target"); err != nil || none != nil {
		t.Fatalf("findMariaDBRestoreForJob before create = %v, %v; want none", none, err)
	}
	created, err := r.createMariaDBRestore(context.Background(), rj, "src-backup", "mariadb-target", "2026-10-21T10:00:05Z")
	if err != nil {
		t.Fatalf("createMariaDBRestore: %v", err)
	}
	found, _, err := r.findMariaDBRestoreForJob(context.Background(), rj, "mariadb-target")
	if err != nil || found == nil || found.Name != created.Name {
		t.Fatalf("findMariaDBRestoreForJob = %v, %v; want the Restore just created", found, err)
	}
	list := &mariadbtypes.RestoreList{}
	if err := c.List(context.Background(), list, client.InNamespace("tenant")); err != nil {
		t.Fatalf("list restores: %v", err)
	}
	if len(list.Items) != 1 {
		t.Fatalf("expected exactly one operator Restore CR, got %d", len(list.Items))
	}
	got := &list.Items[0]
	if got.Spec.MariaDBRef.Name != "mariadb-target" {
		t.Errorf("MariaDBRef.Name: got %q want mariadb-target", got.Spec.MariaDBRef.Name)
	}
	if got.Spec.BackupRef == nil || got.Spec.BackupRef.Name != "src-backup" || got.Spec.BackupRef.Kind != mariadbtypes.BackupKind {
		t.Errorf("BackupRef mismatch: %#v", got.Spec.BackupRef)
	}
	if got.Spec.TargetRecoveryTime != "2026-10-21T10:00:05Z" {
		t.Errorf("TargetRecoveryTime: got %q want 2026-10-21T10:00:05Z", got.Spec.TargetRecoveryTime)
	}
}

// ---------------------------------------------------------------------------
// resolveMariaDBRestoreTarget (in-place vs to-copy)
// ---------------------------------------------------------------------------

func TestResolveMariaDBRestoreTarget(t *testing.T) {
	apps := mariadbapp.GroupName
	backup := &backupsv1alpha1.Backup{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "src-bk"},
		Spec: backupsv1alpha1.BackupSpec{
			ApplicationRef: corev1.TypedLocalObjectReference{
				Kind: "MariaDB", Name: "mariadb-src", APIGroup: &apps,
			},
		},
	}

	t.Run("in-place: missing targetApplicationRef inherits source", func(t *testing.T) {
		rj := &backupsv1alpha1.RestoreJob{Spec: backupsv1alpha1.RestoreJobSpec{}}
		r := &RestoreJobReconciler{}
		got := r.resolveMariaDBRestoreTarget(rj, backup)
		if got.AppName != "mariadb-src" {
			t.Errorf("in-place AppName: got %q want mariadb-src", got.AppName)
		}
		if got.Kind != "MariaDB" {
			t.Errorf("in-place Kind: got %q want MariaDB", got.Kind)
		}
	})

	t.Run("to-copy: targetApplicationRef wins over source", func(t *testing.T) {
		rj := &backupsv1alpha1.RestoreJob{
			Spec: backupsv1alpha1.RestoreJobSpec{
				TargetApplicationRef: &corev1.TypedLocalObjectReference{
					Kind: "MariaDB", Name: "mariadb-target", APIGroup: &apps,
				},
			},
		}
		r := &RestoreJobReconciler{}
		got := r.resolveMariaDBRestoreTarget(rj, backup)
		if got.AppName != "mariadb-target" {
			t.Errorf("to-copy AppName: got %q want mariadb-target", got.AppName)
		}
	})
}

// ---------------------------------------------------------------------------
// Snapshot persistence round-trip
// ---------------------------------------------------------------------------

func TestMarshalMariaDBBackupSnapshot_RoundTrip(t *testing.T) {
	rendered := newRenderedMariaDBTemplate()
	parameters := map[string]string{"region": "us-east-1"}
	raw, err := marshalMariaDBBackupSnapshot(rendered, parameters)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if raw == nil || len(raw.Raw) == 0 {
		t.Fatalf("expected non-empty RawExtension")
	}
	var snap mariadbBackupSnapshot
	if err := json.Unmarshal(raw.Raw, &snap); err != nil {
		t.Fatalf("decode snapshot: %v", err)
	}
	if snap.Kind != mariadbBackupSnapshotKind {
		t.Errorf("snapshot kind: got %q want %q", snap.Kind, mariadbBackupSnapshotKind)
	}
	if snap.Storage == nil || snap.Storage.S3 == nil || snap.Storage.S3.Bucket != "bkt" {
		t.Errorf("snapshot storage: %#v", snap.Storage)
	}
	if got := snap.Parameters["region"]; got != "us-east-1" {
		t.Errorf("snapshot parameters: got %#v", snap.Parameters)
	}
}

// ---------------------------------------------------------------------------
// Restore options
// ---------------------------------------------------------------------------

func TestParseMariaDBRestoreOptions_BestEffortDump(t *testing.T) {
	cases := []struct {
		raw     string
		want    bool
		wantErr bool
	}{
		{raw: `{}`},
		{raw: `{"bestEffortDump":null}`},
		{raw: `{"bestEffortDump":true}`, want: true},
		{raw: `{"bestEffortDump":false}`},
		{raw: `{"bestEffortDump":"true"}`, want: true},
		{raw: `{"bestEffortDump":"false"}`},
		{raw: `{"bestEffortDump":"true","restoreTimeoutSeconds":"7200"}`, want: true},
		{raw: `{"bestEffortDump":""}`, wantErr: true},
		{raw: `{"bestEffortDump":"yes"}`, wantErr: true},
		{raw: `{"bestEffortDump":1}`, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.raw, func(t *testing.T) {
			got, err := parseMariaDBRestoreOptions(&runtime.RawExtension{Raw: []byte(tc.raw)})
			if (err != nil) != tc.wantErr {
				t.Fatalf("error = %v, want error %t", err, tc.wantErr)
			}
			if bool(got.BestEffortDump) != tc.want {
				t.Errorf("BestEffortDump = %t, want %t", got.BestEffortDump, tc.want)
			}
		})
	}
}

func TestParseMariaDBRestoreOptions(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		want    int64
		wantErr bool
	}{
		{"nil blob", "", 0, false},
		{"missing fields", `{"foo":"bar"}`, 0, false},
		{"override", `{"restoreTimeoutSeconds":7200}`, 7200, false},
		{"override as a string", `{"restoreTimeoutSeconds":"7200"}`, 7200, false},
		{"not a number", `{"restoreTimeoutSeconds":"2h"}`, 0, true},
		{"empty string", `{"restoreTimeoutSeconds":""}`, 0, true},
		{"malformed", `not-json`, 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var ext *runtime.RawExtension
			if tc.raw != "" {
				ext = &runtime.RawExtension{Raw: []byte(tc.raw)}
			}
			got, err := parseMariaDBRestoreOptions(ext)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected parse error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected parse error: %v", err)
			}
			if int64(got.RestoreTimeoutSeconds) != tc.want {
				t.Errorf("RestoreTimeoutSeconds: got %d want %d", got.RestoreTimeoutSeconds, tc.want)
			}
		})
	}
}

func TestMariaDBRestoreOptions_EffectiveDeadline(t *testing.T) {
	cases := []struct {
		name string
		opts MariaDBRestoreOptions
		want time.Duration
	}{
		{"unset", MariaDBRestoreOptions{}, mariadbDefaultRestoreDeadline},
		{"zero", MariaDBRestoreOptions{RestoreTimeoutSeconds: 0}, mariadbDefaultRestoreDeadline},
		{"negative", MariaDBRestoreOptions{RestoreTimeoutSeconds: -1}, mariadbDefaultRestoreDeadline},
		{"override", MariaDBRestoreOptions{RestoreTimeoutSeconds: 7200}, 2 * time.Hour},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.opts.effectiveRestoreDeadline(); got != tc.want {
				t.Errorf("got %s want %s", got, tc.want)
			}
		})
	}
}

func TestMariaDBBackupDeadlineExceeded(t *testing.T) {
	if mariadbBackupDeadlineExceeded(nil) {
		t.Fatalf("nil StartedAt must not trip the gate (deadline starts when StartedAt is set)")
	}
	recent := metav1.NewTime(time.Now())
	if mariadbBackupDeadlineExceeded(&recent) {
		t.Fatalf("recent StartedAt must not trip the gate")
	}
	old := metav1.NewTime(time.Now().Add(-2 * mariadbDefaultBackupDeadline))
	if !mariadbBackupDeadlineExceeded(&old) {
		t.Fatalf("StartedAt past default deadline must trip the gate")
	}
}

// ---------------------------------------------------------------------------
// URI synthesis
// ---------------------------------------------------------------------------

func TestMariaDBBackupURI(t *testing.T) {
	rendered := &strategyv1alpha1.MariaDBTemplate{
		Storage: strategyv1alpha1.MariaDBStorageTemplate{
			S3: &strategyv1alpha1.MariaDBS3Template{
				Bucket: "bkt",
				Prefix: "mariadb-src",
			},
		},
	}
	mdb := &mariadbtypes.Backup{ObjectMeta: metav1.ObjectMeta{Name: "bj-1-abc"}}
	got := mariadbBackupURI(rendered, mdb)
	want := "s3://bkt/mariadb-src/bj-1-abc"
	if got != want {
		t.Errorf("URI: got %q want %q", got, want)
	}
}

func TestMariaDBBackupURI_NoS3IsEmpty(t *testing.T) {
	rendered := &strategyv1alpha1.MariaDBTemplate{
		Storage: strategyv1alpha1.MariaDBStorageTemplate{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimSpec{},
		},
	}
	if got := mariadbBackupURI(rendered, &mariadbtypes.Backup{}); got != "" {
		t.Fatalf("non-S3 storage must produce empty URI; got %q", got)
	}
}

// TestMariaDBBackupURI_EmptyPrefix pins the no-prefix S3 URI shape. With
// Prefix="" the helper must produce s3://<bucket>/<name> (no leading
// double slash), not s3://<bucket>//<name>. Without this, a future
// refactor that reorders the `%s/%s` formatting could regress
// silently because the only currently-exercised path uses a non-empty
// prefix.
func TestMariaDBBackupURI_EmptyPrefix(t *testing.T) {
	rendered := &strategyv1alpha1.MariaDBTemplate{
		Storage: strategyv1alpha1.MariaDBStorageTemplate{
			S3: &strategyv1alpha1.MariaDBS3Template{
				Bucket: "bkt",
				Prefix: "",
			},
		},
	}
	mdb := &mariadbtypes.Backup{ObjectMeta: metav1.ObjectMeta{Name: "bj-1-abc"}}
	got := mariadbBackupURI(rendered, mdb)
	want := "s3://bkt/bj-1-abc"
	if got != want {
		t.Errorf("URI: got %q want %q", got, want)
	}
}

// TestFindMariaDBBackupForJob_DuplicateMatches pins #9: when more than
// one operator-side Backup carries the same OwningJob label pair (a
// theoretical race between two controller replicas calling Create
// between the first list returning empty and the cache catching up), the
// function must still return a deterministic single result rather than
// panicking on multi-hit. The contract is "return list.Items[0]" - the
// caller's caches and the API list ordering are stable per-revision, so
// a steady stream of reconciles converges on the same pick.
func TestFindMariaDBBackupForJob_DuplicateMatches(t *testing.T) {
	job := newMariaDBBackupJob("bj-dup", "tenant")
	dup1 := &mariadbtypes.Backup{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "tenant", Name: "bj-dup-aaa",
			Labels: map[string]string{
				backupsv1alpha1.OwningJobNameLabel:      job.Name,
				backupsv1alpha1.OwningJobNamespaceLabel: job.Namespace,
			},
		},
	}
	dup2 := &mariadbtypes.Backup{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "tenant", Name: "bj-dup-bbb",
			Labels: map[string]string{
				backupsv1alpha1.OwningJobNameLabel:      job.Name,
				backupsv1alpha1.OwningJobNamespaceLabel: job.Namespace,
			},
		},
	}
	c := newMariaDBStrategyTestClient(t, job, dup1, dup2)
	r := &BackupJobReconciler{Client: c, Scheme: c.Scheme()}

	got, err := r.findMariaDBBackupForJob(context.Background(), job)
	if err != nil {
		t.Fatalf("findMariaDBBackupForJob: %v", err)
	}
	if got == nil {
		t.Fatalf("expected one Backup, got nil")
	}
	// fake client lists in name order; either name is a valid pick under
	// the contract, but the result must be one of the seeded duplicates,
	// not a synthesised empty.
	if got.Name != dup1.Name && got.Name != dup2.Name {
		t.Errorf("returned Backup name %q did not match any seeded duplicate (%q, %q)", got.Name, dup1.Name, dup2.Name)
	}

	// Double-call must return the same pick - the function is meant to be
	// idempotent under repeated reconciles even when duplicates exist.
	again, err := r.findMariaDBBackupForJob(context.Background(), job)
	if err != nil {
		t.Fatalf("second findMariaDBBackupForJob: %v", err)
	}
	if again == nil || again.Name != got.Name {
		t.Errorf("non-deterministic duplicate pick: first=%q second=%q", got.Name, name(again))
	}
}

func name(b *mariadbtypes.Backup) string {
	if b == nil {
		return "<nil>"
	}
	return b.Name
}

// TestCreateMariaDBBackupArtifact_ArtifactShape pins #8: the Cozystack
// Backup artefact gets Status.Artifact populated only when the rendered
// storage produces a stable URI (S3); for PVC/Volume the URI helper
// returns "" and the artefact should leave Status.Artifact nil rather
// than carry Artifact{URI: ""} which is a worse signal than no artefact
// at all.
func TestCreateMariaDBBackupArtifact_ArtifactShape(t *testing.T) {
	apps := mariadbapp.GroupName
	resolved := &ResolvedBackupConfig{
		StrategyRef: corev1.TypedLocalObjectReference{
			Kind: "MariaDB", Name: "mariadb-strategy-default",
		},
		Parameters: map[string]string{},
	}
	mdbBackup := &mariadbtypes.Backup{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "src-op-bk"}}

	t.Run("S3 storage populates Artifact with URI", func(t *testing.T) {
		job := &backupsv1alpha1.BackupJob{
			ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "bj-s3"},
			Spec: backupsv1alpha1.BackupJobSpec{
				ApplicationRef: corev1.TypedLocalObjectReference{Kind: "MariaDB", Name: "src", APIGroup: &apps},
			},
		}
		c := newMariaDBStrategyTestClient(t, job)
		r := &BackupJobReconciler{Client: c, Scheme: c.Scheme()}
		rendered := newRenderedMariaDBTemplate()
		rendered.Storage.S3.Prefix = "src/"

		artefact, err := r.createMariaDBBackupArtifact(context.Background(), job, resolved, mdbBackup, rendered)
		if err != nil {
			t.Fatalf("createMariaDBBackupArtifact: %v", err)
		}
		if artefact.Status.Artifact == nil {
			t.Fatalf("S3 storage must populate Status.Artifact")
		}
		if artefact.Status.Artifact.URI == "" {
			t.Errorf("S3 storage Artifact.URI: got empty, want non-empty")
		}
	})

	t.Run("PVC storage leaves Artifact nil", func(t *testing.T) {
		job := &backupsv1alpha1.BackupJob{
			ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "bj-pvc"},
			Spec: backupsv1alpha1.BackupJobSpec{
				ApplicationRef: corev1.TypedLocalObjectReference{Kind: "MariaDB", Name: "src", APIGroup: &apps},
			},
		}
		c := newMariaDBStrategyTestClient(t, job)
		r := &BackupJobReconciler{Client: c, Scheme: c.Scheme()}
		rendered := &strategyv1alpha1.MariaDBTemplate{
			Storage: strategyv1alpha1.MariaDBStorageTemplate{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimSpec{},
			},
		}

		artefact, err := r.createMariaDBBackupArtifact(context.Background(), job, resolved, mdbBackup, rendered)
		if err != nil {
			t.Fatalf("createMariaDBBackupArtifact: %v", err)
		}
		if artefact.Status.Artifact != nil {
			t.Errorf("PVC storage must leave Status.Artifact nil; got %#v", artefact.Status.Artifact)
		}
	})
}

// TestReconcileMariaDBRestore_StartedAtPersistedContinuesInline pins the
// idempotency tweak: when StartedAt has already been persisted by an
// earlier reconcile (or a peer replica), the bootstrap branch must adopt
// it locally and continue executing the rest of the reconcile inline,
// not return early with RequeueAfter. Before the fix the function
// wasted a reconcile cycle by requeuing here even though everything
// downstream could run with the just-refetched state - the BackupJob
// path always continued inline, so the asymmetry was a small cold-path
// inefficiency surfaced in review. The test seeds an absent operator
// Backup so post-fix execution reaches the markRestoreJobFailed("reaped")
// terminal branch in the same call; pre-fix it would stop at the early
// Requeue and leave Phase unchanged.
func TestReconcileMariaDBRestore_StartedAtPersistedContinuesInline(t *testing.T) {
	apps := mariadbapp.GroupName
	pastStarted := metav1.NewTime(time.Now().Add(-1 * time.Minute))

	cozyBackup := &backupsv1alpha1.Backup{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "src-cozy-bk"},
		Spec: backupsv1alpha1.BackupSpec{
			ApplicationRef: corev1.TypedLocalObjectReference{
				Kind: "MariaDB", Name: "src", APIGroup: &apps,
			},
			DriverMetadata: map[string]string{mariadbBackupNameKey: "src-op-bk"},
		},
	}
	// API-server copy already has StartedAt persisted (and Phase=Running).
	// The in-memory copy passed into Reconcile has StartedAt=nil so it
	// must take the bootstrap branch, observe fresh.StartedAt set, and
	// continue. No operator Backup CR is seeded - post-fix the reconcile
	// reaches the "operator-side artifact has been reaped" terminal
	// failure in the same call.
	rjPersisted := &backupsv1alpha1.RestoreJob{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "rj-restart"},
		Spec: backupsv1alpha1.RestoreJobSpec{
			BackupRef: corev1.LocalObjectReference{Name: cozyBackup.Name},
			TargetApplicationRef: &corev1.TypedLocalObjectReference{
				Kind: "MariaDB", Name: "target", APIGroup: &apps,
			},
		},
		Status: backupsv1alpha1.RestoreJobStatus{
			StartedAt: &pastStarted,
			Phase:     backupsv1alpha1.RestoreJobPhaseRunning,
		},
	}
	c := newMariaDBStrategyTestClient(t, cozyBackup, rjPersisted)
	r := &RestoreJobReconciler{Client: c, Recorder: record.NewFakeRecorder(10)}

	// Refetch via the client so rjInMem inherits the ResourceVersion the
	// fake client assigned at seed time - otherwise a later
	// markRestoreJobFailed Update sees stale RV and the fake client
	// returns a 409 that has nothing to do with the behaviour under test.
	fetched := &backupsv1alpha1.RestoreJob{}
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: rjPersisted.Namespace, Name: rjPersisted.Name}, fetched); err != nil {
		t.Fatalf("seed Get: %v", err)
	}
	rjInMem := fetched.DeepCopy()
	rjInMem.Status.StartedAt = nil
	rjInMem.Status.Phase = ""

	if _, err := r.reconcileMariaDBRestore(context.Background(), rjInMem, cozyBackup); err != nil {
		t.Fatalf("reconcileMariaDBRestore: %v", err)
	}
	if rjInMem.Status.Phase != backupsv1alpha1.RestoreJobPhaseFailed {
		t.Errorf("reconcile must continue inline once StartedAt is observed persisted; expected Phase=%q (reaped-artefact terminal failure), got %q",
			backupsv1alpha1.RestoreJobPhaseFailed, rjInMem.Status.Phase)
	}
	cond := apimeta.FindStatusCondition(rjInMem.Status.Conditions, "Ready")
	if cond == nil || !strings.Contains(cond.Message, "reaped") {
		var msg string
		if cond != nil {
			msg = cond.Message
		}
		t.Errorf("expected Ready condition to carry the reaped-artefact message; got %q", msg)
	}
}

// TestReconcileMariaDBRestore_TargetMariaDBNotFoundIsTransient pins #4:
// the restore path treats a missing operator-side target MariaDB CR as
// transient (Ready=False/TargetMariaDBNotReady + requeue) instead of a
// terminal failure - mirroring the backup path. Before the fix a
// RestoreJob applied seconds before the target HelmRelease finished
// rendering would terminally fail and force the tenant to recreate it.
func TestReconcileMariaDBRestore_TargetMariaDBNotFoundIsTransient(t *testing.T) {
	apps := mariadbapp.GroupName
	now := metav1.Now()

	// Source backup the operator already created and the cozystack
	// artefact already references. Restore is gated on the operator
	// Backup CR still existing, so seed it in the fake client.
	srcOperatorBackup := &mariadbtypes.Backup{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "src-op-bk"},
	}
	cozyBackup := &backupsv1alpha1.Backup{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "src-cozy-bk"},
		Spec: backupsv1alpha1.BackupSpec{
			ApplicationRef: corev1.TypedLocalObjectReference{
				Kind: "MariaDB", Name: "src", APIGroup: &apps,
			},
			DriverMetadata: map[string]string{mariadbBackupNameKey: "src-op-bk"},
		},
	}
	rj := &backupsv1alpha1.RestoreJob{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "rj-target-missing"},
		Spec: backupsv1alpha1.RestoreJobSpec{
			BackupRef: corev1.LocalObjectReference{Name: cozyBackup.Name},
			TargetApplicationRef: &corev1.TypedLocalObjectReference{
				Kind: "MariaDB", Name: "target", APIGroup: &apps,
			},
		},
		Status: backupsv1alpha1.RestoreJobStatus{
			StartedAt: &now, // skip the bootstrap branch
		},
	}

	c := newMariaDBStrategyTestClient(t, srcOperatorBackup, cozyBackup, rj)
	r := &RestoreJobReconciler{Client: c, Recorder: record.NewFakeRecorder(10)}

	res, err := r.reconcileMariaDBRestore(context.Background(), rj, cozyBackup)
	if err != nil {
		t.Fatalf("reconcileMariaDBRestore: %v", err)
	}
	if res.RequeueAfter == 0 {
		t.Errorf("missing target MariaDB CR must produce transient requeue, got %+v", res)
	}
	if rj.Status.Phase == backupsv1alpha1.RestoreJobPhaseFailed {
		t.Errorf("missing target MariaDB CR must NOT mark RestoreJob Failed; got phase=%q", rj.Status.Phase)
	}
	cond := apimeta.FindStatusCondition(rj.Status.Conditions, "Ready")
	if cond == nil {
		t.Fatalf("expected Ready condition, got none")
	}
	if cond.Status != metav1.ConditionFalse || cond.Reason != "TargetMariaDBNotReady" {
		t.Errorf("expected Ready=False/TargetMariaDBNotReady, got %s/%s", cond.Status, cond.Reason)
	}
}

// TestReconcileMariaDBRestore_KindCheckedBeforeSrcBackupGet pins #7: the
// target Kind / APIGroup validation must run before any apiserver call
// so a malformed TargetApplicationRef fails fast with the Kind
// diagnostic, not with "operator-side artifact has been reaped" after a
// pointless srcBackup Get. The fake client deliberately does NOT carry
// the operator Backup CR; if validation got hoisted away by a refactor
// the test would observe the reaped-artefact failure instead of the
// Kind-rejection one.
func TestReconcileMariaDBRestore_KindCheckedBeforeSrcBackupGet(t *testing.T) {
	apps := mariadbapp.GroupName
	now := metav1.Now()

	cozyBackup := &backupsv1alpha1.Backup{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "src-cozy-bk"},
		Spec: backupsv1alpha1.BackupSpec{
			ApplicationRef: corev1.TypedLocalObjectReference{
				Kind: "MariaDB", Name: "src", APIGroup: &apps,
			},
			DriverMetadata: map[string]string{mariadbBackupNameKey: "src-op-bk"},
		},
	}
	rj := &backupsv1alpha1.RestoreJob{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "rj-bad-kind"},
		Spec: backupsv1alpha1.RestoreJobSpec{
			BackupRef: corev1.LocalObjectReference{Name: cozyBackup.Name},
			TargetApplicationRef: &corev1.TypedLocalObjectReference{
				Kind: "Postgres", Name: "wrong", APIGroup: &apps,
			},
		},
		Status: backupsv1alpha1.RestoreJobStatus{
			StartedAt: &now,
		},
	}

	c := newMariaDBStrategyTestClient(t, cozyBackup, rj)
	r := &RestoreJobReconciler{Client: c, Recorder: record.NewFakeRecorder(10)}

	if _, err := r.reconcileMariaDBRestore(context.Background(), rj, cozyBackup); err != nil {
		t.Fatalf("reconcileMariaDBRestore: %v", err)
	}
	if rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseFailed {
		t.Fatalf("expected RestoreJob to be Failed on bad TargetApplicationRef.Kind, got phase=%q", rj.Status.Phase)
	}
	cond := apimeta.FindStatusCondition(rj.Status.Conditions, "Ready")
	if cond == nil {
		t.Fatalf("expected Ready condition, got none")
	}
	if !strings.Contains(cond.Message, "applicationRef.kind") {
		t.Errorf("expected Kind-rejection message, got %q", cond.Message)
	}
	if strings.Contains(cond.Message, "reaped") {
		t.Errorf("validation must run before srcBackup Get; got reaped-artefact message instead: %q", cond.Message)
	}
}

// The operator reports a failed backing Job as Complete=True with reason
// JobFailed (SetCompleteWithJob in mariadb-operator 25.10.2), so the
// Complete status alone does not tell success from failure.
var mariadbCompleteOutcomeCases = []struct {
	name        string
	noCondition bool
	status      metav1.ConditionStatus
	reason      string
	message     string
	expired     bool
	failedJob   bool
	wantFailed  bool
	wantDone    bool
	wantMessage []string
	// The operator Backup of a run given up on before it completed goes.
	wantOpDeleted bool
}{
	{name: "Complete=True/JobComplete succeeds", status: metav1.ConditionTrue, reason: mariadbtypes.ConditionReasonJobComplete, message: "Success", wantDone: true},
	{name: "Complete=True/JobFailed fails with the Job's failure", status: metav1.ConditionTrue, reason: mariadbtypes.ConditionReasonJobFailed, message: "Failed", failedJob: true, wantFailed: true,
		wantMessage: []string{"tenant/op", "BackoffLimitExceeded", "Job has reached the specified backoff limit"}},
	{name: "Complete=False/JobFailed fails with the Job's failure", status: metav1.ConditionFalse, reason: mariadbtypes.ConditionReasonJobFailed, message: "Failed", failedJob: true, wantFailed: true, wantOpDeleted: true,
		wantMessage: []string{"tenant/op", "BackoffLimitExceeded", "Job has reached the specified backoff limit"}},
	{name: "Complete=True/JobFailed with its Job gone fails", status: metav1.ConditionTrue, reason: mariadbtypes.ConditionReasonJobFailed, message: "Failed", wantFailed: true,
		wantMessage: []string{"tenant/op", "Job tenant/op not found"}},
	{name: "Complete=True with an unknown reason keeps waiting", status: metav1.ConditionTrue, reason: "SomethingElse", message: "Something"},
	{name: "Complete=False/JobComplete keeps waiting", status: metav1.ConditionFalse, reason: mariadbtypes.ConditionReasonJobComplete, message: "Success"},
	{name: "Complete=False/JobRunning keeps waiting", status: metav1.ConditionFalse, reason: mariadbtypes.ConditionReasonJobRunning, message: "Running"},
	{name: "Complete=False/Failed keeps waiting", status: metav1.ConditionFalse, reason: "Failed", message: "Error creating Job"},
	{name: "no Complete condition keeps waiting", noCondition: true},
	{name: "no Complete condition past the deadline fails", noCondition: true, expired: true, wantFailed: true, wantOpDeleted: true,
		wantMessage: []string{"no Complete condition observed"}},
	{name: "Complete=True with an unknown reason past the deadline fails", status: metav1.ConditionTrue, reason: "SomethingElse", message: "Something", expired: true, wantFailed: true,
		wantMessage: []string{"Complete=True/SomethingElse"}},
	{name: "Complete=False/Failed past the deadline carries the operator's message", status: metav1.ConditionFalse, reason: "Failed", message: "Error creating Job", expired: true, wantFailed: true, wantOpDeleted: true,
		wantMessage: []string{"Complete=False/Failed: Error creating Job"}},
	{name: "Complete=False/JobRunning past the deadline fails", status: metav1.ConditionFalse, reason: mariadbtypes.ConditionReasonJobRunning, message: "Running", expired: true, wantFailed: true, wantOpDeleted: true,
		wantMessage: []string{"Complete=False/JobRunning"}},
}

func mariadbCompleteConditions(noCondition bool, status metav1.ConditionStatus, reason, message string) []metav1.Condition {
	if noCondition {
		return nil
	}
	return []metav1.Condition{{
		Type:               mariadbtypes.ConditionTypeComplete,
		Status:             status,
		Reason:             reason,
		Message:            message,
		LastTransitionTime: metav1.Now(),
	}}
}

// mariadbOutcomeStartedAt returns a StartedAt that is fresh, or older than
// both the backup and the default restore deadline.
func mariadbOutcomeStartedAt(expired bool) *metav1.Time {
	if !expired {
		now := metav1.Now()
		return &now
	}
	past := metav1.NewTime(time.Now().Add(-2 * max(mariadbDefaultBackupDeadline, mariadbDefaultRestoreDeadline)))
	return &past
}

// mariadbOutcomeObjects adds the operator's Job, named after the operator
// Backup or Restore, failed the way the Job controller fails it once the
// backoff limit is spent.
func mariadbOutcomeObjects(failedJob bool, objs ...client.Object) []client.Object {
	if !failedJob {
		return objs
	}
	return append(objs, &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "op"},
		Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{{
			Type:    batchv1.JobFailed,
			Status:  corev1.ConditionTrue,
			Reason:  batchv1.JobReasonBackoffLimitExceeded,
			Message: "Job has reached the specified backoff limit",
		}}},
	})
}

func assertMariaDBFailureMessage(t *testing.T, message string, want []string) {
	t.Helper()
	if strings.Contains(message, "logs") {
		t.Errorf("failure message must not send the reader to Job logs, which are gone with the deleted pod: %q", message)
	}
	for _, w := range want {
		if !strings.Contains(message, w) {
			t.Errorf("failure message must contain %q, got %q", w, message)
		}
	}
}

func TestReconcileMariaDBBackup_CompleteConditionOutcome(t *testing.T) {
	strategyAPIGroup := strategyv1alpha1.GroupVersion.Group
	resolved := &ResolvedBackupConfig{
		StrategyRef: corev1.TypedLocalObjectReference{
			APIGroup: &strategyAPIGroup,
			Kind:     strategyv1alpha1.MariaDBStrategyKind,
			Name:     "mdb-strategy",
		},
	}

	for _, tc := range mariadbCompleteOutcomeCases {
		t.Run(tc.name, func(t *testing.T) {
			seed := newMariaDBBackupJob("bj", "tenant")
			seed.Status.StartedAt = mariadbOutcomeStartedAt(tc.expired)
			strategy := &strategyv1alpha1.MariaDB{
				ObjectMeta: metav1.ObjectMeta{Name: "mdb-strategy"},
				Spec:       strategyv1alpha1.MariaDBSpec{Template: *newRenderedMariaDBTemplate()},
			}
			operatorMariaDB := &mariadbtypes.MariaDB{
				ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: mariadbNameForApp(seed.Spec.ApplicationRef.Name)},
			}
			operatorBackup := &mariadbtypes.Backup{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "tenant",
					Name:      "op",
					Labels: map[string]string{
						backupsv1alpha1.OwningJobNameLabel:      seed.Name,
						backupsv1alpha1.OwningJobNamespaceLabel: seed.Namespace,
					},
				},
				Status: mariadbtypes.BackupStatus{Conditions: mariadbCompleteConditions(tc.noCondition, tc.status, tc.reason, tc.message)},
			}
			c := newMariaDBStrategyTestClient(t, mariadbOutcomeObjects(tc.failedJob, seed, newMariaDBApp(seed.Spec.ApplicationRef.Name, "tenant"),
				strategy, operatorMariaDB, operatorBackup)...)
			r := &BackupJobReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(10)}

			bj := &backupsv1alpha1.BackupJob{}
			if err := c.Get(context.Background(), client.ObjectKeyFromObject(seed), bj); err != nil {
				t.Fatalf("seed Get: %v", err)
			}
			res, err := r.reconcileMariaDB(context.Background(), bj, resolved)
			if err != nil {
				t.Fatalf("reconcileMariaDB: %v", err)
			}

			stored := &backupsv1alpha1.BackupJob{}
			if err := c.Get(context.Background(), client.ObjectKeyFromObject(seed), stored); err != nil {
				t.Fatalf("persisted Get: %v", err)
			}
			artifacts := &backupsv1alpha1.BackupList{}
			if err := c.List(context.Background(), artifacts, client.InNamespace("tenant")); err != nil {
				t.Fatalf("list Backups: %v", err)
			}
			err = c.Get(context.Background(), client.ObjectKeyFromObject(operatorBackup), &mariadbtypes.Backup{})
			if err != nil && !apierrors.IsNotFound(err) {
				t.Fatalf("get operator Backup: %v", err)
			}
			if deleted := apierrors.IsNotFound(err); deleted != tc.wantOpDeleted {
				t.Errorf("operator Backup deleted = %v, want %v", deleted, tc.wantOpDeleted)
			}
			if tc.wantOpDeleted {
				assertMariaDBFailureMessage(t, stored.Status.Message, []string{"k8s.mariadb.com/Backup tenant/op is deleted"})
			}
			switch {
			case tc.wantFailed:
				if stored.Status.Phase != backupsv1alpha1.BackupJobPhaseFailed {
					t.Errorf("expected Phase=Failed, got %q", stored.Status.Phase)
				}
				assertMariaDBFailureMessage(t, stored.Status.Message, tc.wantMessage)
				if stored.Status.BackupRef != nil || len(artifacts.Items) != 0 {
					t.Errorf("a failed run must not produce a Backup: ref=%v artifacts=%d", stored.Status.BackupRef, len(artifacts.Items))
				}
			case tc.wantDone:
				if stored.Status.Phase != backupsv1alpha1.BackupJobPhaseSucceeded {
					t.Errorf("expected Phase=Succeeded, got %q (message %q)", stored.Status.Phase, stored.Status.Message)
				}
				if stored.Status.BackupRef == nil || len(artifacts.Items) != 1 {
					t.Errorf("a successful run must produce exactly one Backup: ref=%v artifacts=%d", stored.Status.BackupRef, len(artifacts.Items))
				}
			default:
				if stored.Status.Phase != backupsv1alpha1.BackupJobPhaseRunning {
					t.Errorf("expected Phase=Running, got %q", stored.Status.Phase)
				}
				if res.RequeueAfter == 0 {
					t.Errorf("expected a requeue while the run is in progress, got %+v", res)
				}
				if len(artifacts.Items) != 0 {
					t.Errorf("an unfinished run must not produce a Backup, got %d", len(artifacts.Items))
				}
			}
		})
	}
}

func TestMariaDBJobFailedMessage_JobUnreadable(t *testing.T) {
	cond := &metav1.Condition{Type: mariadbtypes.ConditionTypeComplete, Status: metav1.ConditionTrue, Reason: mariadbtypes.ConditionReasonJobFailed}
	readErr := apierrors.NewForbidden(batchv1.Resource("jobs"), "op", errors.New("rbac"))
	c := interceptor.NewClient(newMariaDBStrategyTestClient(t).(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*batchv1.Job); ok {
				return readErr
			}
			return cl.Get(ctx, key, obj, opts...)
		},
	})

	got := mariadbJobFailedMessage(context.Background(), c, "Backup", "tenant", "op", cond)
	for _, want := range []string{"k8s.mariadb.com/Backup tenant/op failed (Complete=True/JobFailed)", "reading Job tenant/op", readErr.Error()} {
		if !strings.Contains(got, want) {
			t.Errorf("message must contain %q, got %q", want, got)
		}
	}
}

func TestMariaDBJobFailedMessage_JobWithoutFailedCondition(t *testing.T) {
	cond := &metav1.Condition{Type: mariadbtypes.ConditionTypeComplete, Status: metav1.ConditionTrue, Reason: mariadbtypes.ConditionReasonJobFailed}
	c := newMariaDBStrategyTestClient(t, &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "op"},
		Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{
			{Type: batchv1.JobFailureTarget, Status: corev1.ConditionTrue, Reason: batchv1.JobReasonPodFailurePolicy},
			{Type: batchv1.JobFailed, Status: corev1.ConditionFalse, Reason: batchv1.JobReasonBackoffLimitExceeded},
		}},
	})

	got := mariadbJobFailedMessage(context.Background(), c, "Restore", "tenant", "op", cond)
	if !strings.Contains(got, "Job tenant/op reports no Failed condition") ||
		strings.Contains(got, batchv1.JobReasonBackoffLimitExceeded) || strings.Contains(got, batchv1.JobReasonPodFailurePolicy) {
		t.Errorf("a Failed condition that is not True must not be reported as the cause, got %q", got)
	}
}

func TestMariaDBCompleteDetail(t *testing.T) {
	for _, tc := range []struct {
		cond *metav1.Condition
		want string
	}{
		{nil, "no Complete condition observed"},
		{&metav1.Condition{Status: metav1.ConditionFalse, Reason: "Failed", Message: "Backup not complete"}, "Complete=False/Failed: Backup not complete"},
		{&metav1.Condition{Status: metav1.ConditionFalse, Reason: "Failed"}, "Complete=False/Failed"},
	} {
		if got := mariadbCompleteDetail(tc.cond); got != tc.want {
			t.Errorf("mariadbCompleteDetail(%+v) = %q, want %q", tc.cond, got, tc.want)
		}
	}
}

func TestReconcileMariaDBRestore_CompleteConditionOutcome(t *testing.T) {
	apps := mariadbapp.GroupName

	for _, tc := range mariadbCompleteOutcomeCases {
		t.Run(tc.name, func(t *testing.T) {
			cozyBackup := &backupsv1alpha1.Backup{
				ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "src-cozy-bk"},
				Spec: backupsv1alpha1.BackupSpec{
					ApplicationRef: corev1.TypedLocalObjectReference{Kind: "MariaDB", Name: "src", APIGroup: &apps},
					DriverMetadata: map[string]string{mariadbBackupNameKey: "src-op-bk"},
				},
			}
			seed := &backupsv1alpha1.RestoreJob{
				ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "rj", UID: "uid-rj"},
				Spec: backupsv1alpha1.RestoreJobSpec{
					BackupRef:            corev1.LocalObjectReference{Name: cozyBackup.Name},
					TargetApplicationRef: &corev1.TypedLocalObjectReference{Kind: "MariaDB", Name: "target", APIGroup: &apps},
				},
				Status: backupsv1alpha1.RestoreJobStatus{StartedAt: mariadbOutcomeStartedAt(tc.expired), Phase: backupsv1alpha1.RestoreJobPhaseRunning},
			}
			operatorRestore := &mariadbtypes.Restore{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "tenant",
					Name:      "op",
					Labels: map[string]string{
						backupsv1alpha1.OwningJobNameLabel:      seed.Name,
						backupsv1alpha1.OwningJobNamespaceLabel: seed.Namespace,
					},
					Annotations: map[string]string{psmdbRestoreJobUIDAnnotation: string(seed.UID)},
				},
				Status: mariadbtypes.RestoreStatus{Conditions: mariadbCompleteConditions(tc.noCondition, tc.status, tc.reason, tc.message)},
			}
			c := newMariaDBStrategyTestClient(t, mariadbOutcomeObjects(tc.failedJob, cozyBackup, seed, operatorRestore,
				&mariadbtypes.Backup{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "src-op-bk"}},
				&mariadbtypes.MariaDB{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: mariadbNameForApp("target")}})...)
			r := &RestoreJobReconciler{Client: c, Recorder: record.NewFakeRecorder(10)}

			rj := &backupsv1alpha1.RestoreJob{}
			if err := c.Get(context.Background(), client.ObjectKeyFromObject(seed), rj); err != nil {
				t.Fatalf("seed Get: %v", err)
			}
			res, err := r.reconcileMariaDBRestore(context.Background(), rj, cozyBackup)
			if err != nil {
				t.Fatalf("reconcileMariaDBRestore: %v", err)
			}

			stored := &backupsv1alpha1.RestoreJob{}
			if err := c.Get(context.Background(), client.ObjectKeyFromObject(seed), stored); err != nil {
				t.Fatalf("persisted Get: %v", err)
			}
			switch {
			case tc.wantFailed:
				if stored.Status.Phase != backupsv1alpha1.RestoreJobPhaseFailed {
					t.Errorf("expected Phase=Failed, got %q", stored.Status.Phase)
				}
				assertMariaDBFailureMessage(t, stored.Status.Message, tc.wantMessage)
			case tc.wantDone:
				if stored.Status.Phase != backupsv1alpha1.RestoreJobPhaseSucceeded {
					t.Errorf("expected Phase=Succeeded, got %q (message %q)", stored.Status.Phase, stored.Status.Message)
				}
			default:
				if stored.Status.Phase != backupsv1alpha1.RestoreJobPhaseRunning {
					t.Errorf("expected Phase=Running, got %q", stored.Status.Phase)
				}
				if res.RequeueAfter == 0 {
					t.Errorf("expected a requeue while the run is in progress, got %+v", res)
				}
			}
		})
	}
}

// A RestoreJob created again under a used name must restore, whatever the
// operator Restore of the earlier one says.
func TestReconcileMariaDBRestore_RestoreOfEarlierRun(t *testing.T) {
	apps := mariadbapp.GroupName
	created := metav1.NewTime(time.Now().Add(-time.Minute).Truncate(time.Second))
	complete := []metav1.Condition{{Type: mariadbtypes.ConditionTypeComplete, Status: metav1.ConditionTrue, Reason: mariadbtypes.ConditionReasonJobComplete}}
	failed := []metav1.Condition{{Type: mariadbtypes.ConditionTypeComplete, Status: metav1.ConditionFalse, Reason: mariadbtypes.ConditionReasonJobFailed}}

	for _, tc := range []struct {
		name       string
		uid        string
		age        time.Duration
		target     string
		targetNS   string
		conditions []metav1.Condition
		wantPhase  backupsv1alpha1.RestoreJobPhase
		wantNew    bool
		wantReason string
	}{
		{name: "completed, stamped", uid: "first", age: time.Hour, conditions: complete, wantPhase: backupsv1alpha1.RestoreJobPhaseRunning, wantNew: true},
		{name: "completed, not stamped", age: time.Hour, conditions: complete, wantPhase: backupsv1alpha1.RestoreJobPhaseRunning, wantNew: true},
		{name: "failed", uid: "first", age: time.Hour, conditions: failed, wantPhase: backupsv1alpha1.RestoreJobPhaseRunning, wantNew: true},
		{name: "still running", uid: "first", age: time.Hour, wantPhase: backupsv1alpha1.RestoreJobPhaseFailed, wantReason: ConditionReasonConcurrentRestore},
		{name: "still running into another database", uid: "first", age: time.Hour, target: "gone", wantPhase: backupsv1alpha1.RestoreJobPhaseRunning, wantNew: true},
		{name: "still running into a namesake elsewhere", uid: "first", age: time.Hour, targetNS: "other", wantPhase: backupsv1alpha1.RestoreJobPhaseRunning, wantNew: true},
		// Started by an older controller, usually within the second of the RestoreJob.
		{name: "own, not stamped, completed", conditions: complete, wantPhase: backupsv1alpha1.RestoreJobPhaseSucceeded},
		{name: "own, not stamped, still running", wantPhase: backupsv1alpha1.RestoreJobPhaseRunning},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cozyBackup := &backupsv1alpha1.Backup{
				ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "src-cozy-bk"},
				Spec: backupsv1alpha1.BackupSpec{
					ApplicationRef: corev1.TypedLocalObjectReference{Kind: "MariaDB", Name: "src", APIGroup: &apps},
					DriverMetadata: map[string]string{mariadbBackupNameKey: "src-op-bk"},
				},
			}
			seed := &backupsv1alpha1.RestoreJob{
				ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "rj", UID: "second", CreationTimestamp: created},
				Spec:       backupsv1alpha1.RestoreJobSpec{BackupRef: corev1.LocalObjectReference{Name: cozyBackup.Name}},
				Status:     backupsv1alpha1.RestoreJobStatus{StartedAt: mariadbOutcomeStartedAt(false), Phase: backupsv1alpha1.RestoreJobPhaseRunning},
			}
			into := tc.target
			if into == "" {
				into = "src"
			}
			earlier := &mariadbtypes.Restore{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "tenant", Name: "op", CreationTimestamp: metav1.NewTime(created.Add(-tc.age)),
					Labels: map[string]string{backupsv1alpha1.OwningJobNameLabel: "rj", backupsv1alpha1.OwningJobNamespaceLabel: "tenant"},
				},
				Spec:   mariadbtypes.RestoreSpec{MariaDBRef: mariadbtypes.MariaDBObjectRef{Name: mariadbNameForApp(into), Namespace: tc.targetNS}},
				Status: mariadbtypes.RestoreStatus{Conditions: tc.conditions},
			}
			if tc.uid != "" {
				earlier.Annotations = map[string]string{psmdbRestoreJobUIDAnnotation: tc.uid}
			}
			c := newMariaDBStrategyTestClient(t, cozyBackup, seed, earlier,
				&mariadbtypes.Backup{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "src-op-bk"}},
				&mariadbtypes.MariaDB{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: mariadbNameForApp("src")}})
			r := &RestoreJobReconciler{Client: c, Recorder: record.NewFakeRecorder(10)}
			rj := &backupsv1alpha1.RestoreJob{}
			if err := c.Get(context.Background(), client.ObjectKeyFromObject(seed), rj); err != nil {
				t.Fatal(err)
			}
			if _, err := r.reconcileMariaDBRestore(context.Background(), rj, cozyBackup); err != nil {
				t.Fatal(err)
			}
			stored := &backupsv1alpha1.RestoreJob{}
			if err := c.Get(context.Background(), client.ObjectKeyFromObject(seed), stored); err != nil {
				t.Fatal(err)
			}
			if stored.Status.Phase != tc.wantPhase {
				t.Errorf("phase %q (%s), want %q", stored.Status.Phase, stored.Status.Message, tc.wantPhase)
			}
			list := &mariadbtypes.RestoreList{}
			if err := c.List(context.Background(), list); err != nil {
				t.Fatal(err)
			}
			fresh := 0
			for i := range list.Items {
				if list.Items[i].Annotations[psmdbRestoreJobUIDAnnotation] == "second" {
					fresh++
				}
			}
			if (fresh == 1) != tc.wantNew {
				t.Errorf("%d Restores of this run, want new: %v; status %+v", fresh, tc.wantNew, stored.Status)
			}
			if tc.wantReason != "" {
				if cond := apimeta.FindStatusCondition(stored.Status.Conditions, "Ready"); cond == nil || cond.Reason != tc.wantReason {
					t.Errorf("Ready %+v, want reason %s", cond, tc.wantReason)
				}
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Test helpers
// ---------------------------------------------------------------------------

// newMariaDBStrategyTestClient returns a fake client.Client wired up with
// the schemes the MariaDB-strategy reconciler needs.
func newMariaDBStrategyTestClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	s := runtime.NewScheme()
	_ = scheme.AddToScheme(s)
	_ = backupsv1alpha1.AddToScheme(s)
	_ = strategyv1alpha1.AddToScheme(s)
	_ = mariadbtypes.AddToScheme(s)
	_ = mariadbapp.AddToScheme(s)
	return clientfake.NewClientBuilder().
		WithScheme(s).
		WithObjects(objs...).
		WithStatusSubresource(&backupsv1alpha1.BackupJob{}, &backupsv1alpha1.RestoreJob{}, &backupsv1alpha1.Backup{}).
		Build()
}

// newMariaDBApp builds a typed apps.cozystack.io MariaDB CR for tests.
func newMariaDBApp(name, namespace string) *mariadbapp.MariaDB {
	return &mariadbapp.MariaDB{
		TypeMeta: metav1.TypeMeta{
			APIVersion: mariadbapp.GroupVersion.String(),
			Kind:       mariadbapp.Kind,
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
	}
}

func newMariaDBBackupJob(name, namespace string) *backupsv1alpha1.BackupJob {
	apps := mariadbapp.GroupName
	return &backupsv1alpha1.BackupJob{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: backupsv1alpha1.BackupJobSpec{
			ApplicationRef: corev1.TypedLocalObjectReference{
				Kind: "MariaDB", Name: "mariadb-src", APIGroup: &apps,
			},
		},
	}
}

func newMariaDBRestoreJob(name, namespace string) *backupsv1alpha1.RestoreJob {
	return &backupsv1alpha1.RestoreJob{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, UID: types.UID("uid-" + name)},
		Spec: backupsv1alpha1.RestoreJobSpec{
			BackupRef: corev1.LocalObjectReference{Name: "src-backup"},
		},
	}
}

func newRenderedMariaDBTemplate() *strategyv1alpha1.MariaDBTemplate {
	return &strategyv1alpha1.MariaDBTemplate{
		Storage: strategyv1alpha1.MariaDBStorageTemplate{
			S3: &strategyv1alpha1.MariaDBS3Template{
				Bucket:   "bkt",
				Endpoint: "s3.example:9000",
				AccessKeyIDSecretKeyRef: strategyv1alpha1.MariaDBSecretKeySelector{
					Name: "creds", Key: "AWS_ACCESS_KEY_ID",
				},
				SecretAccessKeySecretKeyRef: strategyv1alpha1.MariaDBSecretKeySelector{
					Name: "creds", Key: "AWS_SECRET_ACCESS_KEY",
				},
			},
		},
		Compression: "gzip",
	}
}

// pastDeadlineFixture is a Running BackupJob past its deadline whose
// operator Backup "op" carries the given Complete conditions.
func pastDeadlineFixture(conditions []metav1.Condition) (*backupsv1alpha1.BackupJob, *mariadbtypes.Backup, []client.Object, *ResolvedBackupConfig) {
	group := strategyv1alpha1.GroupVersion.Group
	resolved := &ResolvedBackupConfig{StrategyRef: corev1.TypedLocalObjectReference{
		APIGroup: &group, Kind: strategyv1alpha1.MariaDBStrategyKind, Name: "mdb-strategy",
	}}
	seed := newMariaDBBackupJob("bj", "tenant")
	seed.Status.StartedAt = mariadbOutcomeStartedAt(true)
	seed.Status.Phase = backupsv1alpha1.BackupJobPhaseRunning
	op := &mariadbtypes.Backup{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "op", Labels: map[string]string{
			backupsv1alpha1.OwningJobNameLabel:      seed.Name,
			backupsv1alpha1.OwningJobNamespaceLabel: seed.Namespace,
		}},
		Status: mariadbtypes.BackupStatus{Conditions: conditions},
	}
	objs := []client.Object{
		seed,
		newMariaDBApp(seed.Spec.ApplicationRef.Name, "tenant"),
		&strategyv1alpha1.MariaDB{ObjectMeta: metav1.ObjectMeta{Name: "mdb-strategy"}, Spec: strategyv1alpha1.MariaDBSpec{Template: *newRenderedMariaDBTemplate()}},
		&mariadbtypes.MariaDB{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: mariadbNameForApp(seed.Spec.ApplicationRef.Name)}},
	}
	return seed, op, objs, resolved
}

func reconcileStoredMariaDBJob(t *testing.T, r *BackupJobReconciler, seed *backupsv1alpha1.BackupJob, resolved *ResolvedBackupConfig) (ctrl.Result, error) {
	t.Helper()
	bj := &backupsv1alpha1.BackupJob{}
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(seed), bj); err != nil {
		t.Fatalf("get BackupJob: %v", err)
	}
	return r.reconcileMariaDB(context.Background(), bj, resolved)
}

// A pass that deleted the run and then failed to persist Failed must not
// start another run on its retry.
func TestReconcileMariaDBBackup_RetryAfterTheDeadlineStartsNoNewRun(t *testing.T) {
	seed, op, objs, resolved := pastDeadlineFixture(nil)
	base := newMariaDBStrategyTestClient(t, append(objs, op)...)
	statusFailed, creates := false, 0
	c := interceptor.NewClient(base.(client.WithWatch), interceptor.Funcs{
		Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*mariadbtypes.Backup); ok {
				creates++
			}
			return cl.Create(ctx, obj, opts...)
		},
		SubResourceUpdate: func(ctx context.Context, cl client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if !statusFailed {
				statusFailed = true
				return apierrors.NewConflict(backupsv1alpha1.GroupVersion.WithResource("backupjobs").GroupResource(), seed.Name, errors.New("stale"))
			}
			return cl.SubResource(sub).Update(ctx, obj, opts...)
		},
	})
	r := &BackupJobReconciler{Client: c, Scheme: base.Scheme(), Recorder: record.NewFakeRecorder(10)}

	if _, err := reconcileStoredMariaDBJob(t, r, seed, resolved); err == nil {
		t.Fatal("first pass: want the injected status conflict")
	}
	if _, err := reconcileStoredMariaDBJob(t, r, seed, resolved); err != nil {
		t.Fatalf("second pass: %v", err)
	}
	if creates != 0 {
		t.Errorf("created %d operator Backups, want none past the deadline", creates)
	}
	stored := &backupsv1alpha1.BackupJob{}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(seed), stored); err != nil {
		t.Fatal(err)
	}
	if stored.Status.Phase != backupsv1alpha1.BackupJobPhaseFailed {
		t.Errorf("phase = %q, want Failed", stored.Status.Phase)
	}
}

// The cache can trail a Complete the operator has just written; a run that
// completed is handed to the success path, not deleted.
func TestReconcileMariaDBBackup_DeadlineReadsTheRunPastTheCache(t *testing.T) {
	seed, op, objs, resolved := pastDeadlineFixture(nil)
	cached := newMariaDBStrategyTestClient(t, append(objs, op)...)
	done := op.DeepCopy()
	done.Status.Conditions = []metav1.Condition{mariadbBackupSucceeded(metav1.Now())}
	live := newMariaDBStrategyTestClient(t, append(objs, done)...)
	r := &BackupJobReconciler{Client: cached, APIReader: live, Scheme: cached.Scheme(), Recorder: record.NewFakeRecorder(10)}

	if _, err := reconcileStoredMariaDBJob(t, r, seed, resolved); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if err := cached.Get(context.Background(), client.ObjectKeyFromObject(op), &mariadbtypes.Backup{}); err != nil {
		t.Errorf("operator Backup: %v, want it kept", err)
	}
	stored := &backupsv1alpha1.BackupJob{}
	if err := cached.Get(context.Background(), client.ObjectKeyFromObject(seed), stored); err != nil {
		t.Fatal(err)
	}
	if stored.Status.Phase == backupsv1alpha1.BackupJobPhaseFailed {
		t.Errorf("phase = Failed (%q), want the completed run taken", stored.Status.Message)
	}
}

func TestReconcileMariaDBBackup_RefusedDeadlineDeleteIsSurfaced(t *testing.T) {
	seed, op, objs, resolved := pastDeadlineFixture(nil)
	base := newMariaDBStrategyTestClient(t, append(objs, op)...)
	c := interceptor.NewClient(base.(client.WithWatch), interceptor.Funcs{
		Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if _, ok := obj.(*mariadbtypes.Backup); ok {
				return apierrors.NewForbidden(mariadbtypes.GroupVersion.WithResource("backups").GroupResource(), obj.GetName(), errors.New("denied by policy"))
			}
			return cl.Delete(ctx, obj, opts...)
		},
	})
	r := &BackupJobReconciler{Client: c, Scheme: base.Scheme(), Recorder: record.NewFakeRecorder(10)}

	if _, err := reconcileStoredMariaDBJob(t, r, seed, resolved); err == nil {
		t.Fatal("want the refused delete returned for a retry")
	}
	stored := &backupsv1alpha1.BackupJob{}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(seed), stored); err != nil {
		t.Fatal(err)
	}
	if stored.Status.Phase == backupsv1alpha1.BackupJobPhaseFailed {
		t.Error("phase = Failed, want the BackupJob kept until its run is deleted")
	}
	ready := apimeta.FindStatusCondition(stored.Status.Conditions, "Ready")
	if ready == nil || ready.Reason != "OperatorBackupDeleteFailed" || !strings.Contains(ready.Message, "denied by policy") {
		t.Errorf("Ready = %+v, want False/OperatorBackupDeleteFailed naming the cause", ready)
	}
}

// A run created just before the deadline can be missing from the cache;
// the BackupJob must not be failed as if it had none.
func TestReconcileMariaDBBackup_DeadlineFindsARunTheCacheMissed(t *testing.T) {
	seed, op, objs, resolved := pastDeadlineFixture([]metav1.Condition{{
		Type: mariadbtypes.ConditionTypeComplete, Status: metav1.ConditionFalse,
		Reason: mariadbtypes.ConditionReasonJobRunning, LastTransitionTime: metav1.Now(),
	}})
	base := newMariaDBStrategyTestClient(t, objs...)
	creates := 0
	cached := interceptor.NewClient(base.(client.WithWatch), interceptor.Funcs{
		Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*mariadbtypes.Backup); ok {
				creates++
			}
			return cl.Create(ctx, obj, opts...)
		},
	})
	live := newMariaDBStrategyTestClient(t, append(objs, op)...)
	r := &BackupJobReconciler{Client: cached, APIReader: live, Scheme: base.Scheme(), Recorder: record.NewFakeRecorder(10)}

	if _, err := reconcileStoredMariaDBJob(t, r, seed, resolved); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if creates != 0 {
		t.Errorf("created %d operator Backups past the deadline, want none", creates)
	}
	stored := &backupsv1alpha1.BackupJob{}
	if err := cached.Get(context.Background(), client.ObjectKeyFromObject(seed), stored); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stored.Status.Message, "is left") {
		t.Errorf("message = %q, want the BackupJob not failed for want of a run", stored.Status.Message)
	}
}

// A run that completes between the read and the delete makes the delete
// conflict on its preconditions; the next pass hands it to the success path.
func TestReconcileMariaDBBackup_DeadlineDeleteIsConditionalOnTheRunRead(t *testing.T) {
	seed, op, objs, resolved := pastDeadlineFixture(nil)
	base := newMariaDBStrategyTestClient(t, append(objs, op)...)
	var preconditions *metav1.Preconditions
	c := interceptor.NewClient(base.(client.WithWatch), interceptor.Funcs{
		Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if _, ok := obj.(*mariadbtypes.Backup); ok {
				do := &client.DeleteOptions{}
				do.ApplyOptions(opts)
				preconditions = do.Preconditions
				return apierrors.NewConflict(mariadbtypes.GroupVersion.WithResource("backups").GroupResource(), obj.GetName(), errors.New("precondition failed"))
			}
			return cl.Delete(ctx, obj, opts...)
		},
	})
	r := &BackupJobReconciler{Client: c, Scheme: base.Scheme(), Recorder: record.NewFakeRecorder(10)}

	res, err := reconcileStoredMariaDBJob(t, r, seed, resolved)
	if err != nil || res.RequeueAfter == 0 {
		t.Fatalf("got res=%+v err=%v, want a requeue", res, err)
	}
	if preconditions == nil || preconditions.UID == nil || preconditions.ResourceVersion == nil {
		t.Errorf("preconditions = %+v, want the UID and resourceVersion that were read", preconditions)
	}
	stored := &backupsv1alpha1.BackupJob{}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(seed), stored); err != nil {
		t.Fatal(err)
	}
	if stored.Status.Phase == backupsv1alpha1.BackupJobPhaseFailed {
		t.Error("phase = Failed, want the run re-read on the next pass")
	}
}

// Every way a started BackupJob fails deletes a run that has not completed,
// not only the deadline: mariadb-operator leaves the run of a MariaDB that
// went away at Complete=False for good.
func TestReconcileMariaDBBackup_FailingAStartedJobDeletesItsUnfinishedRun(t *testing.T) {
	running := []metav1.Condition{{
		Type: mariadbtypes.ConditionTypeComplete, Status: metav1.ConditionFalse,
		Reason: "Failed", Message: "MariaDB not found", LastTransitionTime: metav1.Now(),
	}}
	cases := []struct {
		name         string
		conditions   []metav1.Condition
		dropApp      bool
		dropMariaDB  bool
		dropStrategy bool
		expired      bool
		wantMessage  string
		wantDeleted  bool
	}{
		{name: "application deleted mid-run", conditions: running, dropApp: true, wantMessage: "MariaDB application not found", wantDeleted: true},
		{name: "application deleted after the run completed", conditions: []metav1.Condition{mariadbBackupSucceeded(metav1.Now())}, dropApp: true,
			wantMessage: "MariaDB application not found"},
		{name: "MariaDB gone past the deadline", conditions: running, dropMariaDB: true, expired: true, wantMessage: "never reached existence", wantDeleted: true},
		{name: "strategy gone past the deadline", conditions: running, dropStrategy: true, expired: true, wantMessage: "was not provisioned", wantDeleted: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			seed, op, objs, resolved := pastDeadlineFixture(tc.conditions)
			seed.Status.StartedAt = mariadbOutcomeStartedAt(tc.expired)
			var kept []client.Object
			for _, obj := range objs {
				switch obj.(type) {
				case *mariadbapp.MariaDB:
					if tc.dropApp {
						continue
					}
				case *mariadbtypes.MariaDB:
					if tc.dropMariaDB {
						continue
					}
				case *strategyv1alpha1.MariaDB:
					if tc.dropStrategy {
						continue
					}
				}
				kept = append(kept, obj)
			}
			c := newMariaDBStrategyTestClient(t, append(kept, op)...)
			r := &BackupJobReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(10)}

			if _, err := reconcileStoredMariaDBJob(t, r, seed, resolved); err != nil {
				t.Fatalf("reconcile: %v", err)
			}
			stored := &backupsv1alpha1.BackupJob{}
			if err := c.Get(context.Background(), client.ObjectKeyFromObject(seed), stored); err != nil {
				t.Fatal(err)
			}
			if stored.Status.Phase != backupsv1alpha1.BackupJobPhaseFailed || !strings.Contains(stored.Status.Message, tc.wantMessage) {
				t.Errorf("phase=%q message=%q, want Failed with %q", stored.Status.Phase, stored.Status.Message, tc.wantMessage)
			}
			err := c.Get(context.Background(), client.ObjectKeyFromObject(op), &mariadbtypes.Backup{})
			if err != nil && !apierrors.IsNotFound(err) {
				t.Fatal(err)
			}
			if deleted := apierrors.IsNotFound(err); deleted != tc.wantDeleted {
				t.Errorf("operator Backup deleted = %v, want %v", deleted, tc.wantDeleted)
			}
		})
	}
}

// The deadline can pass between listing the run and giving up on it, by
// when the operator may have finished it; the cache can trail that.
func TestGiveUpOnMariaDBBackup_HandsAFinishedRunBack(t *testing.T) {
	for _, reason := range []string{mariadbtypes.ConditionReasonJobComplete, mariadbtypes.ConditionReasonJobFailed} {
		t.Run(reason, func(t *testing.T) {
			seed, op, objs, _ := pastDeadlineFixture(nil)
			cached := newMariaDBStrategyTestClient(t, append(objs, op)...)
			finished := op.DeepCopy()
			finished.Status.Conditions = []metav1.Condition{{
				Type: mariadbtypes.ConditionTypeComplete, Status: metav1.ConditionTrue, Reason: reason, LastTransitionTime: metav1.Now(),
			}}
			live := newMariaDBStrategyTestClient(t, append(objs, finished)...)
			r := &BackupJobReconciler{Client: cached, APIReader: live, Scheme: cached.Scheme(), Recorder: record.NewFakeRecorder(10)}

			bj := &backupsv1alpha1.BackupJob{}
			if err := cached.Get(context.Background(), client.ObjectKeyFromObject(seed), bj); err != nil {
				t.Fatal(err)
			}
			res, err := r.giveUpOnMariaDBBackup(context.Background(), bj, op)
			if err != nil || res.RequeueAfter == 0 {
				t.Fatalf("got res=%+v err=%v, want a requeue", res, err)
			}
			if err := live.Get(context.Background(), client.ObjectKeyFromObject(op), &mariadbtypes.Backup{}); err != nil {
				t.Errorf("operator Backup: %v, want it kept", err)
			}
			stored := &backupsv1alpha1.BackupJob{}
			if err := cached.Get(context.Background(), client.ObjectKeyFromObject(seed), stored); err != nil {
				t.Fatal(err)
			}
			if stored.Status.Phase == backupsv1alpha1.BackupJobPhaseFailed {
				t.Error("phase = Failed, want the finished run handed back")
			}
		})
	}
}

// Deleting a stuck run takes its pod with it, so what held the pod up is
// kept on the BackupJob.
func TestReconcileMariaDBBackup_DeadlineKeepsWhyTheRunWasStuck(t *testing.T) {
	cases := map[string]struct {
		status corev1.PodStatus
		want   string
	}{
		"unschedulable": {
			status: corev1.PodStatus{Conditions: []corev1.PodCondition{{
				Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: "Unschedulable", Message: "0/3 nodes are available",
			}}},
			want: "pod op-abc not scheduled: Unschedulable: 0/3 nodes are available",
		},
		"image not pulled": {
			status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
				Name: "mariadb", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff", Message: "back-off pulling image"}},
			}}},
			want: "pod op-abc container mariadb waiting: ImagePullBackOff",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			seed, op, objs, resolved := pastDeadlineFixture(nil)
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "op-abc", Labels: map[string]string{"job-name": op.Name}},
				Status:     tc.status,
			}
			c := newMariaDBStrategyTestClient(t, append(objs, op, pod)...)
			r := &BackupJobReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(10)}

			if _, err := reconcileStoredMariaDBJob(t, r, seed, resolved); err != nil {
				t.Fatalf("reconcile: %v", err)
			}
			stored := &backupsv1alpha1.BackupJob{}
			if err := c.Get(context.Background(), client.ObjectKeyFromObject(seed), stored); err != nil {
				t.Fatal(err)
			}
			if stored.Status.Phase != backupsv1alpha1.BackupJobPhaseFailed || !strings.Contains(stored.Status.Message, tc.want) {
				t.Errorf("phase=%q message=%q, want Failed naming %q", stored.Status.Phase, stored.Status.Message, tc.want)
			}
		})
	}
}

// A Running job has created its run: a retry after the run was deleted and
// Failed was not persisted fails the job instead of starting another, even
// with the deadline not reached and a cache that no longer shows the run.
func TestReconcileMariaDBBackup_RunningJobNeverStartsASecondRun(t *testing.T) {
	seed, op, objs, resolved := pastDeadlineFixture([]metav1.Condition{{
		Type: mariadbtypes.ConditionTypeComplete, Status: metav1.ConditionFalse,
		Reason: mariadbtypes.ConditionReasonJobFailed, Message: "Failed", LastTransitionTime: metav1.Now(),
	}})
	seed.Status.StartedAt = mariadbOutcomeStartedAt(false)
	live := newMariaDBStrategyTestClient(t, append(objs, op)...)
	statusFailed, creates := false, 0
	cached := interceptor.NewClient(live.(client.WithWatch), interceptor.Funcs{
		List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*mariadbtypes.BackupList); ok {
				return nil
			}
			return cl.List(ctx, list, opts...)
		},
		Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*mariadbtypes.Backup); ok {
				creates++
			}
			return cl.Create(ctx, obj, opts...)
		},
		SubResourceUpdate: func(ctx context.Context, cl client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if !statusFailed {
				statusFailed = true
				return apierrors.NewConflict(backupsv1alpha1.GroupVersion.WithResource("backupjobs").GroupResource(), seed.Name, errors.New("stale"))
			}
			return cl.SubResource(sub).Update(ctx, obj, opts...)
		},
	})
	r := &BackupJobReconciler{Client: cached, APIReader: live, Scheme: live.Scheme(), Recorder: record.NewFakeRecorder(10)}

	if _, err := reconcileStoredMariaDBJob(t, r, seed, resolved); err == nil {
		t.Fatal("first pass: want the injected status conflict")
	}
	if _, err := reconcileStoredMariaDBJob(t, r, seed, resolved); err != nil {
		t.Fatalf("second pass: %v", err)
	}
	if creates != 0 {
		t.Errorf("created %d operator Backups, want none", creates)
	}
	stored := &backupsv1alpha1.BackupJob{}
	if err := live.Get(context.Background(), client.ObjectKeyFromObject(seed), stored); err != nil {
		t.Fatal(err)
	}
	if stored.Status.Phase != backupsv1alpha1.BackupJobPhaseFailed {
		t.Errorf("phase = %q, want Failed", stored.Status.Phase)
	}
}

// The Backup made of a completed run names the storage the run wrote to,
// not the strategy as rendered now.
func TestReconcileMariaDBBackup_BackupRecordsTheRunsStorage(t *testing.T) {
	seed, op, objs, resolved := pastDeadlineFixture([]metav1.Condition{mariadbBackupSucceeded(metav1.Now())})
	seed.Status.StartedAt = mariadbOutcomeStartedAt(false)
	atStart := newRenderedMariaDBTemplate()
	atStart.Storage.S3.Bucket = "run-bucket"
	atStart.Storage.S3.Prefix = "run/prefix"
	storage, err := buildMariaDBBackupStorage(atStart.Storage)
	if err != nil {
		t.Fatal(err)
	}
	op.Spec.Storage = storage
	c := newMariaDBStrategyTestClient(t, append(objs, op)...)
	r := &BackupJobReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(10)}

	if _, err := reconcileStoredMariaDBJob(t, r, seed, resolved); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	backup := &backupsv1alpha1.Backup{}
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: seed.Namespace, Name: seed.Name}, backup); err != nil {
		t.Fatalf("get Backup: %v", err)
	}
	if uri := backup.Spec.DriverMetadata[mariadbStorageURIKey]; !strings.HasPrefix(uri, "s3://run-bucket/run/prefix/") {
		t.Errorf("storage URI = %q, want the run's bucket and prefix", uri)
	}
	recorded, err := mariadbSnapshotStorage(backup)
	if err != nil {
		t.Fatal(err)
	}
	if recorded.S3 == nil || recorded.S3.Bucket != "run-bucket" || recorded.S3.Prefix != "run/prefix" {
		t.Errorf("snapshot storage = %+v, want the run's", recorded.S3)
	}
}

// A pass that created the run and then failed to persist Running retries
// with no phase; a cache that has not seen the run yet must not make it
// create a second.
func TestReconcileMariaDBBackup_RetryBeforeRunningStartsNoSecondRun(t *testing.T) {
	seed, _, objs, resolved := pastDeadlineFixture(nil)
	seed.Status.StartedAt = mariadbOutcomeStartedAt(false)
	seed.Status.Phase = ""
	live := newMariaDBStrategyTestClient(t, objs...)
	statusFailed, creates := false, 0
	cached := interceptor.NewClient(live.(client.WithWatch), interceptor.Funcs{
		List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*mariadbtypes.BackupList); ok {
				return nil
			}
			return cl.List(ctx, list, opts...)
		},
		Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*mariadbtypes.Backup); ok {
				creates++
			}
			return cl.Create(ctx, obj, opts...)
		},
		SubResourceUpdate: func(ctx context.Context, cl client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if !statusFailed {
				statusFailed = true
				return apierrors.NewConflict(backupsv1alpha1.GroupVersion.WithResource("backupjobs").GroupResource(), seed.Name, errors.New("stale"))
			}
			return cl.SubResource(sub).Update(ctx, obj, opts...)
		},
	})
	r := &BackupJobReconciler{Client: cached, APIReader: live, Scheme: live.Scheme(), Recorder: record.NewFakeRecorder(10)}

	if _, err := reconcileStoredMariaDBJob(t, r, seed, resolved); err == nil {
		t.Fatal("first pass: want the injected status conflict")
	}
	if _, err := reconcileStoredMariaDBJob(t, r, seed, resolved); err != nil {
		t.Fatalf("second pass: %v", err)
	}
	if creates != 1 {
		t.Errorf("created %d operator Backups, want 1", creates)
	}
}

// A failing BackupJob deletes only its own runs: the unfinished run of
// another BackupJob in the same namespace is left alone.
func TestReconcileMariaDBBackup_FailingJobKeepsAnotherJobsRun(t *testing.T) {
	running := []metav1.Condition{{
		Type: mariadbtypes.ConditionTypeComplete, Status: metav1.ConditionFalse,
		Reason: mariadbtypes.ConditionReasonJobRunning, LastTransitionTime: metav1.Now(),
	}}
	seed, op, objs, resolved := pastDeadlineFixture(running)
	other := op.DeepCopy()
	other.Name = "other-op"
	other.Labels = map[string]string{
		backupsv1alpha1.OwningJobNameLabel:      "other-bj",
		backupsv1alpha1.OwningJobNamespaceLabel: seed.Namespace,
	}
	c := newMariaDBStrategyTestClient(t, append(objs, op, other)...)
	r := &BackupJobReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(10)}

	if _, err := reconcileStoredMariaDBJob(t, r, seed, resolved); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(op), &mariadbtypes.Backup{}); !apierrors.IsNotFound(err) {
		t.Errorf("own run: %v, want it deleted", err)
	}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(other), &mariadbtypes.Backup{}); err != nil {
		t.Errorf("another BackupJob's run: %v, want it kept", err)
	}
}

// A Create that times out can still have stored the run.
func TestReconcileMariaDBBackup_FailedCreateDeletesARunItStored(t *testing.T) {
	seed, _, objs, resolved := pastDeadlineFixture(nil)
	seed.Status.StartedAt = mariadbOutcomeStartedAt(false)
	seed.Status.Phase = ""
	base := newMariaDBStrategyTestClient(t, objs...)
	creates := 0
	c := interceptor.NewClient(base.(client.WithWatch), interceptor.Funcs{
		Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*mariadbtypes.Backup); ok {
				creates++
				if err := cl.Create(ctx, obj, opts...); err != nil {
					return err
				}
				return apierrors.NewTimeoutError("request timed out", 1)
			}
			return cl.Create(ctx, obj, opts...)
		},
	})
	r := &BackupJobReconciler{Client: c, Scheme: base.Scheme(), Recorder: record.NewFakeRecorder(10)}

	if _, err := reconcileStoredMariaDBJob(t, r, seed, resolved); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if creates != 1 {
		t.Fatalf("operator Backup Create called %d times, want 1", creates)
	}
	runs := &mariadbtypes.BackupList{}
	if err := c.List(context.Background(), runs); err != nil {
		t.Fatal(err)
	}
	if len(runs.Items) != 0 {
		t.Errorf("%d operator Backups left, want the stored run deleted", len(runs.Items))
	}
	stored := &backupsv1alpha1.BackupJob{}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(seed), stored); err != nil {
		t.Fatal(err)
	}
	if stored.Status.Phase != backupsv1alpha1.BackupJobPhaseFailed {
		t.Errorf("phase = %q, want Failed", stored.Status.Phase)
	}
}

// A strategy edited during a run renders storage the dump never went to;
// the Backup records the run's own, which the dump cleanup reads once the
// run is gone.
func TestMariaDBRunTemplate_RecordsTheRunsStorage(t *testing.T) {
	atStart := newRenderedMariaDBTemplate()
	atStart.Storage.S3.Prefix = "tenant/db"
	atStart.Storage.S3.SessionTokenSecretKeyRef = &strategyv1alpha1.MariaDBSecretKeySelector{Name: "creds", Key: "token"}
	atStart.Storage.S3.TLS = &strategyv1alpha1.MariaDBS3TLS{Enabled: true, CASecretKeyRef: &strategyv1alpha1.MariaDBSecretKeySelector{Name: "ca", Key: "ca.crt"}}
	storage, err := buildMariaDBBackupStorage(atStart.Storage)
	if err != nil {
		t.Fatal(err)
	}
	run := &mariadbtypes.Backup{Spec: mariadbtypes.BackupSpec{Storage: storage}}

	now := newRenderedMariaDBTemplate()
	now.Storage.S3.Bucket = "moved"
	now.Storage.S3.Prefix = "elsewhere"

	got := mariadbRunTemplate(now, run)
	if !apiequality.Semantic.DeepEqual(got.Storage, atStart.Storage) {
		t.Errorf("storage = %+v, want the run's %+v", got.Storage.S3, atStart.Storage.S3)
	}
	if now.Storage.S3.Bucket != "moved" {
		t.Error("the rendered template was modified in place")
	}
	if uri := mariadbBackupURI(got, &mariadbtypes.Backup{ObjectMeta: metav1.ObjectMeta{Name: "op"}}); !strings.HasPrefix(uri, "s3://"+atStart.Storage.S3.Bucket+"/tenant/db/") {
		t.Errorf("storage URI = %q, want it under the run's bucket and prefix", uri)
	}

	t.Run("strategy moved off S3", func(t *testing.T) {
		onVolume := newRenderedMariaDBTemplate()
		onVolume.Storage = strategyv1alpha1.MariaDBStorageTemplate{PersistentVolumeClaim: &corev1.PersistentVolumeClaimSpec{}}
		if got := mariadbRunTemplate(onVolume, run); got.Storage.S3 == nil || got.Storage.PersistentVolumeClaim != nil {
			t.Errorf("storage = %+v, want the run's S3 only", got.Storage)
		}
	})
	t.Run("strategy moved onto S3", func(t *testing.T) {
		pvcRun := &mariadbtypes.Backup{Spec: mariadbtypes.BackupSpec{Storage: mariadbtypes.BackupStorage{PersistentVolumeClaim: &corev1.PersistentVolumeClaimSpec{}}}}
		if got := mariadbRunTemplate(now, pvcRun); got.Storage.S3 != nil || got.Storage.PersistentVolumeClaim == nil {
			t.Errorf("storage = %+v, want the run's volume claim only", got.Storage)
		}
	})
}

// Without mariadb-operator's CRDs no run can exist, and a BackupJob failing
// for another reason must still reach Failed.
func TestReconcileMariaDBBackup_FailsWithoutTheOperatorCRDs(t *testing.T) {
	seed, _, objs, resolved := pastDeadlineFixture(nil)
	seed.Status.StartedAt = mariadbOutcomeStartedAt(false)
	var kept []client.Object
	for _, obj := range objs {
		if _, ok := obj.(*mariadbapp.MariaDB); !ok {
			kept = append(kept, obj)
		}
	}
	base := newMariaDBStrategyTestClient(t, kept...)
	c := interceptor.NewClient(base.(client.WithWatch), interceptor.Funcs{
		List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*mariadbtypes.BackupList); ok {
				return &apimeta.NoKindMatchError{GroupKind: mariadbtypes.GroupVersion.WithKind("Backup").GroupKind()}
			}
			return cl.List(ctx, list, opts...)
		},
	})
	r := &BackupJobReconciler{Client: c, Scheme: base.Scheme(), Recorder: record.NewFakeRecorder(10)}

	if _, err := reconcileStoredMariaDBJob(t, r, seed, resolved); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	stored := &backupsv1alpha1.BackupJob{}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(seed), stored); err != nil {
		t.Fatal(err)
	}
	if stored.Status.Phase != backupsv1alpha1.BackupJobPhaseFailed {
		t.Errorf("phase = %q, want Failed", stored.Status.Phase)
	}
}
