// SPDX-License-Identifier: Apache-2.0
package backupcontroller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	strategyv1alpha1 "github.com/cozystack/cozystack/api/backups/strategy/v1alpha1"
	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
)

const (
	snapRestoreUID = "rj-uid"
	snapObjectUID  = "snap-uid"
)

func snapshotBackup(kind, app, objKind string, res snapshotResources) *backupsv1alpha1.Backup {
	raw, _ := json.Marshal(res)
	return &backupsv1alpha1.Backup{
		ObjectMeta: metav1.ObjectMeta{Name: "bk", Namespace: snapNS},
		Spec: backupsv1alpha1.BackupSpec{
			ApplicationRef: corev1.TypedLocalObjectReference{APIGroup: new("apps.cozystack.io"), Kind: kind, Name: app},
			StrategyRef: corev1.TypedLocalObjectReference{APIGroup: new(strategyv1alpha1.GroupVersion.Group),
				Kind: strategyv1alpha1.SnapshotStrategyKind, Name: "cozy-default-snapshot"},
			DriverMetadata: map[string]string{snapshotKindMetadataKey: objKind, snapshotNameMetadataKey: "bj", snapshotUIDMetadataKey: snapObjectUID},
		},
		Status: backupsv1alpha1.BackupStatus{Phase: backupsv1alpha1.BackupPhaseReady, UnderlyingResources: &runtime.RawExtension{Raw: raw}},
	}
}

func diskResources(names ...string) snapshotResources {
	mode := corev1.PersistentVolumeBlock
	var res snapshotResources
	for _, n := range names {
		res.DataVolumes = append(res.DataVolumes, backupsv1alpha1.DataVolumeResource{DataVolumeName: vmDiskNamePrefix + n, ApplicationName: n})
		res.Volumes = append(res.Volumes, snapshotVolume{
			PVCName: vmDiskNamePrefix + n, StorageClassName: "replicated", Size: "10Gi",
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany}, VolumeMode: &mode,
		})
	}
	return res
}

func snapshotRestoreJob(opts string, target *corev1.TypedLocalObjectReference) *backupsv1alpha1.RestoreJob {
	rj := &backupsv1alpha1.RestoreJob{
		ObjectMeta: metav1.ObjectMeta{Name: "rj", Namespace: snapNS, UID: snapRestoreUID},
		Spec:       backupsv1alpha1.RestoreJobSpec{BackupRef: corev1.LocalObjectReference{Name: "bk"}, TargetApplicationRef: target},
	}
	if opts != "" {
		rj.Spec.Options = &runtime.RawExtension{Raw: []byte(opts)}
	}
	return rj
}

func readyVolumeSnapshot(ready bool) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "snapshot.storage.k8s.io/v1", "kind": volumeSnapshotKind,
		"metadata": map[string]any{"name": "bj", "namespace": snapNS, "uid": snapObjectUID},
		"status":   map[string]any{"readyToUse": ready, "restoreSize": "12Gi"},
	}}
}

func readyVMSnapshot() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "snapshot.kubevirt.io/v1beta1", "kind": vmSnapshotKind,
		"metadata": map[string]any{"name": "bj", "namespace": snapNS, "uid": snapObjectUID},
		"status":   map[string]any{"phase": "Succeeded", "readyToUse": true},
	}}
}

func newSnapshotRestoreReconciler(objs []client.Object, dyn ...runtime.Object) *RestoreJobReconciler {
	s := snapshotTestScheme()
	c := clientfake.NewClientBuilder().WithScheme(s).WithObjects(objs...).
		WithStatusSubresource(&backupsv1alpha1.RestoreJob{}).Build()
	return &RestoreJobReconciler{Client: c, Interface: snapshotDynamic(s, dyn...), Scheme: s, Recorder: record.NewFakeRecorder(100)}
}

// runSnapshotRestore reconciles until the job finishes or stops asking to be
// requeued, up to a bound.
func runSnapshotRestore(t *testing.T, r *RestoreJobReconciler, backup *backupsv1alpha1.Backup, passes int) *backupsv1alpha1.RestoreJob {
	t.Helper()
	rj := &backupsv1alpha1.RestoreJob{}
	for range passes {
		if err := r.Get(context.Background(), client.ObjectKey{Namespace: snapNS, Name: "rj"}, rj); err != nil {
			t.Fatalf("get RestoreJob: %v", err)
		}
		if rj.Status.Phase == backupsv1alpha1.RestoreJobPhaseSucceeded || rj.Status.Phase == backupsv1alpha1.RestoreJobPhaseFailed {
			return rj
		}
		res, err := r.reconcileSnapshotRestore(context.Background(), rj, backup)
		if err != nil {
			t.Fatalf("reconcileSnapshotRestore: %v", err)
		}
		if res.IsZero() {
			break
		}
	}
	if err := r.Get(context.Background(), client.ObjectKey{Namespace: snapNS, Name: "rj"}, rj); err != nil {
		t.Fatalf("get RestoreJob: %v", err)
	}
	return rj
}

// snapHRForcedUpgrade reports whether the release was asked for a one-off upgrade, which is what brings back the DataVolume the preparation deleted.
func snapHRForcedUpgrade(t *testing.T, r *RestoreJobReconciler, name string) bool {
	t.Helper()
	hr, err := r.Resource(helmReleaseGVR).Namespace(snapNS).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get HelmRelease %s: %v", name, err)
	}
	ann := hr.GetAnnotations()
	return ann["reconcile.fluxcd.io/forceAt"] != "" && ann["reconcile.fluxcd.io/forceAt"] == ann["reconcile.fluxcd.io/requestedAt"]
}

func snapHRSuspended(t *testing.T, r *RestoreJobReconciler, name string) bool {
	t.Helper()
	hr, err := r.Resource(helmReleaseGVR).Namespace(snapNS).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get HelmRelease %s: %v", name, err)
	}
	s, _, _ := unstructured.NestedBool(hr.Object, "spec", "suspend")
	return s
}

// settleRelease plays helm-controller finishing the upgrade a restore forced.
func settleRelease(t *testing.T, r *RestoreJobReconciler, name string, ok bool) {
	t.Helper()
	ri := r.Resource(helmReleaseGVR).Namespace(snapNS)
	hr, err := ri.Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get HelmRelease %s: %v", name, err)
	}
	ready, status := "True", "deployed"
	if !ok {
		ready, status = "False", "failed"
	}
	revision, _ := helmReleaseRevision(hr)
	hr.Object["status"] = map[string]any{
		"lastHandledForceAt": hr.GetAnnotations()["reconcile.fluxcd.io/forceAt"],
		"history":            []any{map[string]any{"version": revision + 1, "status": status}},
		"conditions":         []any{map[string]any{"type": "Ready", "status": ready, "message": "upgrade " + status}},
	}
	if _, err := ri.Update(context.Background(), hr, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("settle HelmRelease %s: %v", name, err)
	}
}

func editRelease(t *testing.T, r *RestoreJobReconciler, name string, edit func(*unstructured.Unstructured)) {
	t.Helper()
	ri := r.Resource(helmReleaseGVR).Namespace(snapNS)
	hr, err := ri.Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get HelmRelease %s: %v", name, err)
	}
	edit(hr)
	if _, err := ri.Update(context.Background(), hr, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("update HelmRelease %s: %v", name, err)
	}
}

