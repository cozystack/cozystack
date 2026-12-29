// SPDX-License-Identifier: Apache-2.0
package backupcontroller

import (
	"context"
	"errors"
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
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
)

var newDiskTarget = &corev1.TypedLocalObjectReference{Kind: vmDiskAppKind, Name: "copy"}

// newDiskFixture is a Snapshot Backup of VMDisk data with its claim and
// release, and a RestoreJob into the new VMDisk copy.
func newDiskFixture(extra []client.Object, dyn ...runtime.Object) (*RestoreJobReconciler, *backupsv1alpha1.Backup) {
	backup := snapshotBackup(vmDiskAppKind, "data", volumeSnapshotKind, diskResources("data"))
	objs := append(diskClaim("data"), backup, snapshotRestoreJob("", newDiskTarget.DeepCopy()))
	objs = append(objs, extra...)
	dyn = append(dyn, readyVolumeSnapshot(true), makeUnstructuredHelmRelease("vm-disk-data", snapNS, nil))
	return newSnapshotRestoreReconciler(objs, dyn...), backup
}

func vmDisk(name string, labels map[string]string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps.cozystack.io/v1alpha1", "kind": vmDiskAppKind,
		"metadata": map[string]any{"name": name, "namespace": snapNS},
		"spec":     map[string]any{"storage": "1Gi"},
	}}
	u.SetLabels(labels)
	return u
}

func getVMDisk(r *RestoreJobReconciler, name string) (*unstructured.Unstructured, error) {
	return r.Resource(vmDiskGVR).Namespace(snapNS).Get(context.Background(), name, metav1.GetOptions{})
}

func getClaim(r *RestoreJobReconciler, name string) (*corev1.PersistentVolumeClaim, error) {
	pvc := &corev1.PersistentVolumeClaim{}
	return pvc, r.Get(context.Background(), client.ObjectKey{Namespace: snapNS, Name: name}, pvc)
}

// bringNewDiskUp plays the release and CDI: the release renders the
// DataVolume and CDI adopts the claim marked populated for it.
func bringNewDiskUp(t *testing.T, r *RestoreJobReconciler, name string) {
	t.Helper()
	hr := makeUnstructuredHelmRelease(name, snapNS, nil)
	hr.Object["status"] = map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "True"}}}
	dv := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "cdi.kubevirt.io/v1beta1", "kind": "DataVolume",
		"metadata": map[string]any{"name": name, "namespace": snapNS},
		"status":   map[string]any{"phase": "Succeeded"},
	}}
	if _, err := r.Resource(helmReleaseGVR).Namespace(snapNS).Create(context.Background(), hr, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create HelmRelease: %v", err)
	}
	if _, err := r.Resource(dataVolumeGVR).Namespace(snapNS).Create(context.Background(), dv, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create DataVolume: %v", err)
	}
}

