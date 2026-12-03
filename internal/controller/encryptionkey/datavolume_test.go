/*
Copyright 2026 The Cozystack Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package encryptionkey

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/cozystack/cozystack/pkg/encryptionkey/driver"
)

func object(apiVersion, kind, namespace, name string, obj map[string]any) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: obj}
	u.SetAPIVersion(apiVersion)
	u.SetKind(kind)
	u.SetNamespace(namespace)
	u.SetName(name)
	return u
}

func dv(name string, source map[string]any, ann map[string]string) *unstructured.Unstructured {
	return dvIn(name, "plain", source, ann)
}

func dvIn(name, class string, source map[string]any, ann map[string]string) *unstructured.Unstructured {
	u := object("cdi.kubevirt.io/v1beta1", "DataVolume", ns, name, map[string]any{"spec": map[string]any{
		"storage": map[string]any{"storageClassName": class},
		"source":  source,
	}})
	u.SetAnnotations(ann)
	return u
}

func dvFixture(t *testing.T, objs ...client.Object) (client.WithWatch, *DataVolumeReconciler, *record.FakeRecorder) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := storagev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	objs = append(objs, class("tk", "tenant-key"), class("plain", ""),
		&corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "secret"}, Spec: corev1.PersistentVolumeClaimSpec{StorageClassName: ptr.To("tk")}},
		&corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-other", Name: "secret"}, Spec: corev1.PersistentVolumeClaimSpec{StorageClassName: ptr.To("tk")}})
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
	events := record.NewFakeRecorder(8)
	return c, &DataVolumeReconciler{Client: c, Reader: c, Drivers: []driver.Driver{&fakeDriver{name: "fake"}}, Recorder: events}, events
}

func reconcileDV(t *testing.T, r *DataVolumeReconciler, name string) ctrl.Result {
	t.Helper()
	res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: name}})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// A DataVolume restoring a snapshot that does not exist yet is told so and
// looked at again; once the snapshot appears under another key, it is told
// the restore is refused and how to do it.
func TestADataVolumeWaitingForItsSnapshotIsReported(t *testing.T) {
	c, r, events := dvFixture(t, dv("restore", map[string]any{"snapshot": map[string]any{"name": "later"}}, nil))
	if res := reconcileDV(t, r, "restore"); res.RequeueAfter != sourceRecheck {
		t.Fatalf("requeue %v", res.RequeueAfter)
	}
	if e := <-events.Events; !strings.Contains(e, "SourceSnapshotNotFound") || !strings.Contains(e, ns+"/later") {
		t.Fatalf("event %q", e)
	}
	snap := object("snapshot.storage.k8s.io/v1", "VolumeSnapshot", ns, "later", map[string]any{"spec": map[string]any{"source": map[string]any{"persistentVolumeClaimName": "secret"}}})
	if err := c.Create(context.Background(), snap); err != nil {
		t.Fatal(err)
	}
	if res := reconcileDV(t, r, "restore"); res.RequeueAfter != 0 {
		t.Fatalf("requeue %v", res.RequeueAfter)
	}
	if e := <-events.Events; !strings.Contains(e, "RestoreAcrossTenantKeys") || !strings.Contains(e, "then clone that DataVolume") {
		t.Fatalf("event %q", e)
	}
}

func TestACloneAdmittedBeforeItsSourceIsReportedOnlyAcrossKeys(t *testing.T) {
	other := map[string]any{"pvc": map[string]any{"namespace": "tenant-other", "name": "secret"}}
	_, r, events := dvFixture(t,
		dvIn("blind", "tk", other, nil),
		dvIn("copied", "tk", other, map[string]string{"cdi.kubevirt.io/cloneType": "copy"}),
		dvIn("same-key", "tk", map[string]any{"pvc": map[string]any{"name": "secret"}}, nil),
		dv("import", map[string]any{"http": map[string]any{"url": "https://example.org/disk.img"}}, nil),
	)
	for _, name := range []string{"copied", "same-key", "import", "gone"} {
		reconcileDV(t, r, name)
	}
	if len(events.Events) != 0 {
		t.Fatalf("event %q", <-events.Events)
	}
	reconcileDV(t, r, "blind")
	if e := <-events.Events; !strings.Contains(e, "CloneAcrossTenantKeys") {
		t.Fatalf("event %q", e)
	}
}

// A clone of a tenant-key volume into a plain class admitted before its
// source existed is reported, copy or not: the copy would be plaintext.
func TestAPlainClassCloneAdmittedBeforeItsSourceIsReported(t *testing.T) {
	_, r, events := dvFixture(t,
		dv("plain-copy", map[string]any{"pvc": map[string]any{"name": "secret"}}, map[string]string{"cdi.kubevirt.io/cloneType": "copy"}))
	reconcileDV(t, r, "plain-copy")
	if e := <-events.Events; !strings.Contains(e, "TenantKeyToPlainClass") || !strings.Contains(e, "tenant-key StorageClass such as tk") {
		t.Fatalf("event %q", e)
	}
}
