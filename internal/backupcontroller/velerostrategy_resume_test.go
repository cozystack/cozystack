// SPDX-License-Identifier: Apache-2.0
package backupcontroller

import (
	"context"
	"strings"
	"testing"
	"time"

	velerov1 "github.com/vmware-tanzu/velero/pkg/apis/velero/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	strategyv1alpha1 "github.com/cozystack/cozystack/api/backups/strategy/v1alpha1"
	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
)

const resumeTestNS = "tenant-root"

type resumeFixture struct {
	t      *testing.T
	c      client.Client
	r      *RestoreJobReconciler
	dyn    *dynamicfake.FakeDynamicClient
	backup *backupsv1alpha1.Backup
}

// newResumeFixture seeds a RestoreJob whose Velero Restore has completed.
// The releases are restored but, as after preparation, no DataVolume exists.
func newResumeFixture(t *testing.T, kind, app string, disks []string, completedAgo time.Duration, releases ...*unstructured.Unstructured) *resumeFixture {
	t.Helper()
	s := vmDiskTestScheme()
	started := metav1.Now()
	restoreJob := &backupsv1alpha1.RestoreJob{
		ObjectMeta: metav1.ObjectMeta{Name: "rj", Namespace: resumeTestNS, UID: "rj-uid"},
		Spec:       backupsv1alpha1.RestoreJobSpec{BackupRef: corev1.LocalObjectReference{Name: "bk"}},
		Status:     backupsv1alpha1.RestoreJobStatus{Phase: backupsv1alpha1.RestoreJobPhaseRunning, StartedAt: &started},
	}
	var dvs []backupsv1alpha1.DataVolumeResource
	for _, d := range disks {
		dvs = append(dvs, backupsv1alpha1.DataVolumeResource{DataVolumeName: vmDiskNamePrefix + d, ApplicationName: d})
	}
	ur, err := marshalUnderlyingResources(vmInstanceResources{DataVolumes: dvs})
	if err != nil {
		t.Fatalf("marshal underlying resources: %v", err)
	}
	backup := &backupsv1alpha1.Backup{
		ObjectMeta: metav1.ObjectMeta{Name: "bk", Namespace: resumeTestNS},
		Spec: backupsv1alpha1.BackupSpec{
			ApplicationRef: corev1.TypedLocalObjectReference{APIGroup: new("apps.cozystack.io"), Kind: kind, Name: app},
			StrategyRef:    corev1.TypedLocalObjectReference{APIGroup: new(strategyv1alpha1.GroupVersion.Group), Kind: strategyv1alpha1.VeleroStrategyKind, Name: "s"},
			DriverMetadata: map[string]string{veleroBackupNameMetadataKey: "velero-bk"},
		},
		Status: backupsv1alpha1.BackupStatus{UnderlyingResources: ur},
	}
	completed := metav1.NewTime(time.Now().Add(-completedAgo))
	veleroRestore := &velerov1.Restore{
		ObjectMeta: metav1.ObjectMeta{Name: "rj-a", Namespace: veleroNamespace, Labels: map[string]string{
			backupsv1alpha1.OwningJobNameLabel:      "rj",
			backupsv1alpha1.OwningJobNamespaceLabel: resumeTestNS,
		}},
		Status: velerov1.RestoreStatus{Phase: velerov1.RestorePhaseCompleted, CompletionTimestamp: &completed},
	}
	strategy := &strategyv1alpha1.Velero{ObjectMeta: metav1.ObjectMeta{Name: "s"}}
	c := clientfake.NewClientBuilder().WithScheme(s).
		WithObjects(restoreJob, backup, strategy, veleroRestore, completedVeleroBackup("velero-bk")).
		WithStatusSubresource(&backupsv1alpha1.RestoreJob{}).Build()
	objs := make([]runtime.Object, 0, len(releases))
	for _, hr := range releases {
		objs = append(objs, hr)
	}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(s, map[schema.GroupVersionResource]string{
		helmReleaseGVR: "HelmReleaseList",
		dataVolumeGVR:  "DataVolumeList",
	}, objs...)
	return &resumeFixture{
		t:      t,
		c:      c,
		r:      &RestoreJobReconciler{Client: c, Interface: dyn, Scheme: s, Recorder: record.NewFakeRecorder(50)},
		dyn:    dyn,
		backup: backup,
	}
}

