// SPDX-License-Identifier: Apache-2.0
package backupcontroller

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/scheme"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	velerov1 "github.com/vmware-tanzu/velero/pkg/apis/velero/v1"

	strategyv1alpha1 "github.com/cozystack/cozystack/api/backups/strategy/v1alpha1"
	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
)

const (
	snapNS     = "tenant-root"
	csiDriver  = "linstor.csi.linbit.com"
	snapJobUID = "bj-uid"
)

func snapshotTestScheme() *runtime.Scheme {
	s := runtime.NewScheme()
	_ = scheme.AddToScheme(s)
	_ = backupsv1alpha1.AddToScheme(s)
	_ = strategyv1alpha1.AddToScheme(s)
	_ = velerov1.AddToScheme(s)
	return s
}

func snapshotDynamic(s *runtime.Scheme, objs ...runtime.Object) *dynamicfake.FakeDynamicClient {
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(s, map[schema.GroupVersionResource]string{
		volumeSnapshotClassGVR: "VolumeSnapshotClassList",
		volumeSnapshotGVR:      "VolumeSnapshotList",
		vmSnapshotGVR:          "VirtualMachineSnapshotList",
		vmRestoreGVR:           "VirtualMachineRestoreList",
		helmReleaseGVR:         "HelmReleaseList",
		dataVolumeGVR:          "DataVolumeList",
	}, objs...)
	// The API server stamps both on create; the tracker stamps neither.
	dyn.PrependReactor("create", "*", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if obj, ok := action.(k8stesting.CreateAction).GetObject().(metav1.Object); ok && obj.GetUID() == "" {
			obj.SetUID(types.UID(action.GetResource().Resource + "-" + obj.GetName() + "-uid"))
			obj.SetCreationTimestamp(metav1.Now())
		}
		return false, nil, nil
	})
	return dyn
}

func volumeSnapshotClass(name, driver string, isDefault bool) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "snapshot.storage.k8s.io/v1",
		"kind":       "VolumeSnapshotClass",
		"metadata":   map[string]any{"name": name},
		"driver":     driver, "deletionPolicy": "Delete",
	}}
	if isDefault {
		u.SetAnnotations(map[string]string{defaultVolumeSnapshotClassAnnotation: "true"})
	}
	return u
}

// diskClaim is the bound claim of disk vm-disk-<name> and its CSI volume.
func diskClaim(name string) []client.Object {
	pvcName := vmDiskNamePrefix + name
	mode := corev1.PersistentVolumeBlock
	return []client.Object{
		&corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: pvcName, Namespace: snapNS},
			Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany},
				StorageClassName: new("replicated"),
				VolumeMode:       &mode,
				VolumeName:       "pv-" + name,
				Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{
					corev1.ResourceStorage: resource.MustParse("10Gi"),
				}},
			},
			Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound, Capacity: corev1.ResourceList{
				corev1.ResourceStorage: resource.MustParse("10Gi"),
			}},
		},
		&corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: "pv-" + name},
			Spec: corev1.PersistentVolumeSpec{
				PersistentVolumeReclaimPolicy: corev1.PersistentVolumeReclaimDelete,
				ClaimRef:                      &corev1.ObjectReference{Namespace: snapNS, Name: pvcName},
				PersistentVolumeSource: corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{
					Driver: csiDriver, VolumeHandle: "pvc-" + name,
				}},
			},
		},
	}
}

func snapshotBackupJob(kind, app string) *backupsv1alpha1.BackupJob {
	return &backupsv1alpha1.BackupJob{
		ObjectMeta: metav1.ObjectMeta{Name: "bj", Namespace: snapNS, UID: snapJobUID},
		Spec: backupsv1alpha1.BackupJobSpec{
			ApplicationRef:  corev1.TypedLocalObjectReference{APIGroup: new("apps.cozystack.io"), Kind: kind, Name: app},
			BackupClassName: "snapshot",
		},
	}
}

func snapshotStrategy() *strategyv1alpha1.Snapshot {
	return &strategyv1alpha1.Snapshot{
		ObjectMeta: metav1.ObjectMeta{Name: "cozy-default-snapshot"},
		Spec:       strategyv1alpha1.SnapshotSpec{FailureDeadline: &metav1.Duration{Duration: 5 * time.Minute}},
	}
}

