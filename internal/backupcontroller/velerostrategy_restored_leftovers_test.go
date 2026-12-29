// SPDX-License-Identifier: Apache-2.0
package backupcontroller

import (
	"context"
	"fmt"
	"strings"
	"testing"

	velerov1 "github.com/vmware-tanzu/velero/pkg/apis/velero/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/record"

	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
)

var leftoverGVKs = map[schema.GroupVersionKind]string{
	{Group: "kubevirt.io", Version: "v1", Kind: "VirtualMachine"}:         "virtualmachines",
	{Group: "sdn.cozystack.io", Version: "v1alpha1", Kind: "PortClaim"}:   "portclaims",
	{Version: "v1", Kind: "PersistentVolumeClaim"}:                        "persistentvolumeclaims",
	{Group: "helm.toolkit.fluxcd.io", Version: "v2", Kind: "HelmRelease"}: "helmreleases",
}

func leftoverRESTMapper() meta.RESTMapper {
	var gvs []schema.GroupVersion
	for gvk := range leftoverGVKs {
		gvs = append(gvs, gvk.GroupVersion())
	}
	m := meta.NewDefaultRESTMapper(gvs)
	for gvk := range leftoverGVKs {
		m.Add(gvk, meta.RESTScopeNamespace)
	}
	return m
}

func restoredObject(gvk schema.GroupVersionKind, name, restore, release string) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(gvk)
	obj.SetNamespace(resumeTestNS)
	obj.SetName(name)
	obj.SetLabels(map[string]string{velerov1.RestoreNameLabel: restore})
	if release != "" {
		obj.SetAnnotations(map[string]string{helmReleaseNameAnnotation: release})
	}
	return obj
}

func newLeftoverReconciler(objs ...runtime.Object) *RestoreJobReconciler {
	listKinds := map[schema.GroupVersionResource]string{}
	for gvk, res := range leftoverGVKs {
		listKinds[gvk.GroupVersion().WithResource(res)] = gvk.Kind + "List"
	}
	return &RestoreJobReconciler{
		Interface:  dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), listKinds, objs...),
		RESTMapper: leftoverRESTMapper(),
		Recorder:   record.NewFakeRecorder(10),
	}
}

var (
	vmGVK  = schema.GroupVersionKind{Group: "kubevirt.io", Version: "v1", Kind: "VirtualMachine"}
	pcGVK  = schema.GroupVersionKind{Group: "sdn.cozystack.io", Version: "v1alpha1", Kind: "PortClaim"}
	pvcGVK = schema.GroupVersionKind{Version: "v1", Kind: "PersistentVolumeClaim"}
)

func leftoverRestore() *velerov1.Restore {
	return &velerov1.Restore{
		ObjectMeta: metav1.ObjectMeta{Name: "tenant-root.rj-abcde"},
		Spec: velerov1.RestoreSpec{IncludedResources: []string{
			"helmreleases.helm.toolkit.fluxcd.io", "virtualmachines.kubevirt.io",
			"portclaims.sdn.cozystack.io", "persistentvolumeclaims", "pods",
		}},
	}
}

// A restore that failed after Velero ran names what Velero left outside Helm
// (the VM of the release that failed, its claim, the disks' PVCs) and leaves
// out the HelmReleases, objects another restore brought back, and objects of a
// release that took this restore's upgrade and is Ready again.
func TestRestoredLeftovers_NamesWhatHelmDoesNotManage(t *testing.T) {
	const restore = "tenant-root.rj-abcde"
	ready := suspendedHelmRelease(resumeTestNS, "vm-disk-sys", false)
	ready.SetAnnotations(map[string]string{upgradeBaselineAnnotation: `{"token":"rj-uid","revision":1,"failures":0}`})
	setReleaseHistory(ready, 2)
	_ = unstructured.SetNestedField(ready.Object, "rj-uid", "status", "lastHandledForceAt")
	_ = unstructured.SetNestedSlice(ready.Object, []any{map[string]any{"type": "Ready", "status": "True"}}, "status", "conditions")
	failed := suspendedHelmRelease(resumeTestNS, "vm-instance-a", false)
	failed.SetLabels(map[string]string{velerov1.RestoreNameLabel: restore})

	r := newLeftoverReconciler(
		ready, failed,
		restoredObject(vmGVK, "vm-instance-a", restore, "vm-instance-a"),
		restoredObject(pcGVK, "vm-instance-a", restore, "vm-instance-a"),
		restoredObject(pvcGVK, "vm-disk-sys", restore, ""),
		restoredObject(pcGVK, "vm-instance-a.back", "tenant-root.earlier-restore", "vm-instance-a"),
		restoredObject(vmGVK, "vm-of-a-ready-release", restore, "vm-disk-sys"),
	)
	rj := &backupsv1alpha1.RestoreJob{ObjectMeta: metav1.ObjectMeta{Name: "rj", Namespace: resumeTestNS, UID: "rj-uid"}}

	got := r.restoredLeftovers(context.Background(), rj, leftoverRestore(), resumeTestNS)
	want := "; Velero restored tenant-root/PersistentVolumeClaim/vm-disk-sys, tenant-root/PortClaim/vm-instance-a, " +
		"tenant-root/VirtualMachine/vm-instance-a outside Helm, left in place"
	if got != want {
		t.Errorf("restoredLeftovers =\n%q\nwant\n%q", got, want)
	}
}

