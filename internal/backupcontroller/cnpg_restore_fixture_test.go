package backupcontroller

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"

	strategyv1alpha1 "github.com/cozystack/cozystack/api/backups/strategy/v1alpha1"
	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
	"github.com/cozystack/cozystack/internal/backupcontroller/cnpgtypes"
	"github.com/cozystack/cozystack/internal/backupcontroller/postgresapp"
)

// recoveryTimeFixture is an in-place restore of Postgres "app" from Backup
// "bk", whose cnpg.io/Backup ended an hour ago.
type recoveryTimeFixture struct {
	t         *testing.T
	ctx       context.Context
	c         client.Client
	r         *RestoreJobReconciler
	backup    *backupsv1alpha1.Backup
	stoppedAt time.Time
	logs      map[string]string
}

const (
	rtNS      = "tenant"
	rtApp     = "app"
	rtCluster = "postgres-app"
	rtUID     = types.UID("11111111-2222-3333-4444-555555555555")
)

func newRecoveryTimeFixture(t *testing.T, restoreJob *backupsv1alpha1.RestoreJob, objs ...client.Object) *recoveryTimeFixture {
	t.Helper()
	apiGroup := backupsv1alpha1.DefaultApplicationAPIGroup
	strategyGroup := strategyv1alpha1.GroupVersion.Group
	snap, err := marshalCNPGBackupSnapshot(newPostgresApp(rtApp, rtNS), nil, "", "")
	if err != nil {
		t.Fatalf("marshal snapshot: %v", err)
	}
	f := &recoveryTimeFixture{t: t, ctx: context.Background(), stoppedAt: time.Now().Add(-time.Hour).Truncate(time.Second), logs: map[string]string{}}
	f.backup = &backupsv1alpha1.Backup{
		ObjectMeta: metav1.ObjectMeta{Namespace: rtNS, Name: "bk"},
		Spec: backupsv1alpha1.BackupSpec{
			ApplicationRef: corev1.TypedLocalObjectReference{APIGroup: &apiGroup, Kind: postgresAppKind, Name: rtApp},
			StrategyRef:    corev1.TypedLocalObjectReference{APIGroup: &strategyGroup, Kind: strategyv1alpha1.CNPGStrategyKind, Name: "cnpg-strategy"},
			DriverMetadata: map[string]string{
				cnpgServerNameKey:      rtApp,
				cnpgDestinationPathKey: "s3://bucket/" + rtApp + "/",
				cnpgBackupNameKey:      "cnpgbk",
			},
		},
		Status: backupsv1alpha1.BackupStatus{UnderlyingResources: snap},
	}
	stopped := metav1.NewTime(f.stoppedAt)
	seed := []client.Object{
		f.backup, restoreJob,
		&strategyv1alpha1.CNPG{
			ObjectMeta: metav1.ObjectMeta{Name: "cnpg-strategy"},
			Spec: strategyv1alpha1.CNPGSpec{Template: strategyv1alpha1.CNPGTemplate{
				BarmanObjectStore: strategyv1alpha1.BarmanObjectStoreTemplate{DestinationPath: "s3://bucket/"},
			}},
		},
		&cnpgtypes.Backup{
			ObjectMeta: metav1.ObjectMeta{Namespace: rtNS, Name: "cnpgbk"},
			Spec:       cnpgtypes.BackupSpec{Cluster: cnpgtypes.ClusterReference{Name: rtCluster}},
			Status:     cnpgtypes.BackupStatus{Phase: cnpgBackupPhaseComplete, EndWal: "000000010000000000000003", BackupID: "20261230T100000", StoppedAt: &stopped},
		},
	}
	f.c = newCNPGStrategyTestClient(t, append(seed, objs...)...)
	f.r = &RestoreJobReconciler{
		Client:    f.c,
		Interface: dynamicfake.NewSimpleDynamicClient(testCNPGScheme(t)),
		Recorder:  record.NewFakeRecorder(20),
		readPodLog: func(_ context.Context, _, pod, _ string) (string, error) {
			return f.logs[pod], nil
		},
	}
	return f
}

func rtRestoreJob(recoveryTime string, conditions ...metav1.Condition) *backupsv1alpha1.RestoreJob {
	// Longer ago than the restore deadline, which is counted from the purge.
	started := metav1.NewTime(time.Now().Add(-2 * time.Hour))
	rj := &backupsv1alpha1.RestoreJob{
		ObjectMeta: metav1.ObjectMeta{Namespace: rtNS, Name: "rj", UID: rtUID},
		Spec:       backupsv1alpha1.RestoreJobSpec{BackupRef: corev1.LocalObjectReference{Name: "bk"}},
		Status:     backupsv1alpha1.RestoreJobStatus{StartedAt: &started, Phase: backupsv1alpha1.RestoreJobPhaseRunning, Conditions: conditions},
	}
	if recoveryTime != "" {
		rj.Spec.Options = &runtime.RawExtension{Raw: []byte(`{"recoveryTime":"` + recoveryTime + `"}`)}
	}
	return rj
}

func rtPurged(ago time.Duration) metav1.Condition {
	return metav1.Condition{
		Type: restoreCondTargetPurged, Status: metav1.ConditionTrue, Reason: "ClusterPurged",
		LastTransitionTime: metav1.NewTime(time.Now().Add(-ago)), Message: "purged",
	}
}

// rtRestoredApp is the app as a restore with the given mark left it.
func rtRestoredApp(mark, recoveryTime string) *postgresapp.Postgres {
	app := newPostgresApp(rtApp, rtNS)
	app.Spec.Bootstrap.Enabled = true
	app.Spec.Bootstrap.NewServerName = mark
	app.Spec.Bootstrap.RecoveryTime = recoveryTime
	return app
}