// putDataVolume plays the release recreating a disk's DataVolume and CDI
// taking it to a phase.
func putDataVolume(t *testing.T, r *RestoreJobReconciler, name, phase string) {
	t.Helper()
	ri := r.Resource(dataVolumeGVR).Namespace(snapNS)
	_ = ri.Delete(context.Background(), name, metav1.DeleteOptions{})
	if _, err := ri.Create(context.Background(), &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "cdi.kubevirt.io/v1beta1", "kind": "DataVolume",
		"metadata": map[string]any{"name": name, "namespace": snapNS},
		"status":   map[string]any{"phase": phase},
	}}, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create DataVolume %s: %v", name, err)
	}
}

// ageCondition moves a RestoreJob condition's transition into the past.
func ageCondition(t *testing.T, r *RestoreJobReconciler, condType string, age time.Duration) {
	t.Helper()
	rj := &backupsv1alpha1.RestoreJob{}
	if err := r.Get(context.Background(), client.ObjectKey{Namespace: snapNS, Name: "rj"}, rj); err != nil {
		t.Fatalf("get RestoreJob: %v", err)
	}
	cond := meta.FindStatusCondition(rj.Status.Conditions, condType)
	if cond == nil {
		t.Fatalf("no %s condition in %+v", condType, rj.Status.Conditions)
	}
	cond.LastTransitionTime = metav1.NewTime(time.Now().Add(-age))
	if err := r.Status().Update(context.Background(), rj); err != nil {
		t.Fatalf("age %s: %v", condType, err)
	}
}

func TestSnapshotRestore_VMDiskRevertsInPlace(t *testing.T) {
	backup := snapshotBackup(vmDiskAppKind, "data", volumeSnapshotKind, diskResources("data"))
	objs := append(diskClaim("data"), backup, snapshotRestoreJob("", nil))
	r := newSnapshotRestoreReconciler(objs, readyVolumeSnapshot(true), vmDisk("data", nil), makeUnstructuredHelmRelease("vm-disk-data", snapNS, nil))

	// The claim exists, and nothing says yet that the storage can fill it.
	rj := runSnapshotRestore(t, r, backup, 10)
	if rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseRunning {
		t.Fatalf("phase %q (%s), want Running until the disk is up", rj.Status.Phase, rj.Status.Message)
	}
	assertPreRevertCopyKept(t, r, "data")
	putDataVolume(t, r, "vm-disk-data", "Succeeded")
	if rj = runSnapshotRestore(t, r, backup, 3); rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseRunning {
		t.Fatalf("phase %q (%s), want Running until the release has upgraded", rj.Status.Phase, rj.Status.Message)
	}
	settleRelease(t, r, "vm-disk-data", true)

	rj = runSnapshotRestore(t, r, backup, 3)
	if rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseSucceeded {
		t.Fatalf("phase %q (%s), want Succeeded", rj.Status.Phase, rj.Status.Message)
	}
	if c := meta.FindStatusCondition(rj.Status.Conditions, "Ready"); c == nil || c.Status != metav1.ConditionTrue {
		t.Errorf("Ready condition %+v after the revert, want True", c)
	}

	pvc := &corev1.PersistentVolumeClaim{}
	if err := r.Get(context.Background(), client.ObjectKey{Namespace: snapNS, Name: "vm-disk-data"}, pvc); err != nil {
		t.Fatalf("the disk has no claim after the revert: %v", err)
	}
	if ds := pvc.Spec.DataSource; ds == nil || ds.Kind != volumeSnapshotKind || ds.Name != "bj" {
		t.Errorf("dataSource %+v, want VolumeSnapshot bj", pvc.Spec.DataSource)
	}
	if pvc.Annotations[cdiPopulatedForAnnotation] != "vm-disk-data" {
		t.Errorf("annotations %v, want the claim marked populated for its DataVolume", pvc.Annotations)
	}
	if got := pvc.Spec.Resources.Requests[corev1.ResourceStorage]; got.Cmp(resource.MustParse("12Gi")) != 0 {
		t.Errorf("size %s, want the snapshot's restore size", got.String())
	}
	if pvc.Spec.StorageClassName == nil || *pvc.Spec.StorageClassName != "replicated" {
		t.Errorf("storage class %v, want the recorded one", pvc.Spec.StorageClassName)
	}
	assertPreRevertCopyDropped(t, r, "data")
	if snapHRSuspended(t, r, "vm-disk-data") {
		t.Errorf("the disk's HelmRelease is still suspended")
	}
	if !snapHRForcedUpgrade(t, r, "vm-disk-data") {
		t.Errorf("the disk's HelmRelease was not asked to upgrade, so its DataVolume stays deleted")
	}
}

func TestSnapshotRestore_UnreadySnapshotChangesNothing(t *testing.T) {
	backup := snapshotBackup(vmDiskAppKind, "data", volumeSnapshotKind, diskResources("data"))
	objs := append(diskClaim("data"), backup, snapshotRestoreJob("", nil))
	r := newSnapshotRestoreReconciler(objs, readyVolumeSnapshot(false), makeUnstructuredHelmRelease("vm-disk-data", snapNS, nil))

	rj := runSnapshotRestore(t, r, backup, 5)
	if rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseFailed || !strings.Contains(rj.Status.Message, "nothing was changed") {
		t.Fatalf("job %q %q, want Failed with nothing changed", rj.Status.Phase, rj.Status.Message)
	}
	if snapHRSuspended(t, r, "vm-disk-data") {
		t.Errorf("the disk's HelmRelease was suspended for a restore that could not run")
	}
}

func TestSnapshotRestore_RefusesWhatItDoesNotSupport(t *testing.T) {
	for _, tc := range []struct {
		name   string
		kind   string
		opts   string
		target *corev1.TypedLocalObjectReference
		want   string
	}{
		{name: "a VM under another name", kind: vmInstanceKind, target: &corev1.TypedLocalObjectReference{Kind: vmInstanceKind, Name: "copy"}, want: "not supported"},
		{name: "into another namespace", kind: vmDiskAppKind, opts: `{"targetNamespace":"tenant-other"}`, want: "its own namespace"},
		{name: "a new disk in another namespace", kind: vmDiskAppKind, opts: `{"targetNamespace":"tenant-other"}`,
			target: &corev1.TypedLocalObjectReference{Kind: vmDiskAppKind, Name: "copy"}, want: "its own namespace"},
		{name: "a target of another API group", kind: vmDiskAppKind,
			target: &corev1.TypedLocalObjectReference{APIGroup: new("other.example.org"), Kind: vmDiskAppKind, Name: "data"}, want: `apiGroup "other.example.org"`},
		{name: "a misspelt option", kind: vmDiskAppKind, opts: `{"keepOriginalPvcs":true}`, want: "unknown field"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			objKind := volumeSnapshotKind
			if tc.kind == vmInstanceKind {
				objKind = vmSnapshotKind
			}
			backup := snapshotBackup(tc.kind, "data", objKind, diskResources("data"))
			r := newSnapshotRestoreReconciler([]client.Object{backup, snapshotRestoreJob(tc.opts, tc.target)})
			rj := runSnapshotRestore(t, r, backup, 3)
			if rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseFailed || !strings.Contains(rj.Status.Message, tc.want) {
				t.Fatalf("job %q %q, want Failed containing %q", rj.Status.Phase, rj.Status.Message, tc.want)
			}
		})
	}
}