func snapshotResolved() *ResolvedBackupConfig {
	return &ResolvedBackupConfig{StrategyRef: corev1.TypedLocalObjectReference{
		APIGroup: new(strategyv1alpha1.GroupVersion.Group), Kind: strategyv1alpha1.SnapshotStrategyKind, Name: "cozy-default-snapshot",
	}}
}

func newSnapshotBackupJobReconciler(objs []client.Object, dyn ...runtime.Object) *BackupJobReconciler {
	s := snapshotTestScheme()
	c := clientfake.NewClientBuilder().WithScheme(s).WithObjects(objs...).
		WithStatusSubresource(&backupsv1alpha1.BackupJob{}).Build()
	return &BackupJobReconciler{
		Client:    c,
		Interface: snapshotDynamic(s, dyn...),
		RESTMapper: &mockRESTMapper{mapping: &meta.RESTMapping{
			Resource:         schema.GroupVersionResource{Group: "apps.cozystack.io", Version: "v1alpha1", Resource: "vminstances"},
			GroupVersionKind: schema.GroupVersionKind{Group: "apps.cozystack.io", Version: "v1alpha1", Kind: vmInstanceKind},
			Scope:            meta.RESTScopeNamespace,
		}},
		Scheme:   s,
		Recorder: record.NewFakeRecorder(100),
	}
}

func getJob(t *testing.T, r *BackupJobReconciler) *backupsv1alpha1.BackupJob {
	t.Helper()
	j := &backupsv1alpha1.BackupJob{}
	if err := r.Get(context.Background(), client.ObjectKey{Namespace: snapNS, Name: "bj"}, j); err != nil {
		t.Fatalf("get BackupJob: %v", err)
	}
	return j
}

func reconcileSnapshotJob(t *testing.T, r *BackupJobReconciler) *backupsv1alpha1.BackupJob {
	t.Helper()
	if _, err := r.reconcileSnapshot(context.Background(), getJob(t, r), snapshotResolved()); err != nil {
		t.Fatalf("reconcileSnapshot: %v", err)
	}
	return getJob(t, r)
}

// setStatus replaces the status of a snapshot object, as its controller would.
func setStatus(t *testing.T, r *BackupJobReconciler, gvr schema.GroupVersionResource, name string, status map[string]any) {
	t.Helper()
	ri := r.Resource(gvr).Namespace(snapNS)
	obj, err := ri.Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get %s %s: %v", gvr.Resource, name, err)
	}
	obj.Object["status"] = status
	if _, err := ri.Update(context.Background(), obj, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("update %s %s: %v", gvr.Resource, name, err)
	}
}