func TestSnapshotRestore_NewVMDisk(t *testing.T) {
	r, backup := newDiskFixture(nil)
	sourceBefore, err := getClaim(r, "vm-disk-data")
	if err != nil {
		t.Fatalf("get source claim: %v", err)
	}

	rj := runSnapshotRestore(t, r, backup, 10)
	if rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseRunning {
		t.Fatalf("phase %q (%s), want Running until the new disk is up", rj.Status.Phase, rj.Status.Message)
	}

	pvc, err := getClaim(r, "vm-disk-copy")
	if err != nil {
		t.Fatalf("the new disk has no claim: %v", err)
	}
	if ds := pvc.Spec.DataSource; ds == nil || ds.Kind != volumeSnapshotKind || ds.Name != "bj" {
		t.Errorf("dataSource %+v, want VolumeSnapshot bj", pvc.Spec.DataSource)
	}
	if pvc.Annotations[cdiPopulatedForAnnotation] != "vm-disk-copy" {
		t.Errorf("annotations %v, want the claim marked populated for the new disk's DataVolume", pvc.Annotations)
	}
	if got := pvc.Spec.Resources.Requests[corev1.ResourceStorage]; got.Cmp(resource.MustParse("12Gi")) != 0 {
		t.Errorf("claim size %s, want the snapshot's restore size", got.String())
	}
	if pvc.Spec.StorageClassName == nil || *pvc.Spec.StorageClassName != "replicated" {
		t.Errorf("claim storage class %v, want the source's", pvc.Spec.StorageClassName)
	}

	disk, err := getVMDisk(r, "copy")
	if err != nil {
		t.Fatalf("VMDisk copy not created: %v", err)
	}
	spec, _, _ := unstructured.NestedMap(disk.Object, "spec")
	if spec["storage"] != "12Gi" || spec["storageClass"] != "replicated" || spec["optical"] != false || spec["source"] != nil {
		t.Errorf("VMDisk spec %v, want storage 12Gi, storageClass replicated, not optical, no source", spec)
	}
	if disk.GetLabels()[restoredByRestoreJobUIDAnnotation] != snapRestoreUID {
		t.Errorf("VMDisk labels %v, want it marked with the RestoreJob's UID", disk.GetLabels())
	}

	bringNewDiskUp(t, r, "vm-disk-copy")
	rj = runSnapshotRestore(t, r, backup, 3)
	if rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseSucceeded {
		t.Fatalf("phase %q (%s), want Succeeded", rj.Status.Phase, rj.Status.Message)
	}
	if c := meta.FindStatusCondition(rj.Status.Conditions, "Ready"); c == nil || c.Status != metav1.ConditionTrue || !strings.Contains(c.Message, "copy") {
		t.Errorf("Ready condition %+v, want True naming the new disk", c)
	}

	// The source disk, its claim and its release are left as they were.
	sourceAfter, err := getClaim(r, "vm-disk-data")
	if err != nil {
		t.Fatalf("the source claim is gone: %v", err)
	}
	if !equality.Semantic.DeepEqual(sourceBefore.Spec, sourceAfter.Spec) || len(sourceAfter.Annotations) != 0 {
		t.Errorf("the source claim changed: %+v, annotations %v", sourceAfter.Spec, sourceAfter.Annotations)
	}
	if snapHRSuspended(t, r, "vm-disk-data") || snapHRForcedUpgrade(t, r, "vm-disk-data") {
		t.Errorf("the source disk's release was touched")
	}
	if _, err := getClaim(r, "vm-disk-data-orig-"+shortHash("rj")); !apierrors.IsNotFound(err) {
		t.Errorf("the source claim was kept aside as for a revert: %v", err)
	}
}

func TestSnapshotRestore_NewVMDiskRefusesExistingDisk(t *testing.T) {
	r, backup := newDiskFixture(nil, vmDisk("copy", nil))

	rj := runSnapshotRestore(t, r, backup, 5)
	if rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseFailed || !strings.Contains(rj.Status.Message, "already exists") ||
		!strings.Contains(rj.Status.Message, "nothing was changed") {
		t.Fatalf("job %q %q, want Failed: the VMDisk exists, nothing changed", rj.Status.Phase, rj.Status.Message)
	}
	if _, err := getClaim(r, "vm-disk-copy"); !apierrors.IsNotFound(err) {
		t.Errorf("a claim was created for a disk that already exists: %v", err)
	}
	disk, err := getVMDisk(r, "copy")
	if err != nil {
		t.Fatalf("the existing VMDisk is gone: %v", err)
	}
	if s, _, _ := unstructured.NestedString(disk.Object, "spec", "storage"); s != "1Gi" {
		t.Errorf("the existing VMDisk was changed: storage %q", s)
	}
}

func TestSnapshotRestore_NewVMDiskRefusesForeignClaim(t *testing.T) {
	foreign := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "vm-disk-copy", Namespace: snapNS, Annotations: map[string]string{"owner": "tenant"}},
	}
	r, backup := newDiskFixture([]client.Object{foreign})

	rj := runSnapshotRestore(t, r, backup, 5)
	if rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseFailed || !strings.Contains(rj.Status.Message, "was not created by this RestoreJob") ||
		!strings.Contains(rj.Status.Message, "nothing was changed") {
		t.Fatalf("job %q %q, want Failed: the claim is someone else's", rj.Status.Phase, rj.Status.Message)
	}
	if _, err := getVMDisk(r, "copy"); !apierrors.IsNotFound(err) {
		t.Errorf("a VMDisk was created over a claim this job did not make: %v", err)
	}
	pvc, err := getClaim(r, "vm-disk-copy")
	if err != nil {
		t.Fatalf("the foreign claim is gone: %v", err)
	}
	if pvc.Spec.DataSource != nil || pvc.Annotations[cdiPopulatedForAnnotation] != "" || pvc.Annotations["owner"] != "tenant" {
		t.Errorf("the foreign claim was changed: %+v %v", pvc.Spec.DataSource, pvc.Annotations)
	}
}