func vmRevertFixture(t *testing.T) (*RestoreJobReconciler, *backupsv1alpha1.Backup) {
	t.Helper()
	backup := snapshotBackup(vmInstanceKind, "web", vmSnapshotKind, diskResources("root"))
	objs := append(diskClaim("root"), backup, snapshotRestoreJob("", nil))
	r := newSnapshotRestoreReconciler(objs, readyVMSnapshot(), vmInstanceApp("web", "root"),
		virtualMachine("vm-instance-web", "RerunOnFailure", "root"),
		makeUnstructuredHelmRelease("vm-instance-web", snapNS, nil),
		makeUnstructuredHelmRelease("vm-disk-root", snapNS, nil))
	return r, backup
}

func getVMRestore(t *testing.T, r *RestoreJobReconciler) *unstructured.Unstructured {
	t.Helper()
	vmr, err := r.Resource(vmRestoreGVR).Namespace(snapNS).Get(context.Background(), "rj", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("VirtualMachineRestore not created: %v", err)
	}
	return vmr
}

func TestSnapshotRestore_VMInstanceRevertsInPlace(t *testing.T) {
	r, backup := vmRevertFixture(t)
	before, _ := r.Resource(virtualMachineGVR).Namespace(snapNS).Get(context.Background(), "vm-instance-web", metav1.GetOptions{})

	rj := runSnapshotRestore(t, r, backup, 10)
	if rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseRunning {
		t.Fatalf("phase %q (%s), want Running", rj.Status.Phase, rj.Status.Message)
	}
	vmr := getVMRestore(t, r)
	for path, want := range map[string]string{
		"spec.virtualMachineSnapshotName": "bj",
		"spec.target.name":                "vm-instance-web",
		"spec.volumeRestorePolicy":        "InPlace",
		"spec.volumeOwnershipPolicy":      "None",
	} {
		if got, _, _ := unstructured.NestedString(vmr.Object, strings.Split(path, ".")...); got != want {
			t.Errorf("%s = %q, want %q", path, got, want)
		}
	}
	vm, _ := r.Resource(virtualMachineGVR).Namespace(snapNS).Get(context.Background(), "vm-instance-web", metav1.GetOptions{})
	if s, _, _ := unstructured.NestedString(vm.Object, "spec", "runStrategy"); s != "Halted" {
		t.Errorf("VM runStrategy %q during the revert, want Halted", s)
	}
	if !snapHRSuspended(t, r, "vm-instance-web") || !snapHRSuspended(t, r, "vm-disk-root") {
		t.Errorf("releases not suspended during the revert")
	}

	completeVMRestore(t, r)
	runSnapshotRestore(t, r, backup, 3)
	pvc := &corev1.PersistentVolumeClaim{}
	_ = r.Get(context.Background(), client.ObjectKey{Namespace: snapNS, Name: "vm-disk-root"}, pvc)
	if pvc.Annotations[cdiPopulatedForAnnotation] != "vm-disk-root" {
		t.Errorf("restored claim annotations %v, want it marked populated for its DataVolume", pvc.Annotations)
	}
	// The VM's chart cannot render before the disk's DataVolume exists.
	if !snapHRForcedUpgrade(t, r, "vm-disk-root") || snapHRForcedUpgrade(t, r, "vm-instance-web") || !snapHRSuspended(t, r, "vm-instance-web") {
		t.Errorf("want the disk's release upgraded before the VM's is resumed")
	}
	settleRelease(t, r, "vm-disk-root", true)
	putDataVolume(t, r, "vm-disk-root", "Succeeded")
	rj = runSnapshotRestore(t, r, backup, 3)
	if rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseRunning {
		t.Fatalf("phase %q (%s), want Running until the VM's release has upgraded", rj.Status.Phase, rj.Status.Message)
	}
	if snapHRSuspended(t, r, "vm-instance-web") || !snapHRForcedUpgrade(t, r, "vm-instance-web") {
		t.Errorf("the VM's release was not resumed and upgraded")
	}
	assertPreRevertCopyKept(t, r, "root")
	settleRelease(t, r, "vm-instance-web", true)

	rj = runSnapshotRestore(t, r, backup, 3)
	if rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseSucceeded {
		t.Fatalf("phase %q (%s), want Succeeded", rj.Status.Phase, rj.Status.Message)
	}
	vm, _ = r.Resource(virtualMachineGVR).Namespace(snapNS).Get(context.Background(), "vm-instance-web", metav1.GetOptions{})
	if !equality.Semantic.DeepEqual(vm.Object["spec"], before.Object["spec"]) {
		t.Errorf("VM spec after the revert %v, want the one from before it %v", vm.Object["spec"], before.Object["spec"])
	}
	if _, ok := vm.GetAnnotations()[preRevertVMSpecAnnotation]; ok {
		t.Errorf("the kept spec outlived the revert")
	}
	assertPreRevertCopyDropped(t, r, "root")
}

// completeVMRestore plays KubeVirt: the claims come back under their names,
// and the VM's spec becomes the snapshot's, halted.
func completeVMRestore(t *testing.T, r *RestoreJobReconciler) {
	t.Helper()
	ctx := context.Background()
	if err := r.Create(ctx, &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "vm-disk-root", Namespace: snapNS}}); err != nil {
		t.Fatalf("create restored claim: %v", err)
	}
	vm, err := r.Resource(virtualMachineGVR).Namespace(snapNS).Get(ctx, "vm-instance-web", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get VM: %v", err)
	}
	vm.Object["spec"] = map[string]any{"runStrategy": "Halted", "template": map[string]any{"metadata": map[string]any{"annotations": map[string]any{"from": "the snapshot"}}}}
	if _, err := r.Resource(virtualMachineGVR).Namespace(snapNS).Update(ctx, vm, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("restore VM spec: %v", err)
	}
	vmr := getVMRestore(t, r)
	vmr.Object["status"] = map[string]any{"complete": true}
	if _, err := r.Resource(vmRestoreGVR).Namespace(snapNS).Update(ctx, vmr, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("complete VirtualMachineRestore: %v", err)
	}
}

func TestSnapshotRestore_VMRestoreFailureNamesLeftovers(t *testing.T) {
	r, backup := vmRevertFixture(t)
	runSnapshotRestore(t, r, backup, 10)
	vmr := getVMRestore(t, r)
	vmr.Object["status"] = map[string]any{"conditions": []any{
		map[string]any{"type": "Failure", "status": "True", "reason": "VolumeSnapshot missing"},
	}}
	if _, err := r.Resource(vmRestoreGVR).Namespace(snapNS).Update(context.Background(), vmr, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("fail VirtualMachineRestore: %v", err)
	}

	rj := runSnapshotRestore(t, r, backup, 3)
	if rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseFailed {
		t.Fatalf("phase %q, want Failed", rj.Status.Phase)
	}
	for _, want := range []string{"VolumeSnapshot missing", "suspended HelmRelease", "vm-disk-root-orig-"} {
		if !strings.Contains(rj.Status.Message, want) {
			t.Errorf("message %q does not mention %q", rj.Status.Message, want)
		}
	}
	if strings.Contains(rj.Status.Message, "Velero") {
		t.Errorf("message %q speaks of Velero", rj.Status.Message)
	}
	// The copy the message names is the way back, so a failed revert keeps it.
	assertPreRevertCopyKept(t, r, "root")
	// KubeVirt lets no other restore of the VM start while this one exists.
	if _, err := r.Resource(vmRestoreGVR).Namespace(snapNS).Get(context.Background(), "rj", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("the failed VirtualMachineRestore was kept: %v", err)
	}
}

