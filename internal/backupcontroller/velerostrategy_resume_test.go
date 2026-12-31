// SPDX-License-Identifier: Apache-2.0
package backupcontroller

import (
	"context"
	"strings"
	"testing"
	"time"

	velerov1 "github.com/vmware-tanzu/velero/pkg/apis/velero/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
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
	listKinds := map[schema.GroupVersionResource]string{
		helmReleaseGVR: "HelmReleaseList",
		dataVolumeGVR:  "DataVolumeList",
	}
	for gvk, res := range leftoverGVKs {
		listKinds[gvk.GroupVersion().WithResource(res)] = gvk.Kind + "List"
	}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(s, listKinds, objs...)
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
	if rj = f.reconcile(); rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseRunning {
		t.Fatalf("Phase = %q right after the upgrades were requested, want Running until the releases are Ready", rj.Status.Phase)
	}
	if suspended, forceAt, _ := f.release("vm-instance-a"); suspended || forceAt != "rj-uid" {
		t.Errorf("vm-instance-a: suspended=%v forceAt=%q, want resumed and forced by rj-uid", suspended, forceAt)
	}
	for _, name := range []string{"vm-disk-sys", "vm-disk-data", "vm-instance-a"} {
		f.setReleaseOutcome(name, "rj-uid", metav1.ConditionTrue, false, "Helm upgrade succeeded")
	}
	if rj = f.reconcile(); rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseSucceeded {
		t.Fatalf("Phase = %q once every release is Ready, want Succeeded", rj.Status.Phase)
	}
}

// setReleaseOutcome writes the status helm-controller leaves after it handled
// the force request token. Ready=True is a successful upgrade: a new deployed
// revision on top of status.history, failures cleared. Ready=False is a failed
// one: failures counted, Released=False with the message, no revision.
// Ready=Unknown is an action still running. Stalled marks retries exhausted.
func (f *resumeFixture) setReleaseOutcome(name, token string, ready metav1.ConditionStatus, stalled bool, message string) {
	f.t.Helper()
	f.updateRelease(name, func(hr *unstructured.Unstructured) {
		revision, _ := helmReleaseRevision(hr)
		failures, _, _ := unstructured.NestedInt64(hr.Object, "status", "failures")
		conds := []any{map[string]any{"type": "Ready", "status": string(ready), "reason": "Test", "message": message, "observedGeneration": hr.GetGeneration()}}
		switch ready {
		case metav1.ConditionTrue:
			setReleaseHistory(hr, revision+1)
			failures = 0
			conds = append(conds, map[string]any{"type": "Released", "status": "True", "reason": "UpgradeSucceeded", "message": message})
		case metav1.ConditionFalse:
			failures++
			conds = append(conds, map[string]any{"type": "Released", "status": "False", "reason": "UpgradeFailed", "message": message})
		}
		if stalled {
			conds = append(conds, map[string]any{"type": "Stalled", "status": "True", "reason": "RetriesExceeded", "message": message})
		}
		_ = unstructured.SetNestedField(hr.Object, token, "status", "lastHandledForceAt")
		_ = unstructured.SetNestedField(hr.Object, failures, "status", "failures")
		_ = unstructured.SetNestedSlice(hr.Object, conds, "status", "conditions")
	})
}

// setReleaseHistory puts a deployed revision on top of status.history.
func setReleaseHistory(hr *unstructured.Unstructured, revision int64) {
	history, _, _ := unstructured.NestedSlice(hr.Object, "status", "history")
	history = append([]any{map[string]any{"name": hr.GetName(), "version": revision, "status": "deployed"}}, history...)
	_ = unstructured.SetNestedSlice(hr.Object, history, "status", "history")
}

func (f *resumeFixture) updateRelease(name string, mutate func(*unstructured.Unstructured)) {
	f.t.Helper()
	hrs := f.dyn.Resource(helmReleaseGVR).Namespace(resumeTestNS)
	hr, err := hrs.Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		f.t.Fatalf("get HelmRelease %s: %v", name, err)
	}
	mutate(hr)
	if _, err := hrs.Update(context.Background(), hr, metav1.UpdateOptions{}); err != nil {
		f.t.Fatalf("update HelmRelease %s: %v", name, err)
	}
}

