// SPDX-License-Identifier: Apache-2.0

package application

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apiserver/pkg/endpoints/request"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
)

func restoreTestJob(started time.Duration, change func(*backupsv1alpha1.RestoreJob)) *backupsv1alpha1.RestoreJob {
	at := metav1.NewTime(time.Now().Add(-started))
	job := &backupsv1alpha1.RestoreJob{
		ObjectMeta: metav1.ObjectMeta{Name: "restore-1", Namespace: "tenant-foo", UID: "uid-1"},
		Spec:       backupsv1alpha1.RestoreJobSpec{BackupRef: corev1.LocalObjectReference{Name: "backup-1"}},
		Status:     backupsv1alpha1.RestoreJobStatus{Phase: backupsv1alpha1.RestoreJobPhaseRunning, StartedAt: &at},
	}
	if change != nil {
		change(job)
	}
	return job
}

func restoreTestBackup(app string) *backupsv1alpha1.Backup {
	return &backupsv1alpha1.Backup{
		ObjectMeta: metav1.ObjectMeta{Name: "backup-1", Namespace: "tenant-foo"},
		Spec:       backupsv1alpha1.BackupSpec{ApplicationRef: corev1.TypedLocalObjectReference{Kind: "Postgres", Name: app}},
	}
}

// deleteHooks watches what a Delete does to the HelmRelease. Flux skips the
// uninstall when the release is still suspended at the moment it is deleted.
type deleteHooks struct {
	deleted, suspendedAtDelete bool
}

func (h *deleteHooks) wrap(t *testing.T, r *REST, c client.Client) {
	t.Helper()
	w := interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			live := &helmv2.HelmRelease{}
			if err := c.Get(ctx, client.ObjectKeyFromObject(obj), live); err != nil {
				return err
			}
			h.deleted, h.suspendedAtDelete = true, live.Spec.Suspend
			return c.Delete(ctx, obj, opts...)
		},
	})
	r.c, r.w = w, w
}

// TestDelete_DuringRestore: a RestoreJob that keeps the release suspended
// blocks the deletion for as long as it can still act. After it, the release
// is resumed first, so that Flux uninstalls it.
func TestDelete_DuringRestore(t *testing.T) {
	const (
		held    = "held"
		resumed = "resumed"
		asIs    = "deleted suspended"
	)
	marked := func(value string) map[string]string {
		return map[string]string{backupsv1alpha1.CNPGSuspendedByRestoreAnnotation: value}
	}
	for _, tc := range []struct {
		desc  string
		marks map[string]string
		objs  []client.Object
		want  string
	}{
		{desc: "running job named by the mark", marks: marked("uid-1"), objs: []client.Object{restoreTestJob(time.Minute, nil)}, want: held},
		{desc: "running job, target from its Backup", marks: marked("true"), objs: []client.Object{restoreTestJob(time.Minute, nil), restoreTestBackup("pg")}, want: held},
		{desc: "running job, explicit target", marks: marked("true"), objs: []client.Object{restoreTestJob(time.Minute, func(j *backupsv1alpha1.RestoreJob) {
			j.Spec.TargetApplicationRef = &corev1.TypedLocalObjectReference{Kind: "Postgres", Name: "pg"}
		}), restoreTestBackup("other")}, want: held},
		{desc: "running job of a driver without a mark", objs: []client.Object{restoreTestJob(time.Minute, nil), restoreTestBackup("pg")}, want: held},
		{desc: "running job, mark of an earlier one", marks: marked("uid-0"), objs: []client.Object{restoreTestJob(time.Minute, nil), restoreTestBackup("pg")}, want: held},
		{desc: "job being deleted", marks: marked("uid-1"), objs: []client.Object{restoreTestJob(48*time.Hour, func(j *backupsv1alpha1.RestoreJob) {
			now := metav1.Now()
			j.DeletionTimestamp, j.Finalizers = &now, []string{"test/undo"}
			j.Status.Phase = backupsv1alpha1.RestoreJobPhaseFailed
		})}, want: held},
		{desc: "job into another application", marks: marked("true"), objs: []client.Object{restoreTestJob(time.Minute, nil), restoreTestBackup("other")}, want: resumed},
		{desc: "job of another kind", marks: marked("true"), objs: []client.Object{restoreTestJob(time.Minute, func(j *backupsv1alpha1.RestoreJob) {
			j.Spec.TargetApplicationRef = &corev1.TypedLocalObjectReference{Kind: "MariaDB", Name: "pg"}
		})}, want: resumed},
		{desc: "job not started", marks: marked("uid-0"), objs: []client.Object{restoreTestJob(0, func(j *backupsv1alpha1.RestoreJob) {
			j.Status = backupsv1alpha1.RestoreJobStatus{}
		}), restoreTestBackup("pg")}, want: resumed},
		{desc: "failed job", marks: marked("uid-1"), objs: []client.Object{restoreTestJob(time.Minute, func(j *backupsv1alpha1.RestoreJob) {
			j.Status.Phase = backupsv1alpha1.RestoreJobPhaseFailed
		})}, want: resumed},
		{desc: "stuck job", marks: marked("uid-1"), objs: []client.Object{restoreTestJob(27*time.Hour, nil)}, want: resumed},
		{desc: "deleted job", marks: marked("uid-1"), want: resumed},
		{desc: "deleted job, release with accounts", marks: marked("uid-1"), objs: []client.Object{accountTemplate("postgres-pg")}, want: resumed},
		{desc: "suspended by an operator", want: asIs},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			hr := suspendTestHelmRelease(true)
			hr.Annotations = tc.marks
			r, c := newCredentialsTestREST(t, append(tc.objs, hr)...)
			hooks := &deleteHooks{}
			hooks.wrap(t, r, c)
			_, _, err := r.Delete(request.WithNamespace(context.Background(), "tenant-foo"), "pg", nil, &metav1.DeleteOptions{})
			if tc.want == held {
				if !apierrors.IsConflict(err) || !strings.Contains(err.Error(), "restore-1") {
					t.Fatalf("err = %v, want a conflict that names the RestoreJob", err)
				}
				if hooks.deleted {
					t.Error("the release was deleted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !hooks.deleted {
				t.Fatal("the release was not deleted")
			}
			if want := tc.want == asIs; hooks.suspendedAtDelete != want {
				t.Errorf("suspended when deleted = %v, want %v", hooks.suspendedAtDelete, want)
			}
		})
	}
}

