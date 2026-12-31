// SPDX-License-Identifier: Apache-2.0
package backupcontroller

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	velerov1 "github.com/vmware-tanzu/velero/pkg/apis/velero/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clienttesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"

	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
)

const renameTestNS = "tenant-root-copy"

// renameToEnd calls postRestoreRename until it waits for nothing. The fake
// client deletes at once, so a few passes are enough.
func renameToEnd(t *testing.T, r *RestoreJobReconciler, restoreJob *backupsv1alpha1.RestoreJob, backup *backupsv1alpha1.Backup, target restoreTarget) {
	t.Helper()
	var waiting string
	for range 5 {
		var err error
		if waiting, err = r.postRestoreRename(context.Background(), restoreJob, backup, backup.Status.UnderlyingResources, target); err != nil {
			t.Fatalf("postRestoreRename: %v", err)
		}
		if waiting == "" {
			return
		}
	}
	t.Fatalf("postRestoreRename still waits for %s", waiting)
}

// newRenameFixture seeds a RestoreJob copying VMInstance a with two disks into
// another namespace as b, whose Velero Restore has completed: the releases and
// the VM came back under their source names, and the VM runs on the disks.
func newRenameFixture(t *testing.T, completedAgo time.Duration) *resumeFixture {
	t.Helper()
	vmRelease := suspendedHelmRelease(renameTestNS, "vm-instance-a", false)
	if err := unstructured.SetNestedField(vmRelease.Object, "Manual", "spec", "values", "runStrategy"); err != nil {
		t.Fatal(err)
	}
	f := newResumeFixture(t, vmInstanceKind, "a", []string{"sys", "data"}, completedAgo,
		vmRelease,
		suspendedHelmRelease(renameTestNS, "vm-disk-sys", false),
		suspendedHelmRelease(renameTestNS, "vm-disk-data", false))
	f.r.RESTMapper = leftoverRESTMapper()
	f.add(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: renameTestNS, Labels: map[string]string{tenantSubtreeLabelPrefix + resumeTestNS: ""}}})

	rj := &backupsv1alpha1.RestoreJob{}
	if err := f.c.Get(context.Background(), client.ObjectKey{Namespace: resumeTestNS, Name: "rj"}, rj); err != nil {
		t.Fatal(err)
	}
	rj.Spec.TargetApplicationRef = &corev1.TypedLocalObjectReference{APIGroup: new("apps.cozystack.io"), Kind: vmInstanceKind, Name: "b"}
	rj.Spec.Options = &runtime.RawExtension{Raw: []byte(`{"targetNamespace":"` + renameTestNS + `"}`)}
	if err := f.c.Update(context.Background(), rj); err != nil {
		t.Fatal(err)
	}

	for _, disk := range []string{"vm-disk-sys", "vm-disk-data"} {
		f.createIn(dataVolumeGVR, "DataVolume", disk)
	}
	f.createIn(virtualMachineGVR, "VirtualMachine", "vm-instance-a")
	f.createIn(vmiGVR, "VirtualMachineInstance", "vm-instance-a")
	f.add(diskPod("virt-launcher-vm-instance-a-abcde", "vm-disk-sys", "vm-disk-data"))
	return f
}

func diskPod(name string, claims ...string) *corev1.Pod {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: renameTestNS},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	for _, claim := range claims {
		pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{Name: claim, VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim},
		}})
	}
	return pod
}

func (f *resumeFixture) createIn(gvr schema.GroupVersionResource, kind, name string) {
	f.t.Helper()
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(gvr.GroupVersion().WithKind(kind))
	obj.SetNamespace(renameTestNS)
	obj.SetName(name)
	if _, err := f.dyn.Resource(gvr).Namespace(renameTestNS).Create(context.Background(), obj, metav1.CreateOptions{}); err != nil {
		f.t.Fatalf("create %s %s: %v", kind, name, err)
	}
}