// readyFixture is a VM whose single disk is back, so every upgrade has been
// requested and the job waits on the releases.
func readyFixture(t *testing.T) *resumeFixture {
	t.Helper()
	f := newResumeFixture(t, vmInstanceKind, "a", []string{"sys"}, time.Minute,
		suspendedHelmRelease(resumeTestNS, "vm-disk-sys", false),
		suspendedHelmRelease(resumeTestNS, "vm-instance-a", false))
	f.createDataVolume("vm-disk-sys")
	if rj := f.reconcile(); rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseRunning ||
		!meta.IsStatusConditionTrue(rj.Status.Conditions, restoreCondReleasesUpgraded) {
		t.Fatalf("Phase = %q, conditions %v; want Running with %s", rj.Status.Phase, rj.Status.Conditions, restoreCondReleasesUpgraded)
	}
	return f
}

// A Ready the release reported before it took this restore's upgrade says
// nothing about the restored objects.
func TestReconcileVeleroRestore_ReleaseReadyBeforeTheUpgradeDoesNotCount(t *testing.T) {
	f := readyFixture(t)
	f.setReleaseOutcome("vm-disk-sys", "rj-uid", metav1.ConditionTrue, false, "ok")
	f.setReleaseOutcome("vm-instance-a", "an-earlier-request", metav1.ConditionTrue, false, "ok")
	if rj := f.reconcile(); rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseRunning {
		t.Fatalf("Phase = %q with vm-instance-a not upgraded yet, want Running", rj.Status.Phase)
	}
}

// A forced upgrade that fails fails the job with the failed action's message,
// whatever Ready says by then.
func TestReconcileVeleroRestore_ReleaseFailsAfterRestore(t *testing.T) {
	f := readyFixture(t)
	f.setReleaseOutcome("vm-disk-sys", "rj-uid", metav1.ConditionTrue, false, "ok")
	f.setReleaseOutcome("vm-instance-a", "rj-uid", metav1.ConditionFalse, false, "Helm upgrade failed: render error")
	rj := f.reconcile()
	if rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseFailed {
		t.Fatalf("Phase = %q after the forced upgrade failed, want Failed", rj.Status.Phase)
	}
	if !strings.Contains(rj.Status.Message, "HelmRelease vm-instance-a failed after the restore: Helm upgrade failed: render error") {
		t.Errorf("message %q does not carry the release's message", rj.Status.Message)
	}
}

// releasedFixture is a VM whose releases were deployed at revision 3 before
// the restore, so the force request records revision 3 as its baseline.
func releasedFixture(t *testing.T) *resumeFixture {
	t.Helper()
	var hrs []*unstructured.Unstructured
	for _, name := range []string{"vm-disk-sys", "vm-instance-a"} {
		hr := suspendedHelmRelease(resumeTestNS, name, false)
		for rev := int64(1); rev <= 3; rev++ {
			setReleaseHistory(hr, rev)
		}
		_ = unstructured.SetNestedSlice(hr.Object, []any{map[string]any{"type": "Ready", "status": "True", "reason": "UpgradeSucceeded",
			"message": "Helm upgrade succeeded for release v3"}}, "status", "conditions")
		hrs = append(hrs, hr)
	}
	f := newResumeFixture(t, vmInstanceKind, "a", []string{"sys"}, time.Minute, hrs...)
	f.createDataVolume("vm-disk-sys")
	if rj := f.reconcile(); rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseRunning {
		t.Fatalf("Phase = %q right after the upgrades were requested, want Running", rj.Status.Phase)
	}
	f.setReleaseOutcome("vm-disk-sys", "rj-uid", metav1.ConditionTrue, false, "ok")
	return f
}