func TestCleanupSnapshotRestore(t *testing.T) {
	r, backup := vmRevertFixture(t)
	runSnapshotRestore(t, r, backup, 10)
	rj := &backupsv1alpha1.RestoreJob{}
	_ = r.Get(context.Background(), client.ObjectKey{Namespace: snapNS, Name: "rj"}, rj)
	if err := r.cleanupSnapshotRestore(context.Background(), rj); err != nil {
		t.Fatalf("cleanupSnapshotRestore: %v", err)
	}
	if _, err := r.Resource(vmRestoreGVR).Namespace(snapNS).Get(context.Background(), "rj", metav1.GetOptions{}); err == nil {
		t.Fatalf("the VirtualMachineRestore of a deleted RestoreJob was kept")
	}
}

func origClaimName(disk string) string { return vmDiskNamePrefix + disk + "-orig-" + shortHash("rj") }

func getPV(t *testing.T, r *RestoreJobReconciler, disk string) *corev1.PersistentVolume {
	t.Helper()
	pv := &corev1.PersistentVolume{}
	if err := r.Get(context.Background(), client.ObjectKey{Name: "pv-" + disk}, pv); err != nil {
		t.Fatalf("get PV of %s: %v", disk, err)
	}
	return pv
}

// assertPreRevertCopyDropped checks that the claim kept aside during the
// revert is gone and its PV is back on the policy it had, so the PV
// controller reclaims the volume instead of leaving it on Retain for good.
func assertPreRevertCopyDropped(t *testing.T, r *RestoreJobReconciler, disk string) {
	t.Helper()
	err := r.Get(context.Background(), client.ObjectKey{Namespace: snapNS, Name: origClaimName(disk)}, &corev1.PersistentVolumeClaim{})
	if !apierrors.IsNotFound(err) {
		t.Errorf("the claim kept aside during the revert outlived its success: %v", err)
	}
	pv := getPV(t, r, disk)
	if pv.Spec.PersistentVolumeReclaimPolicy != corev1.PersistentVolumeReclaimDelete {
		t.Errorf("PV of %s left on %s, want its original Delete", disk, pv.Spec.PersistentVolumeReclaimPolicy)
	}
	if _, ok := pv.Annotations[originalReclaimPolicyAnnotation]; ok {
		t.Errorf("PV of %s still records an original policy: %v", disk, pv.Annotations)
	}
}

func assertPreRevertCopyKept(t *testing.T, r *RestoreJobReconciler, disk string) {
	t.Helper()
	if err := r.Get(context.Background(), client.ObjectKey{Namespace: snapNS, Name: origClaimName(disk)}, &corev1.PersistentVolumeClaim{}); err != nil {
		t.Errorf("the claim kept aside during the revert is gone: %v", err)
	}
	if pv := getPV(t, r, disk); pv.Spec.PersistentVolumeReclaimPolicy != corev1.PersistentVolumeReclaimRetain {
		t.Errorf("PV of the kept copy on %s, want Retain", pv.Spec.PersistentVolumeReclaimPolicy)
	}
}

func TestSnapshotRestore_ExplicitKeepOriginalPVCKeepsTheCopy(t *testing.T) {
	backup := snapshotBackup(vmDiskAppKind, "data", volumeSnapshotKind, diskResources("data"))
	objs := append(diskClaim("data"), backup, snapshotRestoreJob(`{"keepOriginalPVC":true}`, nil))
	r := newSnapshotRestoreReconciler(objs, readyVolumeSnapshot(true), vmDisk("data", nil), makeUnstructuredHelmRelease("vm-disk-data", snapNS, nil))

	runSnapshotRestore(t, r, backup, 10)
	settleRelease(t, r, "vm-disk-data", true)
	putDataVolume(t, r, "vm-disk-data", "Succeeded")
	rj := runSnapshotRestore(t, r, backup, 3)
	if rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseSucceeded {
		t.Fatalf("phase %q (%s), want Succeeded", rj.Status.Phase, rj.Status.Message)
	}
	assertPreRevertCopyKept(t, r, "data")
}

// keptCopy is the state a revert's preparation leaves: the old claim under
// its -orig name, its PV moved to Retain with the old policy recorded.
func keptCopy(disk, uid string) []client.Object {
	objs := diskClaim(disk)
	pvc := objs[0].(*corev1.PersistentVolumeClaim)
	pvc.Name = origClaimName(disk)
	pvc.Annotations = map[string]string{
		originalReclaimPolicyAnnotation: string(corev1.PersistentVolumeReclaimDelete),
		origPVCRestoreJobUIDAnnotation:  uid,
	}
	pv := objs[1].(*corev1.PersistentVolume)
	pv.Annotations = map[string]string{originalReclaimPolicyAnnotation: string(corev1.PersistentVolumeReclaimDelete)}
	pv.Spec.PersistentVolumeReclaimPolicy = corev1.PersistentVolumeReclaimRetain
	pv.Spec.ClaimRef.Name = pvc.Name
	return objs
}

func TestDropPreRevertCopies_LeavesAForeignCopy(t *testing.T) {
	backup := snapshotBackup(vmDiskAppKind, "data", volumeSnapshotKind, diskResources("data"))
	rj := snapshotRestoreJob("", nil)
	r := newSnapshotRestoreReconciler(append(keptCopy("data", "another-restore"), backup, rj))

	if res, err := r.dropPreRevertCopies(context.Background(), rj, backup, backup.Status.UnderlyingResources, RestoreOptions{}); err != nil || !res.IsZero() {
		t.Fatalf("dropPreRevertCopies = %v, %v", res, err)
	}
	assertPreRevertCopyKept(t, r, "data")
}

func TestDropPreRevertCopies_ResumesAndRepeats(t *testing.T) {
	backup := snapshotBackup(vmDiskAppKind, "data", volumeSnapshotKind, diskResources("data"))
	rj := snapshotRestoreJob("", nil)
	objs := keptCopy("data", snapRestoreUID)
	// A pass that crashed after giving the PV its policy back but before
	// deleting the claim.
	pv := objs[1].(*corev1.PersistentVolume)
	pv.Spec.PersistentVolumeReclaimPolicy = corev1.PersistentVolumeReclaimDelete
	pv.Annotations = nil
	r := newSnapshotRestoreReconciler(append(objs, backup, rj))

	for pass := range 3 {
		if res, err := r.dropPreRevertCopies(context.Background(), rj, backup, backup.Status.UnderlyingResources, RestoreOptions{}); err != nil || !res.IsZero() {
			t.Fatalf("pass %d: dropPreRevertCopies = %v, %v", pass, res, err)
		}
		assertPreRevertCopyDropped(t, r, "data")
	}
}