// A long list is cut, with the count of the rest.
func TestRestoredLeftovers_CapsTheList(t *testing.T) {
	const restore = "tenant-root.rj-abcde"
	var objs []runtime.Object
	for i := range maxRestoredLeftovers + 3 {
		objs = append(objs, restoredObject(pvcGVK, fmt.Sprintf("vm-disk-%02d", i), restore, ""))
	}
	r := newLeftoverReconciler(objs...)
	rj := &backupsv1alpha1.RestoreJob{ObjectMeta: metav1.ObjectMeta{Name: "rj", Namespace: resumeTestNS, UID: "rj-uid"}}

	got := r.restoredLeftovers(context.Background(), rj, leftoverRestore(), resumeTestNS)
	if !strings.Contains(got, "vm-disk-09 and 3 more outside Helm") || strings.Contains(got, "vm-disk-10") {
		t.Errorf("restoredLeftovers = %q, want the first %d and the count of the rest", got, maxRestoredLeftovers)
	}
}

// A resource that was not looked at is named with the command that lists it:
// Secrets, which the controller never lists, and one it is refused. The
// refusal's own text, which names the controller's account, stays out.
func TestRestoredLeftovers_NamesWhatWasNotChecked(t *testing.T) {
	const restore = "tenant-root.rj-abcde"
	r := newLeftoverReconciler(restoredObject(pvcGVK, "vm-disk-sys", restore, ""))
	dyn := r.Interface.(*dynamicfake.FakeDynamicClient)
	dyn.PrependReactor("list", "virtualmachines", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Group: "kubevirt.io", Resource: "virtualmachines"}, "", fmt.Errorf("account x"))
	})
	dyn.PrependReactor("list", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
		t.Error("Secrets were listed")
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, "", nil)
	})
	rj := &backupsv1alpha1.RestoreJob{ObjectMeta: metav1.ObjectMeta{Name: "rj", Namespace: resumeTestNS, UID: "rj-uid"}}
	vr := leftoverRestore()
	vr.Spec.IncludedResources = append(vr.Spec.IncludedResources, "secrets")

	got := r.restoredLeftovers(context.Background(), rj, vr, resumeTestNS)
	want := "; Velero restored tenant-root/PersistentVolumeClaim/vm-disk-sys outside Helm, left in place" +
		"; not checked for restored objects: virtualmachines.kubevirt.io (Forbidden), secrets (never read here)" +
		", list them with: kubectl get virtualmachines.kubevirt.io,secrets -n tenant-root -l velero.io/restore-name=" + restore
	if got != want {
		t.Errorf("restoredLeftovers =\n%q\nwant\n%q", got, want)
	}
}

// Nothing restored outside Helm adds nothing to the message.
func TestRestoredLeftovers_Empty(t *testing.T) {
	r := newLeftoverReconciler()
	rj := &backupsv1alpha1.RestoreJob{ObjectMeta: metav1.ObjectMeta{Name: "rj", Namespace: resumeTestNS, UID: "rj-uid"}}
	if got := r.restoredLeftovers(context.Background(), rj, leftoverRestore(), resumeTestNS); got != "" {
		t.Errorf("restoredLeftovers = %q, want empty", got)
	}
}