// A refused or dry-run deletion must not resume the release.
func TestDelete_AfterRestoreKeepsTheReleaseSuspendedUnlessDeleted(t *testing.T) {
	ctx := request.WithNamespace(context.Background(), "tenant-foo")
	for _, tc := range []struct {
		desc    string
		refuse  bool
		options *metav1.DeleteOptions
	}{
		{desc: "refused by admission", refuse: true, options: &metav1.DeleteOptions{}},
		{desc: "dry run", options: &metav1.DeleteOptions{DryRun: []string{metav1.DryRunAll}}},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			hr := suspendTestHelmRelease(true)
			hr.Annotations = map[string]string{backupsv1alpha1.SuspendedByRestoreAnnotation: "uid-1"}
			r, c := newCredentialsTestREST(t, hr)
			_, _, err := r.Delete(ctx, "pg", func(context.Context, runtime.Object) error {
				if tc.refuse {
					return apierrors.NewForbidden(schema.GroupResource{}, "pg", nil)
				}
				return nil
			}, tc.options)
			if tc.refuse != (err != nil) {
				t.Fatalf("err = %v", err)
			}
			live := &helmv2.HelmRelease{}
			if err := c.Get(ctx, types.NamespacedName{Namespace: "tenant-foo", Name: "postgres-pg"}, live); err != nil {
				t.Fatal(err)
			}
			if !live.Spec.Suspend || live.Annotations[backupsv1alpha1.SuspendedByRestoreAnnotation] == "" {
				t.Error("the release was resumed")
			}
		})
	}
}