func TestSnapshotRestore_NewVMDiskDeadlineRemovesWhatItCreated(t *testing.T) {
	r, backup := newDiskFixture(nil)
	runSnapshotRestore(t, r, backup, 10)
	if _, err := getVMDisk(r, "copy"); err != nil {
		t.Fatalf("VMDisk copy not created: %v", err)
	}

	rj := &backupsv1alpha1.RestoreJob{}
	if err := r.Get(context.Background(), client.ObjectKey{Namespace: snapNS, Name: "rj"}, rj); err != nil {
		t.Fatalf("get RestoreJob: %v", err)
	}
	past := metav1.NewTime(time.Now().Add(-newDiskRestoreDeadline - time.Minute))
	rj.Status.StartedAt = &past
	if err := r.Status().Update(context.Background(), rj); err != nil {
		t.Fatalf("age RestoreJob: %v", err)
	}

	rj = runSnapshotRestore(t, r, backup, 3)
	if rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseFailed || !strings.Contains(rj.Status.Message, "did not become ready") ||
		!strings.Contains(rj.Status.Message, "removed what this RestoreJob created") {
		t.Fatalf("job %q %q, want Failed on the deadline with its objects removed", rj.Status.Phase, rj.Status.Message)
	}
	if _, err := getVMDisk(r, "copy"); !apierrors.IsNotFound(err) {
		t.Errorf("the VMDisk of a failed restore was kept: %v", err)
	}
	if _, err := getClaim(r, "vm-disk-copy"); !apierrors.IsNotFound(err) {
		t.Errorf("the claim of a failed restore was kept: %v", err)
	}
	if _, err := getClaim(r, "vm-disk-data"); err != nil {
		t.Errorf("failure cleanup reached the source claim: %v", err)
	}
}

// newDiskWithDataVolumePhase brings the new disk's release up with its
// DataVolume in the given phase, the claim's class binding as given.
func newDiskWithDataVolumePhase(t *testing.T, mode storagev1.VolumeBindingMode, phase string) (*RestoreJobReconciler, *backupsv1alpha1.Backup) {
	t.Helper()
	sc := &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "replicated"}, Provisioner: csiDriver, VolumeBindingMode: &mode}
	r, backup := newDiskFixture([]client.Object{sc})
	runSnapshotRestore(t, r, backup, 10)
	bringNewDiskUp(t, r, "vm-disk-copy")
	dv, err := r.Resource(dataVolumeGVR).Namespace(snapNS).Get(context.Background(), "vm-disk-copy", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get DataVolume: %v", err)
	}
	dv.Object["status"] = map[string]any{"phase": phase}
	if _, err := r.Resource(dataVolumeGVR).Namespace(snapNS).Update(context.Background(), dv, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("update DataVolume: %v", err)
	}
	return r, backup
}

func TestSnapshotRestore_NewVMDiskOnFirstConsumerClass(t *testing.T) {
	for _, phase := range []string{"WaitForFirstConsumer", "PendingPopulation"} {
		t.Run(phase, func(t *testing.T) {
			r, backup := newDiskWithDataVolumePhase(t, storagev1.VolumeBindingWaitForFirstConsumer, phase)
			rj := runSnapshotRestore(t, r, backup, 3)
			if rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseSucceeded {
				t.Fatalf("phase %q (%s), want Succeeded: the claim binds only when a VM uses it", rj.Status.Phase, rj.Status.Message)
			}
			if c := meta.FindStatusCondition(rj.Status.Conditions, "Ready"); c == nil || c.Status != metav1.ConditionTrue ||
				!strings.Contains(c.Message, "when a VM first uses it") {
				t.Errorf("Ready condition %+v, want True saying the data lands on first use", c)
			}
		})
	}
}