// The forced upgrade fails to render, and helm-controller's next ordinary
// reconcile finds the deployed revision 3 in sync with the values and reports
// Ready=True with that revision's message. Nothing new was released, so the
// job fails with the failed upgrade's message.
func TestReconcileVeleroRestore_ReadyFromANoOpReconcileAfterAFailedUpgrade(t *testing.T) {
	f := releasedFixture(t)
	f.setReleaseOutcome("vm-instance-a", "rj-uid", metav1.ConditionFalse, false, "Helm upgrade failed: vm.yaml:131:12: render error")
	f.updateRelease("vm-instance-a", func(hr *unstructured.Unstructured) {
		conds, _, _ := unstructured.NestedSlice(hr.Object, "status", "conditions")
		conds[0] = map[string]any{"type": "Ready", "status": "True", "reason": "UpgradeSucceeded", "message": "Helm upgrade succeeded for release v3"}
		_ = unstructured.SetNestedSlice(hr.Object, conds, "status", "conditions")
	})
	rj := f.reconcile()
	if rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseFailed {
		t.Fatalf("Phase = %q with Ready=True but no revision after the request, want Failed", rj.Status.Phase)
	}
	if !strings.Contains(rj.Status.Message, "vm.yaml:131:12: render error") {
		t.Errorf("message %q does not carry the failed upgrade's message", rj.Status.Message)
	}
}

// Ready=True with no new revision and no failure counted is not success yet:
// the upgrade has not run.
func TestReconcileVeleroRestore_ReadyWithoutANewRevisionWaits(t *testing.T) {
	f := releasedFixture(t)
	f.updateRelease("vm-instance-a", func(hr *unstructured.Unstructured) {
		_ = unstructured.SetNestedField(hr.Object, "rj-uid", "status", "lastHandledForceAt")
	})
	if rj := f.reconcile(); rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseRunning {
		t.Fatalf("Phase = %q with no revision since the request, want Running", rj.Status.Phase)
	}
}

// The forced upgrade releases revision 4: the job succeeds.
func TestReconcileVeleroRestore_ForcedUpgradeReleasedSucceeds(t *testing.T) {
	f := releasedFixture(t)
	f.setReleaseOutcome("vm-instance-a", "rj-uid", metav1.ConditionTrue, false, "Helm upgrade succeeded for release v4")
	if rev, _ := helmReleaseRevision(f.getRelease("vm-instance-a")); rev != 4 {
		t.Fatalf("fixture revision = %d, want 4", rev)
	}
	if rj := f.reconcile(); rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseSucceeded {
		t.Fatalf("Phase = %q (%s) after revision 4 was released, want Succeeded", rj.Status.Phase, rj.Status.Message)
	}
}

func (f *resumeFixture) getRelease(name string) *unstructured.Unstructured {
	f.t.Helper()
	hr, err := f.dyn.Resource(helmReleaseGVR).Namespace(resumeTestNS).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		f.t.Fatalf("get HelmRelease %s: %v", name, err)
	}
	return hr
}

