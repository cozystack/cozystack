// SPDX-License-Identifier: Apache-2.0
package backupcontroller

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
)

// TestSuspendHelmRelease_Mark: the mark names the RestoreJob that suspended the
// release, a later restore takes it over, and a release an operator suspended
// is left unmarked.
func TestSuspendHelmRelease_Mark(t *testing.T) {
	t.Run("velero", func(t *testing.T) {
		testSuspensionMark(t, backupsv1alpha1.SuspendedByRestoreAnnotation, (*RestoreJobReconciler).suspendHelmRelease)
	})
	t.Run("kubernetes", func(t *testing.T) {
		testSuspensionMark(t, backupsv1alpha1.KubernetesSuspendedByRestoreAnnotation, (*RestoreJobReconciler).suspendHelmReleaseForRestore)
	})
}

func testSuspensionMark(t *testing.T, key string, suspend func(*RestoreJobReconciler, context.Context, string, string, types.UID) error) {
	const ns, name = "tenant-foo", "vm-disk-data"
	for _, tc := range []struct {
		desc      string
		suspended bool
		mark      string
		want      string
	}{
		{desc: "running release", want: "new"},
		{desc: "mark left on a running release", mark: "old", want: "new"},
		{desc: "suspended by an earlier restore", suspended: true, mark: "old", want: "new"},
		{desc: "suspended by this restore", suspended: true, mark: "new", want: "new"},
		{desc: "suspended by an operator", suspended: true},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			hr := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"suspend": tc.suspended}}}
			hr.SetGroupVersionKind(schema.GroupVersionKind{Group: helmReleaseGVR.Group, Version: helmReleaseGVR.Version, Kind: "HelmRelease"})
			hr.SetNamespace(ns)
			hr.SetName(name)
			if tc.mark != "" {
				hr.SetAnnotations(map[string]string{key: tc.mark})
			}
			dyn := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), hr)
			r := &RestoreJobReconciler{Interface: dyn}
			if err := suspend(r, context.Background(), ns, name, "new"); err != nil {
				t.Fatal(err)
			}
			got, err := dyn.Resource(helmReleaseGVR).Namespace(ns).Get(context.Background(), name, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if suspended, _, _ := unstructured.NestedBool(got.Object, "spec", "suspend"); !suspended {
				t.Error("the release is not suspended")
			}
			if mark := got.GetAnnotations()[key]; mark != tc.want {
				t.Errorf("mark = %q, want %q", mark, tc.want)
			}
		})
	}
}