// TestDelete_RestoreStartsMeanwhile: a restore that suspends the release after
// it was checked is noticed, whether the first read came from a stale cache or
// the suspension landed right before the delete.
func TestDelete_RestoreStartsMeanwhile(t *testing.T) {
	ctx := request.WithNamespace(context.Background(), "tenant-foo")
	suspend := func(t *testing.T, c client.Client) {
		live := &helmv2.HelmRelease{}
		if err := c.Get(ctx, types.NamespacedName{Namespace: "tenant-foo", Name: "postgres-pg"}, live); err != nil {
			t.Fatal(err)
		}
		if live.Spec.Suspend {
			return
		}
		live.Spec.Suspend = true
		live.Annotations = map[string]string{backupsv1alpha1.CNPGSuspendedByRestoreAnnotation: "uid-1"}
		if err := c.Update(ctx, live); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("stale cache", func(t *testing.T) {
		r, c := newCredentialsTestREST(t, suspendTestHelmRelease(false), restoreTestJob(time.Minute, nil))
		stale := &helmv2.HelmRelease{}
		if err := c.Get(ctx, types.NamespacedName{Namespace: "tenant-foo", Name: "postgres-pg"}, stale); err != nil {
			t.Fatal(err)
		}
		suspend(t, c)
		r.c = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if hr, ok := obj.(*helmv2.HelmRelease); ok {
					stale.DeepCopyInto(hr)
					return nil
				}
				return c.Get(ctx, key, obj, opts...)
			},
		})
		if _, _, err := r.Delete(ctx, "pg", nil, &metav1.DeleteOptions{}); !apierrors.IsConflict(err) || !strings.Contains(err.Error(), "restore-1") {
			t.Fatalf("err = %v, want a conflict that names the RestoreJob", err)
		}
	})
	t.Run("between the check and the delete", func(t *testing.T) {
		r, c := newCredentialsTestREST(t, suspendTestHelmRelease(false), restoreTestJob(time.Minute, nil))
		r.c = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				suspend(t, c)
				return deleteWithPreconditions(ctx, c, obj, opts...)
			},
		})
		if _, _, err := r.Delete(ctx, "pg", nil, &metav1.DeleteOptions{}); !apierrors.IsConflict(err) || !strings.Contains(err.Error(), "restore-1") {
			t.Fatalf("err = %v, want a conflict that names the RestoreJob", err)
		}
	})
	t.Run("Flux writes the resumed release", func(t *testing.T) {
		hr := suspendTestHelmRelease(true)
		hr.Annotations = map[string]string{backupsv1alpha1.SuspendedByRestoreAnnotation: "uid-1"}
		r, c := newCredentialsTestREST(t, hr)
		deletes := 0
		r.c = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				deletes++
				live := &helmv2.HelmRelease{}
				if err := c.Get(ctx, client.ObjectKeyFromObject(obj), live); err != nil {
					return err
				}
				live.Labels["touched"] = "yes"
				if err := c.Update(ctx, live); err != nil {
					return err
				}
				return deleteWithPreconditions(ctx, c, obj, opts...)
			},
		})
		if _, _, err := r.Delete(ctx, "pg", nil, &metav1.DeleteOptions{}); err != nil {
			t.Fatal(err)
		}
		if deletes != 1 {
			t.Errorf("deletes = %d, want 1", deletes)
		}
	})
}

// deleteWithPreconditions applies the resourceVersion precondition, which the
// fake client ignores.
func deleteWithPreconditions(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
	o := &client.DeleteOptions{}
	o.ApplyOptions(opts)
	if p := o.Preconditions; p != nil && p.ResourceVersion != nil {
		live := &helmv2.HelmRelease{}
		if err := c.Get(ctx, client.ObjectKeyFromObject(obj), live); err != nil {
			return err
		}
		if live.ResourceVersion != *p.ResourceVersion {
			return apierrors.NewConflict(schema.GroupResource{Resource: "helmreleases"}, obj.GetName(), errors.New("the object has been modified"))
		}
	}
	return c.Delete(ctx, obj, opts...)
}

// The resume changes the release's resourceVersion, so a precondition the
// caller gave must follow it.
func TestDelete_AfterRestoreWithResourceVersion(t *testing.T) {
	ctx := request.WithNamespace(context.Background(), "tenant-foo")
	hr := suspendTestHelmRelease(true)
	hr.Annotations = map[string]string{backupsv1alpha1.SuspendedByRestoreAnnotation: "uid-1"}
	r, c := newCredentialsTestREST(t, hr)
	key := types.NamespacedName{Namespace: "tenant-foo", Name: "postgres-pg"}
	live := &helmv2.HelmRelease{}
	if err := c.Get(ctx, key, live); err != nil {
		t.Fatal(err)
	}
	rv := live.ResourceVersion
	if _, _, err := r.Delete(ctx, "pg", nil, &metav1.DeleteOptions{Preconditions: &metav1.Preconditions{ResourceVersion: &rv}}); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, key, live); !apierrors.IsNotFound(err) {
		t.Errorf("err = %v, want the release gone", err)
	}
}

// A cluster without the backup CRDs has no restores to wait for.
func TestDelete_SuspendedWithoutBackupCRDs(t *testing.T) {
	r, c := newCredentialsTestREST(t, suspendTestHelmRelease(true))
	r.w = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*backupsv1alpha1.RestoreJobList); ok {
				return &meta.NoKindMatchError{GroupKind: schema.GroupKind{Group: backupsv1alpha1.GroupVersion.Group, Kind: "RestoreJob"}}
			}
			return c.List(ctx, list, opts...)
		},
	})
	if _, _, err := r.Delete(request.WithNamespace(context.Background(), "tenant-foo"), "pg", nil, &metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
}