// A release that never becomes Ready fails the job once the wait runs out.
func TestReconcileVeleroRestore_ReleasesReadyDeadline(t *testing.T) {
	f := readyFixture(t)
	f.setReleaseOutcome("vm-disk-sys", "rj-uid", metav1.ConditionTrue, false, "ok")
	f.setReleaseOutcome("vm-instance-a", "rj-uid", metav1.ConditionUnknown, false, "Running 'install' action")

	rj := &backupsv1alpha1.RestoreJob{}
	if err := f.c.Get(context.Background(), client.ObjectKey{Namespace: resumeTestNS, Name: "rj"}, rj); err != nil {
		t.Fatalf("get RestoreJob: %v", err)
	}
	for i := range rj.Status.Conditions {
		if rj.Status.Conditions[i].Type == restoreCondReleasesUpgraded {
			rj.Status.Conditions[i].LastTransitionTime = metav1.NewTime(time.Now().Add(-restoreReleasesReadyDeadline - time.Minute))
		}
	}
	if err := f.c.Status().Update(context.Background(), rj); err != nil {
		t.Fatalf("update RestoreJob: %v", err)
	}
	rj = f.reconcile()
	if rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseFailed {
		t.Fatalf("Phase = %q past the deadline, want Failed", rj.Status.Phase)
	}
	if !strings.Contains(rj.Status.Message, "vm-instance-a (Running 'install' action) did not become Ready") {
		t.Errorf("message %q does not name the release and its Ready message", rj.Status.Message)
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
	if rj := f.reconcile(); rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseRunning {
		t.Fatalf("Phase = %q before the release is Ready, want Running", rj.Status.Phase)
	}
	f.setReleaseOutcome("vm-disk-data", "rj-uid", metav1.ConditionTrue, false, "ok")
	if rj := f.reconcile(); rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseSucceeded {
		t.Fatalf("Phase = %q once the release is Ready, want Succeeded", rj.Status.Phase)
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

func (f *resumeFixture) add(objs ...client.Object) {
	f.t.Helper()
	for _, obj := range objs {
		if err := f.c.Create(context.Background(), obj); err != nil {
			f.t.Fatalf("create %T %s: %v", obj, obj.GetName(), err)
		}
	}
}

// The disk preparation kept aside is only a safety net for a restore that
// fails; once the restore succeeded it is dropped and its PV goes back to the
// policy it had, the way a snapshot revert does it.
func TestReconcileVeleroRestore_SuccessDropsTheKeptDisks(t *testing.T) {
	f := readyFixture(t)
	f.add(keptCopy("sys", "rj-uid")...)
	f.setReleaseOutcome("vm-disk-sys", "rj-uid", metav1.ConditionTrue, false, "ok")
	f.setReleaseOutcome("vm-instance-a", "rj-uid", metav1.ConditionTrue, false, "ok")
	if rj := f.reconcile(); rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseSucceeded {
		t.Fatalf("Phase = %q (%s), want Succeeded", rj.Status.Phase, rj.Status.Message)
	}
	assertPreRevertCopyDropped(t, f.r, "sys")
}

func TestReconcileVeleroRestore_ExplicitKeepOriginalPVCKeepsTheDisks(t *testing.T) {
	f := readyFixture(t)
	f.add(keptCopy("sys", "rj-uid")...)
	rj := &backupsv1alpha1.RestoreJob{}
	if err := f.c.Get(context.Background(), client.ObjectKey{Namespace: resumeTestNS, Name: "rj"}, rj); err != nil {
		t.Fatalf("get RestoreJob: %v", err)
	}
	rj.Spec.Options = &runtime.RawExtension{Raw: []byte(`{"keepOriginalPVC":true}`)}
	if err := f.c.Update(context.Background(), rj); err != nil {
		t.Fatalf("update RestoreJob: %v", err)
	}
	f.setReleaseOutcome("vm-disk-sys", "rj-uid", metav1.ConditionTrue, false, "ok")
	f.setReleaseOutcome("vm-instance-a", "rj-uid", metav1.ConditionTrue, false, "ok")
	if rj = f.reconcile(); rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseSucceeded {
		t.Fatalf("Phase = %q (%s), want Succeeded", rj.Status.Phase, rj.Status.Message)
	}
	assertPreRevertCopyKept(t, f.r, "sys")
}

// A restore that fails keeps the disks it set aside, and says where they are.
func TestReconcileVeleroRestore_FailureKeepsTheDisks(t *testing.T) {
	f := readyFixture(t)
	f.add(keptCopy("sys", "rj-uid")...)
	f.setReleaseOutcome("vm-disk-sys", "rj-uid", metav1.ConditionTrue, false, "ok")
	f.setReleaseOutcome("vm-instance-a", "rj-uid", metav1.ConditionFalse, true, "render error")
	rj := f.reconcile()
	if rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseFailed {
		t.Fatalf("Phase = %q, want Failed", rj.Status.Phase)
	}
	assertPreRevertCopyKept(t, f.r, "sys")
	if !strings.Contains(rj.Status.Message, origClaimName("sys")) {
		t.Errorf("message %q does not name the kept PVC %s", rj.Status.Message, origClaimName("sys"))
	}
}

// The failure message of a restore whose VM release failed after Velero ran
// names what Velero left outside Helm, next to the kept disks.
func TestReconcileVeleroRestore_FailureNamesRestoredObjects(t *testing.T) {
	f := readyFixture(t)
	f.r.RESTMapper = leftoverRESTMapper()
	f.add(keptCopy("sys", "rj-uid")...)
	if err := f.c.Get(context.Background(), client.ObjectKey{Namespace: veleroNamespace, Name: "rj-a"}, &velerov1.Restore{}); err != nil {
		t.Fatalf("get Velero Restore: %v", err)
	}
	for _, obj := range []*unstructured.Unstructured{
		restoredObject(vmGVK, "vm-instance-a", "rj-a", "vm-instance-a"),
		restoredObject(pcGVK, "vm-instance-a", "rj-a", "vm-instance-a"),
	} {
		gvk := obj.GroupVersionKind()
		if _, err := f.dyn.Resource(gvk.GroupVersion().WithResource(leftoverGVKs[gvk])).Namespace(resumeTestNS).
			Create(context.Background(), obj, metav1.CreateOptions{}); err != nil {
			t.Fatalf("create %s: %v", obj.GetName(), err)
		}
	}
	f.setReleaseOutcome("vm-disk-sys", "rj-uid", metav1.ConditionTrue, false, "ok")
	f.setReleaseOutcome("vm-instance-a", "rj-uid", metav1.ConditionFalse, false, "render error")
	rj := f.reconcile()
	if rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseFailed {
		t.Fatalf("Phase = %q, want Failed", rj.Status.Phase)
	}
	for _, want := range []string{
		origClaimName("sys"),
		"Velero restored tenant-root/PortClaim/vm-instance-a, tenant-root/VirtualMachine/vm-instance-a outside Helm, left in place",
	} {
		if !strings.Contains(rj.Status.Message, want) {
			t.Errorf("message %q does not contain %q", rj.Status.Message, want)
		}
	}
}

// A disk release whose upgrade failed never recreates its DataVolume: the job
// fails at once with the release's message, not at restoreReleasesDeadline.
func TestReconcileVeleroRestore_FailedDiskReleaseEndsTheWait(t *testing.T) {
	f := newResumeFixture(t, vmInstanceKind, "a", []string{"sys"}, time.Minute,
		suspendedHelmRelease(resumeTestNS, "vm-disk-sys", false),
		suspendedHelmRelease(resumeTestNS, "vm-instance-a", false))

	if rj := f.reconcile(); rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseRunning {
		t.Fatalf("Phase = %q before the release took the upgrade, want Running", rj.Status.Phase)
	}
	f.setReleaseOutcome("vm-disk-sys", "rj-uid", metav1.ConditionFalse, false, "storage class is gone")
	rj := f.reconcile()
	if rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseFailed {
		t.Fatalf("Phase = %q after the disk release failed, want Failed", rj.Status.Phase)
	}
	if !strings.Contains(rj.Status.Message, "HelmRelease vm-disk-sys failed after the restore: storage class is gone") {
		t.Errorf("message %q does not carry the release's failure", rj.Status.Message)
	}
}

// A release that was there when its upgrade was requested and then disappears
// fails the job, and the disks kept aside for a failed restore stay.
func TestReconcileVeleroRestore_ReleaseDeletedDuringTheWaitFails(t *testing.T) {
	f := readyFixture(t)
	f.setReleaseOutcome("vm-disk-sys", "rj-uid", metav1.ConditionTrue, false, "ok")
	if err := f.dyn.Resource(helmReleaseGVR).Namespace(resumeTestNS).Delete(context.Background(), "vm-instance-a", metav1.DeleteOptions{}); err != nil {
		t.Fatalf("delete HelmRelease: %v", err)
	}
	rj := f.reconcile()
	if rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseFailed {
		t.Fatalf("Phase = %q after the VM's release was deleted, want Failed", rj.Status.Phase)
	}
	if !strings.Contains(rj.Status.Message, "HelmRelease vm-instance-a was deleted before the restore finished") {
		t.Errorf("message %q does not name the deleted release", rj.Status.Message)
	}
}

// A release the restore never brought back is not waited for, though its name
// is the beginning of one that is.
func TestReconcileVeleroRestore_ReleaseNeverRestoredIsSkipped(t *testing.T) {
	f := newResumeFixture(t, vmInstanceKind, "a", []string{"sys", "sys-2"}, time.Minute,
		suspendedHelmRelease(resumeTestNS, "vm-disk-sys-2", false),
		suspendedHelmRelease(resumeTestNS, "vm-instance-a", false))
	f.createDataVolume("vm-disk-sys")
	f.createDataVolume("vm-disk-sys-2")
	if rj := f.reconcile(); rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseRunning {
		t.Fatalf("Phase = %q (%s), want Running", rj.Status.Phase, rj.Status.Message)
	}
	f.setReleaseOutcome("vm-disk-sys-2", "rj-uid", metav1.ConditionTrue, false, "ok")
	f.setReleaseOutcome("vm-instance-a", "rj-uid", metav1.ConditionTrue, false, "ok")
	if rj := f.reconcile(); rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseSucceeded {
		t.Fatalf("Phase = %q (%s), want Succeeded", rj.Status.Phase, rj.Status.Message)
	}
}