func TestDropPreRevertCopies_LeavesAPVBoundElsewhere(t *testing.T) {
	backup := snapshotBackup(vmDiskAppKind, "data", volumeSnapshotKind, diskResources("data"))
	rj := snapshotRestoreJob("", nil)
	objs := keptCopy("data", snapRestoreUID)
	objs[1].(*corev1.PersistentVolume).Spec.ClaimRef.Name = "someone-else"
	r := newSnapshotRestoreReconciler(append(objs, backup, rj))

	if res, err := r.dropPreRevertCopies(context.Background(), rj, backup, backup.Status.UnderlyingResources, RestoreOptions{}); err != nil || !res.IsZero() {
		t.Fatalf("dropPreRevertCopies = %v, %v", res, err)
	}
	if pv := getPV(t, r, "data"); pv.Spec.PersistentVolumeReclaimPolicy != corev1.PersistentVolumeReclaimRetain {
		t.Errorf("a PV bound to another claim was switched to %s", pv.Spec.PersistentVolumeReclaimPolicy)
	}
}

func TestReconcileRestoreJob_SnapshotNeedsNoBucketCredentials(t *testing.T) {
	backup := snapshotBackup(vmDiskAppKind, "data", volumeSnapshotKind, diskResources("data"))
	r := newSnapshotRestoreReconciler(append(diskClaim("data"), backup, snapshotRestoreJob("", nil)), readyVolumeSnapshot(true), vmDisk("data", nil),
		makeUnstructuredHelmRelease("vm-disk-data", snapNS, nil))
	r.CredentialsConfig = missingCredentials

	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKey{Namespace: snapNS, Name: "rj"}}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	rj := &backupsv1alpha1.RestoreJob{}
	if err := r.Get(context.Background(), client.ObjectKey{Namespace: snapNS, Name: "rj"}, rj); err != nil {
		t.Fatalf("get RestoreJob: %v", err)
	}
	if rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseRunning {
		t.Fatalf("restore held without bucket credentials: %+v", rj.Status)
	}
}

// A snapshot deleted and taken again under the same name holds other data
// than the Backup says.
func TestSnapshotRestore_RefusesASnapshotReplacedUnderItsName(t *testing.T) {
	replaced := func(u *unstructured.Unstructured) *unstructured.Unstructured {
		u.SetUID("another-snap-uid")
		return u
	}
	disk := snapshotBackup(vmDiskAppKind, "data", volumeSnapshotKind, diskResources("data"))
	vm := snapshotBackup(vmInstanceKind, "web", vmSnapshotKind, diskResources("root"))
	for _, tc := range []struct {
		name   string
		backup *backupsv1alpha1.Backup
		target *corev1.TypedLocalObjectReference
		snap   *unstructured.Unstructured
	}{
		{name: "disk", backup: disk, snap: replaced(readyVolumeSnapshot(true))},
		{name: "new disk", backup: disk, target: newDiskTarget, snap: replaced(readyVolumeSnapshot(true))},
		{name: "VM", backup: vm, snap: replaced(readyVMSnapshot())},
	} {
		t.Run(tc.name, func(t *testing.T) {
			objs := append(diskClaim("data"), diskClaim("root")...)
			r := newSnapshotRestoreReconciler(append(objs, tc.backup, snapshotRestoreJob("", tc.target)), tc.snap,
				virtualMachine("vm-instance-web", "Always"), makeUnstructuredHelmRelease("vm-instance-web", snapNS, nil),
				makeUnstructuredHelmRelease("vm-disk-root", snapNS, nil), makeUnstructuredHelmRelease("vm-disk-data", snapNS, nil))
			rj := runSnapshotRestore(t, r, tc.backup, 5)
			if rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseFailed || !strings.Contains(rj.Status.Message, "replaced under the same name") ||
				!strings.Contains(rj.Status.Message, "nothing was changed") {
				t.Fatalf("job %q %q, want Failed with nothing changed", rj.Status.Phase, rj.Status.Message)
			}
		})
	}
}

// launcherPod is a running virt-launcher of a VM with the given disks.
func launcherPod(name, vm string, disks ...string) *corev1.Pod {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: snapNS,
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "kubevirt.io/v1", Kind: "VirtualMachineInstance", Name: vm, UID: "vmi"}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	for _, d := range disks {
		pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{Name: d, VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: vmDiskNamePrefix + d}}})
	}
	return pod
}

func TestSnapshotRestore_RefusesAnApplicationThatChanged(t *testing.T) {
	hotplug := launcherPod("hp-volume-root", "", "root")
	hotplug.OwnerReferences = []metav1.OwnerReference{{APIVersion: "v1", Kind: "Pod", Name: "virt-launcher-web", UID: "launcher"}}
	vm := virtualMachine("vm-instance-web", "Always")
	for _, tc := range []struct {
		name string
		kind string
		dyn  []runtime.Object
		pods []client.Object
		want string
	}{
		{name: "the VMDisk is gone", kind: vmDiskAppKind, want: "VMDisk tenant-root/data does not exist any more"},
		{name: "the VMInstance is gone", kind: vmInstanceKind, dyn: []runtime.Object{vm}, want: "VMInstance tenant-root/web does not exist any more"},
		{name: "the VirtualMachine is gone", kind: vmInstanceKind, dyn: []runtime.Object{vmInstanceApp("web", "root")}, want: "VirtualMachine tenant-root/vm-instance-web"},
		{name: "a disk was detached and another attached", kind: vmInstanceKind, dyn: []runtime.Object{vm, vmInstanceApp("web", "extra")},
			want: "attach vm-disk-root and detach vm-disk-extra"},
		{name: "a disk is in use by another VM", kind: vmInstanceKind, dyn: []runtime.Object{vm, vmInstanceApp("web", "root")},
			pods: []client.Object{launcherPod("virt-launcher-other", "vm-instance-other", "root")}, want: "pod/virt-launcher-other (PVC vm-disk-root)"},
		{name: "its own pods do not count", kind: vmInstanceKind, dyn: []runtime.Object{vm, vmInstanceApp("web", "root")},
			pods: []client.Object{launcherPod("virt-launcher-web", "vm-instance-web"), hotplug}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backup := snapshotBackup(tc.kind, "data", volumeSnapshotKind, diskResources("data"))
			if tc.kind == vmInstanceKind {
				backup = snapshotBackup(tc.kind, "web", vmSnapshotKind, diskResources("root"))
			}
			objs := append(diskClaim("data"), diskClaim("root")...)
			objs = append(append(objs, tc.pods...), backup, snapshotRestoreJob("", nil))
			dyn := append(tc.dyn, makeUnstructuredHelmRelease("vm-instance-web", snapNS, nil),
				makeUnstructuredHelmRelease("vm-disk-root", snapNS, nil), makeUnstructuredHelmRelease("vm-disk-data", snapNS, nil))
			snap := readyVolumeSnapshot(true)
			if tc.kind == vmInstanceKind {
				snap = readyVMSnapshot()
			}
			r := newSnapshotRestoreReconciler(objs, append(dyn, snap)...)

			rj := runSnapshotRestore(t, r, backup, 5)
			if tc.want == "" {
				if rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseRunning {
					t.Fatalf("job %q %q, want Running", rj.Status.Phase, rj.Status.Message)
				}
				return
			}
			if rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseFailed || !strings.Contains(rj.Status.Message, tc.want) ||
				!strings.Contains(rj.Status.Message, "nothing was changed") {
				t.Fatalf("job %q %q, want Failed containing %q with nothing changed", rj.Status.Phase, rj.Status.Message, tc.want)
			}
			for _, hr := range []string{"vm-instance-web", "vm-disk-root", "vm-disk-data"} {
				if snapHRSuspended(t, r, hr) {
					t.Errorf("HelmRelease %s was suspended for a restore that was refused", hr)
				}
			}
		})
	}
}