func TestReconcileSnapshot_VMDisk(t *testing.T) {
	objs := append(diskClaim("data"), snapshotBackupJob(vmDiskAppKind, "data"), snapshotStrategy())
	r := newSnapshotBackupJobReconciler(objs,
		volumeSnapshotClass("other", "other.csi.example.org", true),
		volumeSnapshotClass("linstor-snapshots", csiDriver, true))

	j := reconcileSnapshotJob(t, r)
	if j.Status.Phase != backupsv1alpha1.BackupJobPhaseRunning {
		t.Fatalf("phase %q, want Running (message %q)", j.Status.Phase, j.Status.Message)
	}
	vs, err := r.Resource(volumeSnapshotGVR).Namespace(snapNS).Get(context.Background(), "bj", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("VolumeSnapshot not created: %v", err)
	}
	if got, _, _ := unstructured.NestedString(vs.Object, "spec", "source", "persistentVolumeClaimName"); got != "vm-disk-data" {
		t.Errorf("source claim %q, want vm-disk-data", got)
	}
	if got, _, _ := unstructured.NestedString(vs.Object, "spec", "volumeSnapshotClassName"); got != "linstor-snapshots" {
		t.Errorf("class %q, want the default class of the disk's driver", got)
	}

	// Deleting the job now has to take the unfinished snapshot with it.
	if refs := vs.GetOwnerReferences(); len(refs) != 1 || refs[0].Kind != "BackupJob" || refs[0].UID != snapJobUID {
		t.Errorf("VolumeSnapshot owners %+v while the job runs, want the BackupJob", refs)
	}

	// Not ready: the job waits and creates nothing more.
	if j = reconcileSnapshotJob(t, r); j.Status.Phase != backupsv1alpha1.BackupJobPhaseRunning || j.Status.BackupRef != nil {
		t.Fatalf("job moved on before the snapshot was ready: %+v", j.Status)
	}

	setStatus(t, r, volumeSnapshotGVR, "bj", map[string]any{"readyToUse": true, "creationTime": "2026-11-30T10:00:00Z", "restoreSize": "10Gi"})
	j = reconcileSnapshotJob(t, r)
	if j.Status.Phase != backupsv1alpha1.BackupJobPhaseSucceeded || j.Status.BackupRef == nil {
		t.Fatalf("job %+v, want Succeeded with a Backup", j.Status)
	}
	// A Ready=False left by an earlier wait must not outlive the success.
	if c := meta.FindStatusCondition(j.Status.Conditions, "Ready"); c == nil || c.Status != metav1.ConditionTrue {
		t.Errorf("Ready condition %+v after success, want True", c)
	}

	backup := &backupsv1alpha1.Backup{}
	if err := r.Get(context.Background(), client.ObjectKey{Namespace: snapNS, Name: "bj"}, backup); err != nil {
		t.Fatalf("get Backup: %v", err)
	}
	if backup.Status.Artifact != nil {
		t.Errorf("Backup has artifact %+v; nothing left the storage", backup.Status.Artifact)
	}
	if !isSnapshotOf(vs, backup) {
		t.Errorf("driverMetadata %v does not record the snapshot's UID %q", backup.Spec.DriverMetadata, vs.GetUID())
	}
	if backup.Spec.DriverMetadata[snapshotKindMetadataKey] != volumeSnapshotKind || backup.Spec.DriverMetadata[snapshotNameMetadataKey] != "bj" {
		t.Errorf("driverMetadata %v, want the VolumeSnapshot bj", backup.Spec.DriverMetadata)
	}
	if want := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC); !backup.Spec.TakenAt.Time.Equal(want) {
		t.Errorf("takenAt %v, want the snapshot's creation time %v", backup.Spec.TakenAt, want)
	}
	res := parseSnapshotResources(backup.Status.UnderlyingResources)
	if len(res.DataVolumes) != 1 || res.DataVolumes[0].DataVolumeName != "vm-disk-data" {
		t.Errorf("underlying disks %+v, want vm-disk-data", res.DataVolumes)
	}
	if len(res.Volumes) != 1 || res.Volumes[0].Size != "10Gi" || res.Volumes[0].StorageClassName != "replicated" {
		t.Errorf("recorded volumes %+v, want the claim's class and size", res.Volumes)
	}
	if res.Consistency != snapshotConsistencyCrash {
		t.Errorf("consistency %q, want %q", res.Consistency, snapshotConsistencyCrash)
	}

	vs, _ = r.Resource(volumeSnapshotGVR).Namespace(snapNS).Get(context.Background(), "bj", metav1.GetOptions{})
	if refs := vs.GetOwnerReferences(); len(refs) != 1 || refs[0].Kind != "Backup" || refs[0].Name != "bj" {
		t.Errorf("VolumeSnapshot owners %+v, want the Backup", refs)
	}
}

func TestReconcileSnapshot_NoVolumeSnapshotClassFailsJob(t *testing.T) {
	objs := append(diskClaim("data"), snapshotBackupJob(vmDiskAppKind, "data"), snapshotStrategy())
	r := newSnapshotBackupJobReconciler(objs, volumeSnapshotClass("other", "other.csi.example.org", true))

	j := reconcileSnapshotJob(t, r)
	if j.Status.Phase != backupsv1alpha1.BackupJobPhaseFailed || !strings.Contains(j.Status.Message, csiDriver) {
		t.Fatalf("job %q %q, want Failed naming driver %s", j.Status.Phase, j.Status.Message, csiDriver)
	}
	list, err := r.Resource(volumeSnapshotGVR).Namespace(snapNS).List(context.Background(), metav1.ListOptions{})
	if err == nil && len(list.Items) > 0 {
		t.Fatalf("a VolumeSnapshot was created for a disk that cannot be snapshotted")
	}
}

func TestReconcileSnapshot_ForeignSnapshotOfTheSameNameFailsJob(t *testing.T) {
	objs := append(diskClaim("data"), snapshotBackupJob(vmDiskAppKind, "data"), snapshotStrategy())
	foreign := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "snapshot.storage.k8s.io/v1", "kind": volumeSnapshotKind,
		"metadata": map[string]any{"name": "bj", "namespace": snapNS, "annotations": map[string]any{snapshotJobUIDAnnotation: "older-job"}},
	}}
	r := newSnapshotBackupJobReconciler(objs, foreign, volumeSnapshotClass("linstor-snapshots", csiDriver, true))
	if j := reconcileSnapshotJob(t, r); j.Status.Phase != backupsv1alpha1.BackupJobPhaseFailed || !strings.Contains(j.Status.Message, "not created by this BackupJob") {
		t.Fatalf("job %q %q, want Failed on a snapshot another job left", j.Status.Phase, j.Status.Message)
	}
}