// rtRecoveryCluster is the Cluster the chart renders for a restore with the
// given mark.
// rtClusterAge is how long ago rtRecoveryCluster was created.
const rtClusterAge = 270 * time.Second

func rtRecoveryCluster(mark, targetTime, phase string) *cnpgtypes.Cluster {
	recovery := &cnpgtypes.RecoverySource{Source: rtApp}
	if targetTime != "" {
		recovery.RecoveryTarget = &cnpgtypes.RecoveryTarget{TargetTime: targetTime}
	}
	return &cnpgtypes.Cluster{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: rtNS, Name: rtCluster, CreationTimestamp: metav1.NewTime(time.Now().Add(-rtClusterAge)),
			Annotations: map[string]string{cnpgRestoredServerNameAnnotation: mark},
		},
		Spec:   cnpgtypes.ClusterSpec{Bootstrap: &cnpgtypes.BootstrapConfiguration{Recovery: recovery}},
		Status: cnpgtypes.ClusterStatus{Phase: phase},
	}
}

func rtPVC() *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: rtNS, Name: rtCluster + "-1", Labels: map[string]string{cnpgClusterLabel: rtCluster}},
	}
}

// rtRecoveryPod is a recovery pod that ended age ago.
func rtRecoveryPod(name string, age time.Duration) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: rtNS, Name: name, Labels: map[string]string{cnpgClusterLabel: rtCluster},
			CreationTimestamp: metav1.NewTime(time.Now().Add(-age)),
		},
		Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: cnpgRecoveryContainerName}}},
		Status: corev1.PodStatus{Phase: corev1.PodFailed},
	}
}

func rtHelmRelease(ready metav1.ConditionStatus) *unstructured.Unstructured {
	hr := &unstructured.Unstructured{}
	hr.SetGroupVersionKind(helmReleaseGVR.GroupVersion().WithKind("HelmRelease"))
	hr.SetNamespace(rtNS)
	hr.SetName(postgresAppPrefix + rtApp)
	_ = unstructured.SetNestedSlice(hr.Object, []any{map[string]any{
		"type": "Ready", "status": string(ready), "reason": "UpgradeFailed", "message": "timed out waiting for the condition",
	}}, "status", "conditions")
	return hr
}

func (f *recoveryTimeFixture) reconcile() *backupsv1alpha1.RestoreJob {
	f.t.Helper()
	rj := &backupsv1alpha1.RestoreJob{}
	if err := f.c.Get(f.ctx, client.ObjectKey{Namespace: rtNS, Name: "rj"}, rj); err != nil {
		f.t.Fatalf("get RestoreJob: %v", err)
	}
	if _, err := f.r.reconcileCNPGRestore(f.ctx, rj, f.backup); err != nil {
		f.t.Fatalf("reconcileCNPGRestore: %v", err)
	}
	got := &backupsv1alpha1.RestoreJob{}
	if err := f.c.Get(f.ctx, client.ObjectKey{Namespace: rtNS, Name: "rj"}, got); err != nil {
		f.t.Fatalf("get RestoreJob after reconcile: %v", err)
	}
	return got
}

func (f *recoveryTimeFixture) app() *postgresapp.Postgres {
	f.t.Helper()
	app := &postgresapp.Postgres{}
	if err := f.c.Get(f.ctx, client.ObjectKey{Namespace: rtNS, Name: rtApp}, app); err != nil {
		f.t.Fatalf("get app: %v", err)
	}
	return app
}

func (f *recoveryTimeFixture) clusterExists() bool {
	f.t.Helper()
	err := f.c.Get(f.ctx, client.ObjectKey{Namespace: rtNS, Name: rtCluster}, &cnpgtypes.Cluster{})
	if err != nil && !apierrors.IsNotFound(err) {
		f.t.Fatalf("get Cluster: %v", err)
	}
	return err == nil
}

func (f *recoveryTimeFixture) pvcExists() bool {
	f.t.Helper()
	err := f.c.Get(f.ctx, client.ObjectKey{Namespace: rtNS, Name: rtCluster + "-1"}, &corev1.PersistentVolumeClaim{})
	if err != nil && !apierrors.IsNotFound(err) {
		f.t.Fatalf("get PVC: %v", err)
	}
	return err == nil
}

// The waits before the purge are bounded on their own, so a restore that
// started long ago still has its whole deadline for the recovery.
func TestReconcileCNPGRestore_RestoreDeadlineStartsAtThePurge(t *testing.T) {
	mark := restoredServerName(rtCluster, rtUID)
	for name, tc := range map[string]struct {
		purgedAgo time.Duration
		phase     backupsv1alpha1.RestoreJobPhase
	}{
		"purged a minute ago":      {purgedAgo: time.Minute, phase: backupsv1alpha1.RestoreJobPhaseRunning},
		"purged past the deadline": {purgedAgo: cnpgDefaultRestoreDeadline + time.Minute, phase: backupsv1alpha1.RestoreJobPhaseFailed},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRecoveryTimeFixture(t, rtRestoreJob("", rtPurged(tc.purgedAgo)), rtRestoredApp(mark, ""), rtRecoveryCluster(mark, "", ""))
			if got := f.reconcile(); got.Status.Phase != tc.phase {
				t.Fatalf("phase = %q (%s), want %q", got.Status.Phase, got.Status.Message, tc.phase)
			}
		})
	}
}