// KubeVirt creates the target of a restore when it is missing, so a VMInstance
// deleted while its revert prepares must not reach the VirtualMachineRestore.
func TestSnapshotRestore_VMInstanceDeletedDuringPreparation(t *testing.T) {
	r, backup := vmRevertFixture(t)
	vmi := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kubevirt.io/v1", "kind": "VirtualMachineInstance", "metadata": map[string]any{"name": "vm-instance-web", "namespace": snapNS},
	}}
	if _, err := r.Resource(vmiGVR).Namespace(snapNS).Create(context.Background(), vmi, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create VMI: %v", err)
	}
	runSnapshotRestore(t, r, backup, 5)
	if !snapHRSuspended(t, r, "vm-instance-web") {
		t.Fatalf("preparation did not start")
	}
	if err := r.Resource(vmInstanceAppGVR).Namespace(snapNS).Delete(context.Background(), "web", metav1.DeleteOptions{}); err != nil {
		t.Fatalf("delete VMInstance: %v", err)
	}
	if err := r.Resource(vmiGVR).Namespace(snapNS).Delete(context.Background(), "vm-instance-web", metav1.DeleteOptions{}); err != nil {
		t.Fatalf("delete VMI: %v", err)
	}
	rj := runSnapshotRestore(t, r, backup, 5)
	if rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseFailed || !strings.Contains(rj.Status.Message, "does not exist any more") ||
		!strings.Contains(rj.Status.Message, "suspended HelmRelease") {
		t.Fatalf("job %q %q, want Failed naming what preparation left", rj.Status.Phase, rj.Status.Message)
	}
	if _, err := r.Resource(vmRestoreGVR).Namespace(snapNS).Get(context.Background(), "rj", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("a VirtualMachineRestore was created for a VM that is gone: %v", err)
	}
}

// diskRevertFixture is a revert of VMDisk data that has created the claim and
// asked the release to upgrade.
func diskRevertFixture(t *testing.T, mode storagev1.VolumeBindingMode) (*RestoreJobReconciler, *backupsv1alpha1.Backup) {
	t.Helper()
	backup := snapshotBackup(vmDiskAppKind, "data", volumeSnapshotKind, diskResources("data"))
	sc := &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "replicated"}, Provisioner: csiDriver, VolumeBindingMode: &mode}
	r := newSnapshotRestoreReconciler(append(diskClaim("data"), sc, backup, snapshotRestoreJob("", nil)), readyVolumeSnapshot(true), vmDisk("data", nil),
		makeUnstructuredHelmRelease("vm-disk-data", snapNS, nil))
	runSnapshotRestore(t, r, backup, 10)
	return r, backup
}