func TestReconcileSnapshot_UnsupportedKindFailsJob(t *testing.T) {
	r := newSnapshotBackupJobReconciler([]client.Object{snapshotBackupJob("Postgres", "db"), snapshotStrategy()})
	if j := reconcileSnapshotJob(t, r); j.Status.Phase != backupsv1alpha1.BackupJobPhaseFailed || !strings.Contains(j.Status.Message, "Postgres") {
		t.Fatalf("job %q %q, want Failed naming the kind", j.Status.Phase, j.Status.Message)
	}
}

func vmInstanceApp(name string, disks ...string) *unstructured.Unstructured {
	var ds []any
	for _, d := range disks {
		ds = append(ds, map[string]any{"name": d})
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps.cozystack.io/v1alpha1", "kind": vmInstanceKind,
		"metadata": map[string]any{"name": name, "namespace": snapNS},
		"spec":     map[string]any{"disks": ds},
	}}
}

// virtualMachine is a VM the vm-instance chart renders, with the given disks
// and its cloud-init volume.
func virtualMachine(name, runStrategy string, disks ...string) *unstructured.Unstructured {
	volumes := []any{map[string]any{"name": "cloudinitdisk", "cloudInitNoCloud": map[string]any{}}}
	for _, d := range disks {
		volumes = append(volumes, map[string]any{"name": "disk-" + d, "dataVolume": map[string]any{"name": vmDiskNamePrefix + d}})
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kubevirt.io/v1", "kind": "VirtualMachine",
		"metadata": map[string]any{"name": name, "namespace": snapNS},
		"spec": map[string]any{
			"runStrategy": runStrategy,
			"template":    map[string]any{"spec": map[string]any{"volumes": volumes}},
		},
	}}
}

func TestReconcileSnapshot_VMInstance(t *testing.T) {
	// An unbound claim: its driver is read from the StorageClass.
	claim := diskClaim("root")[0].(*corev1.PersistentVolumeClaim)
	claim.Spec.VolumeName = ""
	sc := &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "replicated"}, Provisioner: csiDriver}
	r := newSnapshotBackupJobReconciler([]client.Object{claim, sc, snapshotBackupJob(vmInstanceKind, "web"), snapshotStrategy()},
		vmInstanceApp("web", "root"), virtualMachine("vm-instance-web", "Always", "root"),
		volumeSnapshotClass("linstor-snapshots", csiDriver, false))

	if j := reconcileSnapshotJob(t, r); j.Status.Phase != backupsv1alpha1.BackupJobPhaseRunning {
		t.Fatalf("phase %q, want Running (message %q)", j.Status.Phase, j.Status.Message)
	}
	snap, err := r.Resource(vmSnapshotGVR).Namespace(snapNS).Get(context.Background(), "bj", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("VirtualMachineSnapshot not created: %v", err)
	}
	if got, _, _ := unstructured.NestedString(snap.Object, "spec", "source", "name"); got != "vm-instance-web" {
		t.Errorf("source %q, want vm-instance-web", got)
	}
	if got, _, _ := unstructured.NestedString(snap.Object, "spec", "failureDeadline"); got != "5m0s" {
		t.Errorf("failureDeadline %q, want 5m0s", got)
	}

	setStatus(t, r, vmSnapshotGVR, "bj", map[string]any{
		"phase": "Succeeded", "readyToUse": true, "indications": []any{"Online", "GuestAgent"},
	})
	j := reconcileSnapshotJob(t, r)
	if j.Status.Phase != backupsv1alpha1.BackupJobPhaseSucceeded {
		t.Fatalf("job %+v, want Succeeded", j.Status)
	}
	backup := &backupsv1alpha1.Backup{}
	if err := r.Get(context.Background(), client.ObjectKey{Namespace: snapNS, Name: "bj"}, backup); err != nil {
		t.Fatalf("get Backup: %v", err)
	}
	res := parseSnapshotResources(backup.Status.UnderlyingResources)
	if res.Consistency != snapshotConsistencyFilesystem {
		t.Errorf("consistency %q, want %q", res.Consistency, snapshotConsistencyFilesystem)
	}
	if len(res.DataVolumes) != 1 || res.DataVolumes[0].DataVolumeName != "vm-disk-root" || len(res.Volumes) != 1 {
		t.Errorf("underlying resources %+v, want disk vm-disk-root and its claim", res)
	}
	if backup.Spec.DriverMetadata[snapshotKindMetadataKey] != vmSnapshotKind {
		t.Errorf("driverMetadata %v, want a VirtualMachineSnapshot", backup.Spec.DriverMetadata)
	}
}