func TestSnapshotRestore_NewVMDiskOnImmediateClassWaitsForSucceeded(t *testing.T) {
	r, backup := newDiskWithDataVolumePhase(t, storagev1.VolumeBindingImmediate, "PendingPopulation")
	rj := runSnapshotRestore(t, r, backup, 3)
	if rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseRunning {
		t.Fatalf("phase %q (%s), want Running until the DataVolume Succeeded", rj.Status.Phase, rj.Status.Message)
	}
}

func TestSnapshotRestore_NewVMDiskWaitsForReadyRelease(t *testing.T) {
	r, backup := newDiskWithDataVolumePhase(t, storagev1.VolumeBindingWaitForFirstConsumer, "Succeeded")
	hr, err := r.Resource(helmReleaseGVR).Namespace(snapNS).Get(context.Background(), "vm-disk-copy", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get HelmRelease: %v", err)
	}
	hr.Object["status"] = map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "False"}}}
	if _, err := r.Resource(helmReleaseGVR).Namespace(snapNS).Update(context.Background(), hr, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("update HelmRelease: %v", err)
	}
	rj := runSnapshotRestore(t, r, backup, 3)
	if rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseRunning {
		t.Fatalf("phase %q (%s), want Running until the release is Ready", rj.Status.Phase, rj.Status.Message)
	}
}

func TestCleanupUnfinishedNewDisk_TargetWithoutKind(t *testing.T) {
	r, backup := newDiskFixture(nil)
	rj := &backupsv1alpha1.RestoreJob{}
	_ = r.Get(context.Background(), client.ObjectKey{Namespace: snapNS, Name: "rj"}, rj)
	rj.Spec.TargetApplicationRef.Kind = ""
	if err := r.Update(context.Background(), rj); err != nil {
		t.Fatalf("update RestoreJob: %v", err)
	}
	rj = runSnapshotRestore(t, r, backup, 10)
	if _, err := getVMDisk(r, "copy"); err != nil {
		t.Fatalf("VMDisk copy not created: %v", err)
	}
	if err := r.cleanupUnfinishedNewDisk(context.Background(), rj); err != nil {
		t.Fatalf("cleanupUnfinishedNewDisk: %v", err)
	}
	if _, err := getVMDisk(r, "copy"); !apierrors.IsNotFound(err) {
		t.Errorf("the unfinished VMDisk was kept: %v", err)
	}
	if _, err := getClaim(r, "vm-disk-copy"); !apierrors.IsNotFound(err) {
		t.Errorf("the unfinished claim was kept: %v", err)
	}
}

// A target that names the Backup's own disk reverts it in place, and the
// claim then carries the job's UID like the claim of a new disk does.
func TestCleanupUnfinishedNewDisk_KeepsTheClaimOfARevertInPlace(t *testing.T) {
	backup := snapshotBackup(vmDiskAppKind, "data", volumeSnapshotKind, diskResources("data"))
	target := &corev1.TypedLocalObjectReference{Kind: vmDiskAppKind, Name: "data"}
	r := newSnapshotRestoreReconciler(append(diskClaim("data"), backup, snapshotRestoreJob("", target)), readyVolumeSnapshot(true), vmDisk("data", nil),
		makeUnstructuredHelmRelease("vm-disk-data", snapNS, nil))
	rj := runSnapshotRestore(t, r, backup, 10)
	if pvc, err := getClaim(r, "vm-disk-data"); err != nil || !createdByRestoreJob(pvc, rj) {
		t.Fatalf("the revert did not restore the claim: %v", err)
	}
	if err := r.cleanupUnfinishedNewDisk(context.Background(), rj); err != nil {
		t.Fatalf("cleanupUnfinishedNewDisk: %v", err)
	}
	if _, err := getClaim(r, "vm-disk-data"); err != nil {
		t.Errorf("the restored claim of the reverted disk was deleted: %v", err)
	}
}

func TestRemoveNewDisk_ReportsWhatItCannotRead(t *testing.T) {
	r, _ := newDiskFixture(nil)
	refused := errors.New("apiserver unavailable")
	r.Interface.(*dynamicfake.FakeDynamicClient).PrependReactor("get", "vmdisks", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, refused
	})
	r.APIReader = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return refused
		},
	})
	if left := r.removeNewDisk(context.Background(), snapshotRestoreJob("", newDiskTarget), snapNS, "copy"); left != "VMDisk copy and PVC vm-disk-copy" {
		t.Fatalf("left %q, want both objects named", left)
	}
}