// remove deletes an object past the reactors, as its controller does once it
// has finished with it.
func (f *resumeFixture) remove(gvr schema.GroupVersionResource, name string) {
	f.t.Helper()
	if err := f.dyn.Tracker().Delete(gvr, renameTestNS, name); err != nil && !errors.IsNotFound(err) {
		f.t.Fatalf("remove %s %s: %v", gvr.Resource, name, err)
	}
}

func (f *resumeFixture) exists(gvr schema.GroupVersionResource, name string) bool {
	f.t.Helper()
	_, err := f.dyn.Tracker().Get(gvr, renameTestNS, name)
	if err != nil && !errors.IsNotFound(err) {
		f.t.Fatalf("get %s %s: %v", gvr.Resource, name, err)
	}
	return err == nil
}

// holdDeletes makes a delete of the resource leave the object in place, as a
// finalizer does, and returns the names it was asked to delete.
func (f *resumeFixture) holdDeletes(resource string) *[]string {
	var asked []string
	f.dyn.PrependReactor("delete", resource, func(action clienttesting.Action) (bool, runtime.Object, error) {
		name := action.(clienttesting.DeleteAction).GetName()
		if !f.exists(action.GetResource(), name) {
			return false, nil, nil
		}
		asked = append(asked, name)
		return true, nil, nil
	})
	return &asked
}

func (f *resumeFixture) assertHeld(while string) {
	f.t.Helper()
	if rj := f.reconcile(); rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseRunning {
		f.t.Fatalf("Phase = %q (%s) while %s, want Running", rj.Status.Phase, rj.Status.Message, while)
	}
	if !hrSuspended(f.t, f.dyn, renameTestNS, "vm-instance-b") {
		f.t.Fatalf("vm-instance-b runs while %s: two VMs on the same disks", while)
	}
}