func TestReconcileSnapshot_FailedVMSnapshotFailsJobAndIsSwept(t *testing.T) {
	claim := diskClaim("root")
	r := newSnapshotBackupJobReconciler(append(claim, snapshotBackupJob(vmInstanceKind, "web"), snapshotStrategy()),
		vmInstanceApp("web", "root"), virtualMachine("vm-instance-web", "Always", "root"),
		volumeSnapshotClass("linstor-snapshots", csiDriver, true))

	reconcileSnapshotJob(t, r)
	setStatus(t, r, vmSnapshotGVR, "bj", map[string]any{
		"phase": "Failed", "error": map[string]any{"message": "guest agent did not freeze in time"},
	})
	j := reconcileSnapshotJob(t, r)
	if j.Status.Phase != backupsv1alpha1.BackupJobPhaseFailed || !strings.Contains(j.Status.Message, "guest agent did not freeze") {
		t.Fatalf("job %q %q, want Failed with KubeVirt's message", j.Status.Phase, j.Status.Message)
	}
	if err := r.deleteFailedJobSnapshot(context.Background(), j); err != nil {
		t.Fatalf("deleteFailedJobSnapshot: %v", err)
	}
	if _, err := r.Resource(vmSnapshotGVR).Namespace(snapNS).Get(context.Background(), "bj", metav1.GetOptions{}); err == nil {
		t.Fatalf("the failed job's VirtualMachineSnapshot was kept")
	}
}

func TestReconcileSnapshot_MissingVMFailsJob(t *testing.T) {
	r := newSnapshotBackupJobReconciler([]client.Object{snapshotBackupJob(vmInstanceKind, "web"), snapshotStrategy()}, vmInstanceApp("web"))
	if j := reconcileSnapshotJob(t, r); j.Status.Phase != backupsv1alpha1.BackupJobPhaseFailed || !strings.Contains(j.Status.Message, "vm-instance-web") {
		t.Fatalf("job %q %q, want Failed naming the VM", j.Status.Phase, j.Status.Message)
	}
}