func (f *resumeFixture) reconcile() *backupsv1alpha1.RestoreJob {
	f.t.Helper()
	rj := &backupsv1alpha1.RestoreJob{}
	if err := f.c.Get(context.Background(), client.ObjectKey{Namespace: resumeTestNS, Name: "rj"}, rj); err != nil {
		f.t.Fatalf("get RestoreJob: %v", err)
	}
	if _, err := f.r.reconcileVeleroRestore(context.Background(), rj, f.backup); err != nil {
		f.t.Fatalf("reconcileVeleroRestore: %v", err)
	}
	if err := f.c.Get(context.Background(), client.ObjectKey{Namespace: resumeTestNS, Name: "rj"}, rj); err != nil {
		f.t.Fatalf("get RestoreJob: %v", err)
	}
	return rj
}

func (f *resumeFixture) createDataVolume(name string) {
	f.t.Helper()
	dv := &unstructured.Unstructured{}
	dv.SetGroupVersionKind(schema.GroupVersionKind{Group: "cdi.kubevirt.io", Version: "v1beta1", Kind: "DataVolume"})
	dv.SetNamespace(resumeTestNS)
	dv.SetName(name)
	if _, err := f.dyn.Resource(dataVolumeGVR).Namespace(resumeTestNS).Create(context.Background(), dv, metav1.CreateOptions{}); err != nil {
		f.t.Fatalf("create DataVolume %s: %v", name, err)
	}
}

func (f *resumeFixture) release(name string) (suspended bool, forceAt, requestedAt string) {
	f.t.Helper()
	hr, err := f.dyn.Resource(helmReleaseGVR).Namespace(resumeTestNS).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		f.t.Fatalf("get HelmRelease %s: %v", name, err)
	}
	suspended, _, _ = unstructured.NestedBool(hr.Object, "spec", "suspend")
	ann := hr.GetAnnotations()
	return suspended, ann["reconcile.fluxcd.io/forceAt"], ann["reconcile.fluxcd.io/requestedAt"]
}

// A VM restored after it was deleted only starts once its disks' DataVolumes
// exist again: Velero leaves them out, and the resumed releases are not
// upgraded unless asked. The disk releases are forced first, the VM's release
// once every DataVolume is back, and only then is the RestoreJob done.
func TestReconcileVeleroRestore_CompletedVMInstanceForcesReleasesInOrder(t *testing.T) {
	f := newResumeFixture(t, vmInstanceKind, "a", []string{"sys", "data"}, time.Minute,
		suspendedHelmRelease(resumeTestNS, "vm-disk-sys", false),
		// A strategy without existingResourcePolicy: update leaves the
		// release as preparation suspended it.
		suspendedHelmRelease(resumeTestNS, "vm-disk-data", true),
		suspendedHelmRelease(resumeTestNS, "vm-instance-a", false))

	rj := f.reconcile()
	if rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseRunning {
		t.Fatalf("Phase = %q before the DataVolumes exist, want Running", rj.Status.Phase)
	}
	for _, name := range []string{"vm-disk-sys", "vm-disk-data"} {
		suspended, forceAt, requestedAt := f.release(name)
		if suspended || forceAt != "rj-uid" || requestedAt != "rj-uid" {
			t.Errorf("%s: suspended=%v forceAt=%q requestedAt=%q, want resumed and forced by rj-uid", name, suspended, forceAt, requestedAt)
		}
	}
	if _, forceAt, _ := f.release("vm-instance-a"); forceAt != "" {
		t.Errorf("vm-instance-a forced (%q) before its disks' DataVolumes exist; its chart would fail the disk lookup", forceAt)
	}

	f.createDataVolume("vm-disk-sys")
	if rj = f.reconcile(); rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseRunning {
		t.Fatalf("Phase = %q with one DataVolume still missing, want Running", rj.Status.Phase)
	}
	if _, forceAt, _ := f.release("vm-instance-a"); forceAt != "" {
		t.Errorf("vm-instance-a forced (%q) with vm-disk-data still missing", forceAt)
	}

	f.createDataVolume("vm-disk-data")
	if rj = f.reconcile(); rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseSucceeded {
		t.Fatalf("Phase = %q once every DataVolume exists, want Succeeded", rj.Status.Phase)
	}
	if suspended, forceAt, _ := f.release("vm-instance-a"); suspended || forceAt != "rj-uid" {
		t.Errorf("vm-instance-a: suspended=%v forceAt=%q, want resumed and forced by rj-uid", suspended, forceAt)
	}
}