// The VM Velero restored under the source name runs on the same disks, so the
// renamed release must not be let go before that VM is completely gone.
func TestReconcileVeleroRestore_RenameWaitsForTheRestoredVM(t *testing.T) {
	f := newRenameFixture(t, time.Minute)
	f.holdDeletes("helmreleases")
	deletedVMs := f.holdDeletes("virtualmachines")

	f.assertHeld("the old release is being uninstalled")
	f.assertHeld("the old release is still being uninstalled")
	if len(*deletedVMs) != 0 {
		t.Errorf("deleted VMs %v while helm-controller may still apply the old release", *deletedVMs)
	}
	f.remove(helmReleaseGVR, "vm-instance-a")
	f.assertHeld("the old VM exists")
	if len(*deletedVMs) == 0 {
		t.Error("the VM of a release Flux never installed is left running")
	}
	f.remove(virtualMachineGVR, "vm-instance-a")
	f.assertHeld("the old VMI exists")
	f.remove(vmiGVR, "vm-instance-a")
	f.assertHeld("the old launcher pod mounts the disks")

	// One disk of the two is enough to hold the release.
	if err := f.c.Delete(context.Background(), diskPod("virt-launcher-vm-instance-a-abcde")); err != nil {
		t.Fatal(err)
	}
	f.add(diskPod("hp-volume-abcde", "vm-disk-data"))
	f.assertHeld("a pod mounts the second disk")
	if err := f.c.Delete(context.Background(), diskPod("hp-volume-abcde")); err != nil {
		t.Fatal(err)
	}

	f.reconcile()
	if hrSuspended(t, f.dyn, renameTestNS, "vm-instance-b") {
		t.Fatal("vm-instance-b is still suspended once the disks are free")
	}
	hr, err := f.dyn.Resource(helmReleaseGVR).Namespace(renameTestNS).Get(context.Background(), "vm-instance-b", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got, _, _ := unstructured.NestedString(hr.Object, "spec", "values", "runStrategy"); got != "Manual" {
		t.Errorf("runStrategy = %q, want the backed up Manual", got)
	}
	if hr.GetAnnotations()[suspendedByRestoreAnnotation] != "" {
		t.Errorf("a resumed release is still marked %s", suspendedByRestoreAnnotation)
	}
	for _, disk := range []string{"vm-disk-sys", "vm-disk-data"} {
		if !f.exists(helmReleaseGVR, disk) || !f.exists(dataVolumeGVR, disk) {
			t.Errorf("disk %s was removed with the old VM", disk)
		}
	}
}

// A controller restarted after it deleted the old release finds only the new
// one, and must still remove the old VM before it resumes it.
func TestReconcileVeleroRestore_RenameResumesAfterRestart(t *testing.T) {
	f := newRenameFixture(t, time.Minute)
	f.remove(helmReleaseGVR, "vm-instance-a")
	if _, err := f.dyn.Resource(helmReleaseGVR).Namespace(renameTestNS).
		Create(context.Background(), suspendedHelmRelease(renameTestNS, "vm-instance-b", true), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	f.assertHeld("the old VM is being deleted")
	if f.exists(virtualMachineGVR, "vm-instance-a") {
		t.Fatal("the old VM was not deleted")
	}
	f.assertHeld("the old VMI exists")
	f.remove(vmiGVR, "vm-instance-a")
	if err := f.c.Delete(context.Background(), diskPod("virt-launcher-vm-instance-a-abcde")); err != nil {
		t.Fatal(err)
	}
	f.reconcile()
	if hrSuspended(t, f.dyn, renameTestNS, "vm-instance-b") {
		t.Fatal("vm-instance-b is still suspended once the disks are free")
	}
}

// Once the new release is resumed its own VM mounts the disks, and the source
// name is free: neither may hold the job or be touched.
func TestReconcileVeleroRestore_RenameIsNotRepeated(t *testing.T) {
	f := newRenameFixture(t, time.Minute)
	f.remove(helmReleaseGVR, "vm-instance-a")
	f.remove(virtualMachineGVR, "vm-instance-a")
	f.remove(vmiGVR, "vm-instance-a")
	if err := f.c.Delete(context.Background(), diskPod("virt-launcher-vm-instance-a-abcde")); err != nil {
		t.Fatal(err)
	}
	renamed := suspendedHelmRelease(renameTestNS, "vm-instance-b", false)
	renamed.SetAnnotations(map[string]string{"reconcile.fluxcd.io/forceAt": "rj-uid"})
	for _, hr := range []*unstructured.Unstructured{renamed, suspendedHelmRelease(renameTestNS, "vm-instance-a", false)} {
		if _, err := f.dyn.Resource(helmReleaseGVR).Namespace(renameTestNS).Create(context.Background(), hr, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	f.createIn(virtualMachineGVR, "VirtualMachine", "vm-instance-a")
	f.add(diskPod("virt-launcher-vm-instance-b-abcde", "vm-disk-sys", "vm-disk-data"))

	f.reconcile()
	f.reconcile()
	if hrSuspended(t, f.dyn, renameTestNS, "vm-instance-b") {
		t.Error("the resumed release was suspended again")
	}
	if !f.exists(helmReleaseGVR, "vm-instance-a") || !f.exists(virtualMachineGVR, "vm-instance-a") {
		t.Error("an application created under the source name after the rename was deleted")
	}
}

// A pod that never lets go of a disk fails the job by the deadline, with the
// new release still suspended.
func TestReconcileVeleroRestore_RenameDeadline(t *testing.T) {
	f := newRenameFixture(t, restoreReleasesDeadline-time.Minute)
	f.reconcile()
	f.reconcile()
	f.remove(vmiGVR, "vm-instance-a")
	f.assertHeld("the old launcher pod is stuck")

	f.setCompletedAgo(restoreReleasesDeadline + time.Minute)
	rj := f.reconcile()
	if rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseFailed {
		t.Fatalf("Phase = %q past the deadline, want Failed", rj.Status.Phase)
	}
	for _, want := range []string{"pod/virt-launcher-vm-instance-a-abcde (PVC vm-disk-sys)", "HelmRelease vm-instance-b is not resumed"} {
		if !strings.Contains(rj.Status.Message, want) {
			t.Errorf("message %q does not contain %q", rj.Status.Message, want)
		}
	}
	if !hrSuspended(t, f.dyn, renameTestNS, "vm-instance-b") {
		t.Error("vm-instance-b was resumed while a pod holds the disks")
	}
}

// An API error in the middle of the rename is retried: failing there would
// leave the new release suspended for good.
func TestReconcileVeleroRestore_RenameRetriesAPIErrors(t *testing.T) {
	f := newRenameFixture(t, time.Minute)
	broken := true
	f.dyn.PrependReactor("delete", "helmreleases", func(clienttesting.Action) (bool, runtime.Object, error) {
		return broken, nil, fmt.Errorf("etcdserver: request timed out")
	})
	f.assertHeld("the API server fails")
	broken = false
	f.assertHeld("the old release is being deleted")
	if f.exists(helmReleaseGVR, "vm-instance-a") {
		t.Error("the old release was not deleted on the retry")
	}
}

func (f *resumeFixture) setCompletedAgo(ago time.Duration) {
	f.t.Helper()
	vr := &velerov1.Restore{}
	if err := f.c.Get(context.Background(), client.ObjectKey{Namespace: veleroNamespace, Name: "rj-a"}, vr); err != nil {
		f.t.Fatal(err)
	}
	completed := metav1.NewTime(time.Now().Add(-ago))
	vr.Status.CompletionTimestamp = &completed
	if err := f.c.Update(context.Background(), vr); err != nil {
		f.t.Fatal(err)
	}
}

// Velero would restore over an application that already has the source name, or
// start the restored VM on disks a running VM uses, so both are refused before
// a Velero Restore exists, whatever failIfTargetExists says.
func TestReconcileVeleroRestore_RenameRefusesATakenNamespace(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		free       func(f *resumeFixture)
	}{
		{name: "source name taken", want: `application "a" exists in namespace "tenant-root-copy"`, free: func(f *resumeFixture) {
			if err := f.c.Delete(context.Background(), diskPod("virt-launcher-vm-instance-a-abcde")); err != nil {
				f.t.Fatal(err)
			}
		}},
		{name: "disks in use", want: "pod/virt-launcher-vm-instance-a-abcde (PVC vm-disk-data)", free: func(f *resumeFixture) {
			f.remove(helmReleaseGVR, "vm-instance-a")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRenameFixture(t, time.Minute)
			rj := &backupsv1alpha1.RestoreJob{}
			if err := f.c.Get(context.Background(), client.ObjectKey{Namespace: resumeTestNS, Name: "rj"}, rj); err != nil {
				t.Fatal(err)
			}
			rj.Spec.Options = &runtime.RawExtension{Raw: []byte(`{"targetNamespace":"` + renameTestNS + `","failIfTargetExists":false}`)}
			if err := f.c.Update(context.Background(), rj); err != nil {
				t.Fatal(err)
			}
			if err := f.c.DeleteAllOf(context.Background(), &velerov1.Restore{}, client.InNamespace(veleroNamespace)); err != nil {
				t.Fatal(err)
			}
			tc.free(f)

			rj = f.reconcile()
			if rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseFailed || !strings.Contains(rj.Status.Message, tc.want) {
				t.Errorf("phase = %q, message = %q, want Failed naming %q", rj.Status.Phase, rj.Status.Message, tc.want)
			}
			restores := &velerov1.RestoreList{}
			if err := f.c.List(context.Background(), restores); err != nil {
				t.Fatal(err)
			}
			if len(restores.Items) != 0 {
				t.Error("a Velero Restore was created")
			}
		})
	}
}