func TestVolumeSnapshotClassFor(t *testing.T) {
	retaining := func(c *unstructured.Unstructured) runtime.Object {
		c.Object["deletionPolicy"] = "Retain"
		return c
	}
	for _, tc := range []struct {
		name    string
		classes []runtime.Object
		want    string
		wantMsg string
	}{
		{name: "the driver's default", classes: []runtime.Object{
			volumeSnapshotClass("a", csiDriver, false), volumeSnapshotClass("b", csiDriver, true)}, want: "b"},
		{name: "the driver's only class", classes: []runtime.Object{volumeSnapshotClass("a", csiDriver, false)}, want: "a"},
		{name: "a default of another driver does not count", classes: []runtime.Object{
			volumeSnapshotClass("a", "other", true)}, wantMsg: "no VolumeSnapshotClass exists for CSI driver"},
		{name: "several and no default", classes: []runtime.Object{
			volumeSnapshotClass("a", csiDriver, false), volumeSnapshotClass("b", csiDriver, false)}, wantMsg: "mark exactly one with"},
		{name: "a class that keeps the data", classes: []runtime.Object{retaining(volumeSnapshotClass("a", csiDriver, true))}, wantMsg: `deletionPolicy "Retain"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newSnapshotBackupJobReconciler(nil, tc.classes...)
			got, msg, err := r.volumeSnapshotClassFor(context.Background(), csiDriver, "vm-disk-data")
			if err != nil {
				t.Fatalf("volumeSnapshotClassFor: %v", err)
			}
			if got != tc.want || (tc.wantMsg == "") != (msg == "") || !strings.Contains(msg, tc.wantMsg) {
				t.Fatalf("got %q, %q; want %q, a message containing %q", got, msg, tc.want, tc.wantMsg)
			}
		})
	}
}

func TestVMSnapshotConsistency(t *testing.T) {
	for _, tc := range []struct {
		indications []string
		want        string
	}{
		{nil, snapshotConsistencyOffline},
		{[]string{"Online", "GuestAgent"}, snapshotConsistencyFilesystem},
		{[]string{"Online", "NoGuestAgent"}, snapshotConsistencyCrash},
		{[]string{"Online", "GuestAgent", "QuiesceTimeout"}, snapshotConsistencyCrash},
	} {
		if got := vmSnapshotConsistency(tc.indications); got != tc.want {
			t.Errorf("vmSnapshotConsistency(%v) = %q, want %q", tc.indications, got, tc.want)
		}
	}
}

func TestVolumeSnapshotState_ErrorGrace(t *testing.T) {
	vs := &unstructured.Unstructured{Object: map[string]any{
		"status": map[string]any{"error": map[string]any{"message": "conflict"}},
	}}
	vs.SetCreationTimestamp(metav1.Now())
	if ready, failure := volumeSnapshotState(vs); ready || failure != "" {
		t.Fatalf("a fresh error failed the snapshot: %v %q", ready, failure)
	}
	vs.SetCreationTimestamp(metav1.NewTime(time.Now().Add(-2 * volumeSnapshotErrorGrace)))
	if _, failure := volumeSnapshotState(vs); failure != "conflict" {
		t.Fatalf("a lasting error = %q, want it reported", failure)
	}

	errorTime := func(ago time.Duration) {
		_ = unstructured.SetNestedField(vs.Object, time.Now().Add(-ago).UTC().Format(time.RFC3339), "status", "error", "time")
	}
	errorTime(time.Minute)
	if _, failure := volumeSnapshotState(vs); failure != "" {
		t.Fatalf("an error of a minute ago failed an older snapshot: %q", failure)
	}
	errorTime(volumeSnapshotErrorGrace + time.Minute)
	if _, failure := volumeSnapshotState(vs); failure != "conflict" {
		t.Fatalf("an error older than the grace = %q, want it reported", failure)
	}
}

// ageSnapshot moves a snapshot object's creation into the past; the fake
// client stamps none.
func ageSnapshot(t *testing.T, r *BackupJobReconciler, gvr schema.GroupVersionResource, age time.Duration) {
	t.Helper()
	ri := r.Resource(gvr).Namespace(snapNS)
	obj, err := ri.Get(context.Background(), "bj", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get snapshot: %v", err)
	}
	obj.SetCreationTimestamp(metav1.NewTime(time.Now().Add(-age)))
	if _, err := ri.Update(context.Background(), obj, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("age snapshot: %v", err)
	}
}

func TestReconcileSnapshot_NeverReadyFailsJobAtTheDeadline(t *testing.T) {
	disk := func() *BackupJobReconciler {
		return newSnapshotBackupJobReconciler(append(diskClaim("data"), snapshotBackupJob(vmDiskAppKind, "data"), snapshotStrategy()),
			volumeSnapshotClass("linstor-snapshots", csiDriver, true))
	}
	vm := func() *BackupJobReconciler {
		return newSnapshotBackupJobReconciler(append(diskClaim("root"), snapshotBackupJob(vmInstanceKind, "web"), snapshotStrategy()),
			vmInstanceApp("web", "root"), virtualMachine("vm-instance-web", "Always", "root"), volumeSnapshotClass("linstor-snapshots", csiDriver, true))
	}
	for _, tc := range []struct {
		name   string
		r      *BackupJobReconciler
		gvr    schema.GroupVersionResource
		within time.Duration
		past   time.Duration
		status map[string]any
	}{
		{name: "a disk's snapshot", r: disk(), gvr: volumeSnapshotGVR, within: 4 * time.Minute, past: 6 * time.Minute, status: map[string]any{"readyToUse": false}},
		{name: "a VM's snapshot KubeVirt calls Succeeded", r: vm(), gvr: vmSnapshotGVR, within: 9 * time.Minute, past: 11 * time.Minute,
			status: map[string]any{"phase": "Succeeded", "readyToUse": false}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reconcileSnapshotJob(t, tc.r)
			setStatus(t, tc.r, tc.gvr, "bj", tc.status)
			ageSnapshot(t, tc.r, tc.gvr, tc.within)
			if j := reconcileSnapshotJob(t, tc.r); j.Status.Phase != backupsv1alpha1.BackupJobPhaseRunning {
				t.Fatalf("job %q %q before the deadline, want Running", j.Status.Phase, j.Status.Message)
			}
			ageSnapshot(t, tc.r, tc.gvr, tc.past)
			if j := reconcileSnapshotJob(t, tc.r); j.Status.Phase != backupsv1alpha1.BackupJobPhaseFailed || !strings.Contains(j.Status.Message, "not ready to use within") {
				t.Fatalf("job %q %q past the deadline, want Failed", j.Status.Phase, j.Status.Message)
			}
		})
	}
}

func TestCleanupSnapshotBackup(t *testing.T) {
	s := snapshotTestScheme()
	mapper := meta.NewDefaultRESTMapper(nil)
	mapper.Add(volumeSnapshotGVR.GroupVersion().WithKind(volumeSnapshotKind), meta.RESTScopeNamespace)
	for _, tc := range []struct {
		name     string
		recorded string
		gone     bool
	}{
		{name: "the snapshot it recorded is deleted", recorded: snapObjectUID, gone: true},
		{name: "another snapshot under its name is kept", recorded: "an-earlier-uid"},
		{name: "a snapshot it cannot tell is its own is kept"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backup := snapshotBackup(vmDiskAppKind, "data", volumeSnapshotKind, diskResources("data"))
			backup.Spec.DriverMetadata[snapshotUIDMetadataKey] = tc.recorded
			c := clientfake.NewClientBuilder().WithScheme(s).WithRESTMapper(mapper).WithObjects(readyVolumeSnapshot(true)).Build()
			r := &BackupReconciler{Client: c, Scheme: s}
			if err := r.cleanupSnapshotBackup(context.Background(), backup); err != nil {
				t.Fatalf("cleanupSnapshotBackup: %v", err)
			}
			err := c.Get(context.Background(), client.ObjectKey{Namespace: snapNS, Name: "bj"}, readyVolumeSnapshot(true))
			if gone := err != nil; gone != tc.gone {
				t.Fatalf("snapshot gone = %v (err %v), want %v", gone, err, tc.gone)
			}
		})
	}
}

// missingCredentials has projection configured and its source Secret absent.
var missingCredentials = BackupCredentialsConfig{SourceNamespace: "cozy-system", SourceSecretName: "platform-creds", TargetSecretName: "cozy-backups-creds"}

func snapshotClass() *backupsv1alpha1.BackupClass {
	route := func(kind string) backupsv1alpha1.BackupClassStrategy {
		return backupsv1alpha1.BackupClassStrategy{
			Application: backupsv1alpha1.ApplicationSelector{APIGroup: new("apps.cozystack.io"), Kind: kind},
			StrategyRef: snapshotResolved().StrategyRef,
		}
	}
	return &backupsv1alpha1.BackupClass{
		ObjectMeta: metav1.ObjectMeta{Name: "snapshot"},
		Spec:       backupsv1alpha1.BackupClassSpec{Strategies: []backupsv1alpha1.BackupClassStrategy{route(vmDiskAppKind), route(vmInstanceKind)}},
	}
}

func TestReconcileBackupJob_SnapshotNeedsNoBucketCredentials(t *testing.T) {
	objs := append(diskClaim("data"), snapshotBackupJob(vmDiskAppKind, "data"), snapshotStrategy(), snapshotClass())
	r := newSnapshotBackupJobReconciler(objs, volumeSnapshotClass("linstor-snapshots", csiDriver, true))
	r.CredentialsConfig = missingCredentials

	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: snapNS, Name: "bj"}}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if _, err := r.Resource(volumeSnapshotGVR).Namespace(snapNS).Get(context.Background(), "bj", metav1.GetOptions{}); err != nil {
		t.Fatalf("no VolumeSnapshot without bucket credentials: %v (job %+v)", err, getJob(t, r).Status)
	}
}

// The class a Failed job names says nothing about the driver that ran: it can
// be edited, deleted or unreadable by the time the job is swept.
func TestReconcileBackupJob_FailedSnapshotJobIsSweptWhateverItsClass(t *testing.T) {
	velero := snapshotClass()
	for i := range velero.Spec.Strategies {
		velero.Spec.Strategies[i].StrategyRef.Kind = strategyv1alpha1.VeleroStrategyKind
	}
	for name, class := range map[string][]client.Object{
		"class deleted":           nil,
		"class now routes Velero": {velero},
	} {
		t.Run(name, func(t *testing.T) {
			job := snapshotBackupJob(vmDiskAppKind, "data")
			job.Status.Phase = backupsv1alpha1.BackupJobPhaseFailed
			left := &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "snapshot.storage.k8s.io/v1", "kind": volumeSnapshotKind,
				"metadata": map[string]any{"name": "bj", "namespace": snapNS, "annotations": map[string]any{snapshotJobUIDAnnotation: snapJobUID}},
			}}
			r := newSnapshotBackupJobReconciler(append(class, job), left)
			if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: snapNS, Name: "bj"}}); err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			if _, err := r.Resource(volumeSnapshotGVR).Namespace(snapNS).Get(context.Background(), "bj", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
				t.Errorf("the failed job's VolumeSnapshot was kept: %v", err)
			}
		})
	}
}

func TestReconcileSnapshot_LimitPerApplication(t *testing.T) {
	existing := func(name, app string) *unstructured.Unstructured {
		u := readyVolumeSnapshot(true)
		u.SetName(name)
		u.SetLabels(map[string]string{appKindLabel: vmDiskAppKind, appNameLabel: app})
		return u
	}
	for _, tc := range []struct {
		name  string
		limit int
		want  backupsv1alpha1.BackupJobPhase
	}{
		{name: "at the limit", limit: 2, want: backupsv1alpha1.BackupJobPhaseFailed},
		{name: "below it, not counting another disk's", limit: 3, want: backupsv1alpha1.BackupJobPhaseRunning},
		{name: "no limit", want: backupsv1alpha1.BackupJobPhaseRunning},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newSnapshotBackupJobReconciler(append(diskClaim("data"), snapshotBackupJob(vmDiskAppKind, "data"), snapshotStrategy()),
				volumeSnapshotClass("linstor-snapshots", csiDriver, true),
				existing("one", "data"), existing("two", "data"), existing("three", "other"))
			r.SnapshotsPerApplication = tc.limit
			j := reconcileSnapshotJob(t, r)
			if j.Status.Phase != tc.want || (tc.want == backupsv1alpha1.BackupJobPhaseFailed) != strings.Contains(j.Status.Message, "already has 2 snapshots") {
				t.Fatalf("job %q %q, want %s", j.Status.Phase, j.Status.Message, tc.want)
			}
			// Nothing is deleted to make room.
			if _, err := r.Resource(volumeSnapshotGVR).Namespace(snapNS).Get(context.Background(), "one", metav1.GetOptions{}); err != nil {
				t.Errorf("an existing snapshot is gone: %v", err)
			}
		})
	}
}

func TestReconcileSnapshot_VMDisksHaveToMatchTheVMInstance(t *testing.T) {
	restored := virtualMachine("vm-instance-web", "Always")
	_ = unstructured.SetNestedSlice(restored.Object, []any{
		map[string]any{"name": "disk-root", "persistentVolumeClaim": map[string]any{"claimName": "vm-disk-root"}},
	}, "spec", "template", "spec", "volumes")
	for _, tc := range []struct {
		name string
		vm   *unstructured.Unstructured
		want string
	}{
		{name: "a disk not attached yet", vm: virtualMachine("vm-instance-web", "Always"), want: "vm-disk-root"},
		{name: "a disk not detached yet", vm: virtualMachine("vm-instance-web", "Always", "root", "old"), want: "vm-disk-old"},
		{name: "a volume KubeVirt restored", vm: restored},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newSnapshotBackupJobReconciler(append(diskClaim("root"), snapshotBackupJob(vmInstanceKind, "web"), snapshotStrategy()),
				vmInstanceApp("web", "root"), tc.vm, volumeSnapshotClass("linstor-snapshots", csiDriver, true))
			j := reconcileSnapshotJob(t, r)
			if failed := j.Status.Phase == backupsv1alpha1.BackupJobPhaseFailed; failed != (tc.want != "") || !strings.Contains(j.Status.Message, tc.want) {
				t.Fatalf("job %q %q, want a failure naming %q", j.Status.Phase, j.Status.Message, tc.want)
			}
			_, err := r.Resource(vmSnapshotGVR).Namespace(snapNS).Get(context.Background(), "bj", metav1.GetOptions{})
			if created := err == nil; created != (tc.want == "") {
				t.Errorf("snapshot created = %v (%v)", created, err)
			}
		})
	}
}