// A renamed VM comes back under its new release, which is the one to force.
func TestReconcileVeleroRestore_CompletedRenamedVMInstanceForcesTargetRelease(t *testing.T) {
	f := newResumeFixture(t, vmInstanceKind, "a", []string{"sys"}, time.Minute,
		suspendedHelmRelease(resumeTestNS, "vm-disk-sys", false),
		suspendedHelmRelease(resumeTestNS, "vm-instance-a", false))
	f.createDataVolume("vm-disk-sys")
	target := restoreTarget{Namespace: resumeTestNS, AppName: "b", AppKind: vmInstanceKind, IsRenamed: true}
	if err := f.r.postRestoreRename(context.Background(), &backupsv1alpha1.RestoreJob{ObjectMeta: metav1.ObjectMeta{Name: "rj", Namespace: resumeTestNS}}, f.backup, target); err != nil {
		t.Fatalf("postRestoreRename: %v", err)
	}
	waiting, err := f.r.resumeRestoredReleases(context.Background(),
		&backupsv1alpha1.RestoreJob{ObjectMeta: metav1.ObjectMeta{Name: "rj", Namespace: resumeTestNS, UID: "rj-uid"}},
		f.backup, f.backup.Status.UnderlyingResources, target)
	if err != nil || len(waiting) > 0 {
		t.Fatalf("resumeRestoredReleases = %v, %v; want nothing waiting", waiting, err)
	}
	if _, forceAt, _ := f.release("vm-instance-b"); forceAt != "rj-uid" {
		t.Errorf("vm-instance-b forceAt = %q, want rj-uid", forceAt)
	}
}

// A standalone VMDisk has no VM release; the job is done when its DataVolume
// is back.
func TestReconcileVeleroRestore_CompletedVMDiskWaitsForDataVolume(t *testing.T) {
	f := newResumeFixture(t, vmDiskAppKind, "data", []string{"data"}, time.Minute,
		suspendedHelmRelease(resumeTestNS, "vm-disk-data", false))

	if rj := f.reconcile(); rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseRunning {
		t.Fatalf("Phase = %q before the DataVolume exists, want Running", rj.Status.Phase)
	}
	if _, forceAt, _ := f.release("vm-disk-data"); forceAt != "rj-uid" {
		t.Errorf("vm-disk-data forceAt = %q, want rj-uid", forceAt)
	}
	f.createDataVolume("vm-disk-data")
	if rj := f.reconcile(); rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseSucceeded {
		t.Fatalf("Phase = %q once the DataVolume exists, want Succeeded", rj.Status.Phase)
	}
}

// A disk release that never recreates its DataVolume fails the job instead of
// keeping it Running, or reporting a VM that cannot start as restored.
func TestReconcileVeleroRestore_CompletedReleasesDeadline(t *testing.T) {
	f := newResumeFixture(t, vmInstanceKind, "a", []string{"sys"}, restoreReleasesDeadline+time.Minute,
		suspendedHelmRelease(resumeTestNS, "vm-disk-sys", false),
		suspendedHelmRelease(resumeTestNS, "vm-instance-a", false))

	rj := f.reconcile()
	if rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseFailed {
		t.Fatalf("Phase = %q past the deadline, want Failed", rj.Status.Phase)
	}
	if !strings.Contains(rj.Status.Message, "HelmRelease vm-disk-sys did not recreate its DataVolume") {
		t.Errorf("message %q does not name the release that did not recreate its DataVolume", rj.Status.Message)
	}
}