func TestSnapshotRestore_DiskThatDoesNotComeUpKeepsTheCopy(t *testing.T) {
	for _, tc := range []struct {
		name  string
		act   func(t *testing.T, r *RestoreJobReconciler)
		phase backupsv1alpha1.RestoreJobPhase
		want  string
	}{
		{name: "an upgrade attempt fails", act: func(t *testing.T, r *RestoreJobReconciler) {
			settleRelease(t, r, "vm-disk-data", false)
		}, phase: backupsv1alpha1.RestoreJobPhaseRunning},
		{name: "the upgrade keeps failing", act: func(t *testing.T, r *RestoreJobReconciler) {
			settleRelease(t, r, "vm-disk-data", false)
			ageCondition(t, r, restoreCondDataRestored, revertCompletionDeadline+time.Minute)
		}, phase: backupsv1alpha1.RestoreJobPhaseFailed, want: "HelmRelease vm-disk-data failed to upgrade"},
		{name: "helm-controller gives the release up", act: func(t *testing.T, r *RestoreJobReconciler) {
			settleRelease(t, r, "vm-disk-data", false)
			editRelease(t, r, "vm-disk-data", func(hr *unstructured.Unstructured) {
				conds, _, _ := unstructured.NestedSlice(hr.Object, "status", "conditions")
				_ = unstructured.SetNestedSlice(hr.Object, append(conds, map[string]any{"type": "Stalled", "status": "True"}), "status", "conditions")
			})
		}, phase: backupsv1alpha1.RestoreJobPhaseFailed, want: "HelmRelease vm-disk-data failed to upgrade"},
		{name: "the release cannot be resumed", act: func(t *testing.T, r *RestoreJobReconciler) {
			editRelease(t, r, "vm-disk-data", func(hr *unstructured.Unstructured) {
				_ = unstructured.SetNestedField(hr.Object, true, "spec", "suspend")
			})
			r.Interface.(*dynamicfake.FakeDynamicClient).PrependReactor("update", "helmreleases", func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, errors.New("apiserver is away")
			})
			ageCondition(t, r, restoreCondDataRestored, revertCompletionDeadline+time.Minute)
		}, phase: backupsv1alpha1.RestoreJobPhaseFailed, want: "HelmRelease vm-disk-data could not be resumed"},
		{name: "the claim is still being provisioned", act: func(t *testing.T, r *RestoreJobReconciler) {
			settleRelease(t, r, "vm-disk-data", true)
			putDataVolume(t, r, "vm-disk-data", "PendingPopulation")
		}, phase: backupsv1alpha1.RestoreJobPhaseRunning},
		{name: "the claim is never provisioned", act: func(t *testing.T, r *RestoreJobReconciler) {
			settleRelease(t, r, "vm-disk-data", true)
			putDataVolume(t, r, "vm-disk-data", "PendingPopulation")
			ageCondition(t, r, restoreCondDataRestored, revertCompletionDeadline+time.Minute)
		}, phase: backupsv1alpha1.RestoreJobPhaseFailed, want: `DataVolume vm-disk-data is in phase "PendingPopulation"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, backup := diskRevertFixture(t, storagev1.VolumeBindingImmediate)
			tc.act(t, r)
			rj := runSnapshotRestore(t, r, backup, 3)
			if rj.Status.Phase != tc.phase || !strings.Contains(rj.Status.Message, tc.want) {
				t.Fatalf("job %q %q, want %s containing %q", rj.Status.Phase, rj.Status.Message, tc.phase, tc.want)
			}
			if tc.phase == backupsv1alpha1.RestoreJobPhaseFailed && !strings.Contains(rj.Status.Message, origClaimName("data")) {
				t.Errorf("message %q does not name the kept copy", rj.Status.Message)
			}
			assertPreRevertCopyKept(t, r, "data")
		})
	}
}

// Nothing uses a VMDisk while it is reverted, so a claim of a first-consumer
// class is not provisioned before the job ends: the old data is all there is.
func TestSnapshotRestore_DiskOnFirstConsumerClassKeepsTheCopy(t *testing.T) {
	r, backup := diskRevertFixture(t, storagev1.VolumeBindingWaitForFirstConsumer)
	settleRelease(t, r, "vm-disk-data", true)
	putDataVolume(t, r, "vm-disk-data", "WaitForFirstConsumer")
	rj := runSnapshotRestore(t, r, backup, 3)
	if rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseSucceeded {
		t.Fatalf("phase %q (%s), want Succeeded", rj.Status.Phase, rj.Status.Message)
	}
	if c := meta.FindStatusCondition(rj.Status.Conditions, "Ready"); c == nil || !strings.Contains(c.Message, "-orig-"+shortHash("rj")) {
		t.Errorf("Ready condition %+v, want it to name the kept copy", c)
	}
	assertPreRevertCopyKept(t, r, "data")
}

// KubeVirt reports Failure only for a target that does not become ready and
// retries everything else, so its restore can stay unfinished for good.
func TestSnapshotRestore_VMRestoreDeadline(t *testing.T) {
	r, backup := vmRevertFixture(t)
	runSnapshotRestore(t, r, backup, 10)
	vmr := getVMRestore(t, r)
	vmr.Object["status"] = map[string]any{"conditions": []any{
		map[string]any{"type": "Progressing", "status": "False", "reason": "PVC tenant-root/vm-disk-root in status Lost"},
	}}
	vmr.SetCreationTimestamp(metav1.NewTime(time.Now().Add(-vmRestoreDeadline - time.Minute)))
	if _, err := r.Resource(vmRestoreGVR).Namespace(snapNS).Update(context.Background(), vmr, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("age VirtualMachineRestore: %v", err)
	}
	rj := runSnapshotRestore(t, r, backup, 3)
	if rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseFailed {
		t.Fatalf("phase %q, want Failed past the deadline", rj.Status.Phase)
	}
	for _, want := range []string{"not complete within", "in status Lost", "suspended HelmRelease", origClaimName("root")} {
		if !strings.Contains(rj.Status.Message, want) {
			t.Errorf("message %q does not mention %q", rj.Status.Message, want)
		}
	}
	if _, err := r.Resource(vmRestoreGVR).Namespace(snapNS).Get(context.Background(), "rj", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("the unfinished VirtualMachineRestore was kept: %v", err)
	}
}

func TestStashVMSpec(t *testing.T) {
	const earlier = `{"runStrategy":"Always"}`
	for _, tc := range []struct {
		name      string
		suspended bool
		want      string
	}{
		{name: "an earlier revert failed and left the VM halted", suspended: true, want: "Always"},
		{name: "the VM was recovered since", want: "Halted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vm := virtualMachine("vm-instance-web", "Halted")
			vm.SetAnnotations(map[string]string{preRevertVMSpecAnnotation: earlier})
			hr := makeUnstructuredHelmRelease("vm-instance-web", snapNS, nil)
			_ = unstructured.SetNestedField(hr.Object, tc.suspended, "spec", "suspend")
			r := newSnapshotRestoreReconciler(nil, vm, hr)
			if err := r.stashVMSpec(context.Background(), snapshotRestoreJob("", nil), snapNS, "vm-instance-web"); err != nil {
				t.Fatalf("stashVMSpec: %v", err)
			}
			got, err := r.restoreVMSpec(context.Background(), snapNS, "vm-instance-web")
			if err != nil || got != tc.want {
				t.Fatalf("run strategy restored %q, %v, want %q", got, err, tc.want)
			}
		})
	}
}

func TestSnapshotRestore_SuspendedReleases(t *testing.T) {
	for _, tc := range []struct {
		name      string
		release   string
		byRestore bool
	}{
		{name: "an administrator suspended the VM's release", release: "vm-instance-web"},
		{name: "an administrator suspended a disk's release", release: "vm-disk-root"},
		{name: "an earlier restore failed and left it suspended", release: "vm-instance-web", byRestore: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, backup := vmRevertFixture(t)
			ctx := context.Background()
			if tc.byRestore {
				if err := r.suspendHelmRelease(ctx, snapNS, tc.release); err != nil {
					t.Fatal(err)
				}
			} else if err := r.setHelmReleaseSuspended(ctx, snapNS, tc.release, true); err != nil {
				t.Fatal(err)
			}
			rj := runSnapshotRestore(t, r, backup, 5)
			if tc.byRestore {
				if rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseRunning {
					t.Fatalf("job %q %q, want Running", rj.Status.Phase, rj.Status.Message)
				}
				return
			}
			if rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseFailed || !strings.Contains(rj.Status.Message, "HelmRelease tenant-root/"+tc.release+" is suspended") {
				t.Fatalf("job %q %q, want Failed naming the suspended release", rj.Status.Phase, rj.Status.Message)
			}
			if !snapHRSuspended(t, r, tc.release) {
				t.Errorf("HelmRelease %s was resumed", tc.release)
			}
		})
	}

	// The mark goes with the suspension, or a later one would read as ours.
	r := newSnapshotRestoreReconciler(nil, makeUnstructuredHelmRelease("vm-disk-root", snapNS, nil))
	for _, step := range []func() error{
		func() error { return r.suspendHelmRelease(context.Background(), snapNS, "vm-disk-root") },
		func() error { return r.setHelmReleaseSuspended(context.Background(), snapNS, "vm-disk-root", false) },
		func() error { return r.setHelmReleaseSuspended(context.Background(), snapNS, "vm-disk-root", true) },
	} {
		if err := step(); err != nil {
			t.Fatal(err)
		}
	}
	if held, err := r.releaseHeldByOthers(context.Background(), snapNS, "vm-disk-root"); err != nil || held == "" {
		t.Errorf("held = %q, %v, want a suspension made after the resume to count as someone else's", held, err)
	}
}

// deleteRestoreJob deletes the job as its author would and runs the
// controller once on it. It returns the job if its finalizer kept it.
func deleteRestoreJob(t *testing.T, r *RestoreJobReconciler) (*backupsv1alpha1.RestoreJob, error) {
	t.Helper()
	ctx, key := context.Background(), client.ObjectKey{Namespace: snapNS, Name: "rj"}
	rj := &backupsv1alpha1.RestoreJob{}
	if err := r.Get(ctx, key, rj); err != nil {
		t.Fatalf("get RestoreJob: %v", err)
	}
	if rj.DeletionTimestamp.IsZero() {
		rj.Finalizers = []string{restoreJobFinalizer}
		if err := r.Update(ctx, rj); err != nil {
			t.Fatalf("add finalizer: %v", err)
		}
		if err := r.Delete(ctx, rj); err != nil {
			t.Fatalf("delete RestoreJob: %v", err)
		}
	}
	_, reconcileErr := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	if err := r.Get(ctx, key, rj); apierrors.IsNotFound(err) {
		return nil, reconcileErr
	} else if err != nil {
		t.Fatalf("get RestoreJob: %v", err)
	}
	return rj, reconcileErr
}

// lastEvent returns the newest event that names a reason.
func lastEvent(r *RestoreJobReconciler, reason string) string {
	last := ""
	for {
		select {
		case e := <-r.Recorder.(*record.FakeRecorder).Events:
			if strings.Contains(e, reason) {
				last = e
			}
		default:
			return last
		}
	}
}

func TestSnapshotRestore_DeletedWhileTheVMShutsDown(t *testing.T) {
	r, backup := vmRevertFixture(t)
	ctx := context.Background()
	before, _ := r.Resource(virtualMachineGVR).Namespace(snapNS).Get(ctx, "vm-instance-web", metav1.GetOptions{})
	putDataVolume(t, r, "vm-disk-root", "Succeeded")
	if _, err := r.Resource(vmiGVR).Namespace(snapNS).Create(ctx, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kubevirt.io/v1", "kind": "VirtualMachineInstance", "metadata": map[string]any{"name": "vm-instance-web", "namespace": snapNS},
	}}, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create VMI: %v", err)
	}
	runSnapshotRestore(t, r, backup, 5)
	if !snapHRSuspended(t, r, "vm-instance-web") || !snapHRSuspended(t, r, "vm-disk-root") {
		t.Fatalf("preparation did not start")
	}

	if rj, err := deleteRestoreJob(t, r); err != nil || rj != nil {
		t.Fatalf("job kept: %v, %v", rj != nil, err)
	}
	vm, _ := r.Resource(virtualMachineGVR).Namespace(snapNS).Get(ctx, "vm-instance-web", metav1.GetOptions{})
	if !equality.Semantic.DeepEqual(vm.Object["spec"], before.Object["spec"]) || vm.GetAnnotations()[preRevertVMSpecAnnotation] != "" {
		t.Errorf("VM left as %v %v, want it back as it was", vm.GetAnnotations(), vm.Object["spec"])
	}
	if snapHRSuspended(t, r, "vm-instance-web") || snapHRSuspended(t, r, "vm-disk-root") {
		t.Errorf("releases left suspended")
	}
	if e := lastEvent(r, "RestoreInterrupted"); !strings.Contains(e, "back as it was") {
		t.Errorf("event %q", e)
	}
}

func TestSnapshotRestore_DeletedWhileKubeVirtRestores(t *testing.T) {
	for _, backupGone := range []bool{false, true} {
		t.Run(fmt.Sprintf("backup gone %v", backupGone), func(t *testing.T) {
			r, backup := vmRevertFixture(t)
			ctx := context.Background()
			runSnapshotRestore(t, r, backup, 10)
			getVMRestore(t, r)
			want := []string{"Warning", origClaimName("root"), "suspended HelmRelease", "vm-instance-web is halted", preRevertVMSpecAnnotation}
			if backupGone {
				if err := r.Delete(ctx, backup); err != nil {
					t.Fatalf("delete Backup: %v", err)
				}
				want = []string{"Warning", "*-orig-" + shortHash("rj")}
			}

			refuse := true
			r.Interface.(*dynamicfake.FakeDynamicClient).PrependReactor("delete", "virtualmachinerestores", func(k8stesting.Action) (bool, runtime.Object, error) {
				return refuse, nil, errors.New("apiserver is away")
			})
			if rj, err := deleteRestoreJob(t, r); err == nil || rj == nil {
				t.Fatalf("job kept = %v, %v; want it kept until the VirtualMachineRestore is deleted", rj != nil, err)
			}
			refuse = false
			if rj, err := deleteRestoreJob(t, r); err != nil || rj != nil {
				t.Fatalf("job kept = %v, %v", rj != nil, err)
			}
			if _, err := r.Resource(vmRestoreGVR).Namespace(snapNS).Get(ctx, "rj", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
				t.Errorf("VirtualMachineRestore outlived the job: %v", err)
			}
			// A release resumed now would provision an empty disk.
			if !snapHRSuspended(t, r, "vm-disk-root") {
				t.Errorf("HelmRelease resumed after its disk was moved aside")
			}
			e := lastEvent(r, "RestoreInterrupted")
			for _, w := range want {
				if !strings.Contains(e, w) {
					t.Errorf("event %q does not mention %q", e, w)
				}
			}
		})
	}
}

func TestSnapshotRestore_SpecEditedAfterTheStart(t *testing.T) {
	r, backup := vmRevertFixture(t)
	runSnapshotRestore(t, r, backup, 10)
	getVMRestore(t, r)
	rj := &backupsv1alpha1.RestoreJob{}
	if err := r.Get(context.Background(), client.ObjectKey{Namespace: snapNS, Name: "rj"}, rj); err != nil {
		t.Fatalf("get RestoreJob: %v", err)
	}
	rj.Generation++
	if err := r.Update(context.Background(), rj); err != nil {
		t.Fatalf("edit RestoreJob: %v", err)
	}
	rj = runSnapshotRestore(t, r, backup, 3)
	if rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseFailed || !strings.Contains(rj.Status.Message, "edited after the restore had started") ||
		!strings.Contains(rj.Status.Message, "Backup bk into VMInstance web") {
		t.Fatalf("job %q %q, want Failed naming what it was restoring", rj.Status.Phase, rj.Status.Message)
	}
	if _, err := r.Resource(vmRestoreGVR).Namespace(snapNS).Get(context.Background(), "rj", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("the VirtualMachineRestore was kept: %v", err)
	}
}

func TestSnapshotRestore_WaitsForARunningBackupJob(t *testing.T) {
	started := metav1.Now()
	for _, tc := range []struct {
		name  string
		app   string
		at    *metav1.Time
		phase backupsv1alpha1.BackupJobPhase
		age   time.Duration
		want  backupsv1alpha1.RestoreJobPhase
	}{
		{name: "running", app: "web", at: &started, phase: backupsv1alpha1.BackupJobPhaseRunning, want: backupsv1alpha1.RestoreJobPhasePending},
		{name: "running for too long", app: "web", at: &started, phase: backupsv1alpha1.BackupJobPhaseRunning, age: restorePreparationDeadline + time.Minute, want: backupsv1alpha1.RestoreJobPhaseFailed},
		{name: "not started", app: "web", phase: backupsv1alpha1.BackupJobPhasePending, want: backupsv1alpha1.RestoreJobPhaseRunning},
		{name: "finished", app: "web", at: &started, phase: backupsv1alpha1.BackupJobPhaseSucceeded, want: backupsv1alpha1.RestoreJobPhaseRunning},
		{name: "of another VM", app: "db", at: &started, phase: backupsv1alpha1.BackupJobPhaseRunning, want: backupsv1alpha1.RestoreJobPhaseRunning},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, backup := vmRevertFixture(t)
			ctx := context.Background()
			job := snapshotBackupJob(vmInstanceKind, tc.app)
			job.Status.StartedAt, job.Status.Phase = tc.at, tc.phase
			if err := r.Create(ctx, job); err != nil {
				t.Fatalf("create BackupJob: %v", err)
			}
			rj := &backupsv1alpha1.RestoreJob{}
			_ = r.Get(ctx, client.ObjectKey{Namespace: snapNS, Name: "rj"}, rj)
			rj.CreationTimestamp = metav1.NewTime(time.Now().Add(-tc.age))
			if err := r.Update(ctx, rj); err != nil {
				t.Fatalf("age RestoreJob: %v", err)
			}
			if rj = runSnapshotRestore(t, r, backup, 1); rj.Status.Phase != tc.want {
				t.Fatalf("phase %q (%s), want %q", rj.Status.Phase, rj.Status.Message, tc.want)
			}
			if tc.want != backupsv1alpha1.RestoreJobPhaseRunning && snapHRSuspended(t, r, "vm-instance-web") {
				t.Errorf("preparation started under the BackupJob")
			}
			if tc.want != backupsv1alpha1.RestoreJobPhasePending {
				return
			}
			if err := r.Delete(ctx, job); err != nil {
				t.Fatalf("delete BackupJob: %v", err)
			}
			rj = runSnapshotRestore(t, r, backup, 1)
			if c := meta.FindStatusCondition(rj.Status.Conditions, "Ready"); rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseRunning || c != nil {
				t.Errorf("phase %q, Ready %+v once the BackupJob is gone, want Running and no wait left", rj.Status.Phase, c)
			}
		})
	}
}
