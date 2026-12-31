package backupcontroller

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
)

const jobRunCeilingSeconds = int64(jobStrategyRunCeiling / time.Second)

func boundBackupJob() *backupsv1alpha1.BackupJob {
	started := metav1.NewTime(time.Now().Add(-time.Hour))
	return &backupsv1alpha1.BackupJob{
		ObjectMeta: metav1.ObjectMeta{Name: "test-bj", Namespace: "tenant-test"},
		Spec:       backupsv1alpha1.BackupJobSpec{ApplicationRef: newJobStrategyAppRef("app-test"), BackupClassName: "generic-backup"},
		Status:     backupsv1alpha1.BackupJobStatus{StartedAt: &started, Phase: backupsv1alpha1.BackupJobPhaseRunning},
	}
}

func boundBatchJob(j *backupsv1alpha1.BackupJob, age time.Duration) *batchv1.Job {
	return &batchv1.Job{ObjectMeta: metav1.ObjectMeta{
		Name: jobNameForBackupJob(j), Namespace: j.Namespace, UID: "job-uid",
		CreationTimestamp: metav1.NewTime(time.Now().Add(-age)),
		Labels: map[string]string{
			backupsv1alpha1.OwningJobNameLabel:      j.Name,
			backupsv1alpha1.OwningJobNamespaceLabel: j.Namespace,
		},
	}}
}

func boundPod(job *batchv1.Job, name string, age time.Duration, status corev1.PodStatus) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: job.Namespace, UID: types.UID(name), Labels: job.Labels,
			CreationTimestamp: metav1.NewTime(time.Now().Add(-age)),
			OwnerReferences:   []metav1.OwnerReference{*metav1.NewControllerRef(job, batchv1.SchemeGroupVersion.WithKind("Job"))},
		},
		Status: status,
	}
}

func reconcileBoundJob(t *testing.T, r *BackupJobReconciler, j *backupsv1alpha1.BackupJob) (*backupsv1alpha1.BackupJob, *batchv1.Job) {
	t.Helper()
	ctx := context.Background()
	if _, err := r.reconcileJob(ctx, j, newJobStrategyResolved("generic-strategy", map[string]string{"bucketName": "b"})); err != nil {
		t.Fatalf("reconcileJob: %v", err)
	}
	got := &backupsv1alpha1.BackupJob{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(j), got); err != nil {
		t.Fatalf("get BackupJob: %v", err)
	}
	job := &batchv1.Job{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: j.Namespace, Name: jobNameForBackupJob(j)}, job); err != nil {
		t.Fatalf("get batch Job: %v", err)
	}
	return got, job
}

func jobDeadline(job *batchv1.Job) int64 {
	if job.Spec.ActiveDeadlineSeconds == nil {
		return -1
	}
	return *job.Spec.ActiveDeadlineSeconds
}

// TestReconcileJob_JobCarriesRunCeiling: the backup Job ends on its own, both
// one created now and one an earlier release created without a deadline.
func TestReconcileJob_JobCarriesRunCeiling(t *testing.T) {
	for name, existing := range map[string]bool{"new Job": false, "Job without a deadline": true} {
		t.Run(name, func(t *testing.T) {
			j := boundBackupJob()
			objs := []client.Object{j, newJobStrategy("generic-strategy")}
			if existing {
				objs = append(objs, boundBatchJob(j, time.Minute))
			}
			r, _ := newJobStrategyTestEnv(t, newJobStrategyApp("app-test", "tenant-test"), clientfake.NewClientBuilder().WithObjects(objs...))
			patches := 0
			r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if _, ok := obj.(*batchv1.Job); ok {
						patches++
					}
					return c.Patch(ctx, obj, patch, opts...)
				},
			})
			got, job := reconcileBoundJob(t, r, j)
			if (patches > 0) != existing {
				t.Errorf("the Job was patched %d time(s), want a new Job created with its deadline", patches)
			}
			if jobDeadline(job) != jobRunCeilingSeconds {
				t.Errorf("activeDeadlineSeconds = %d, want %d", jobDeadline(job), jobRunCeilingSeconds)
			}
			if got.Status.Phase != backupsv1alpha1.BackupJobPhaseRunning {
				t.Errorf("phase = %q (%s), want Running", got.Status.Phase, got.Status.Message)
			}
		})
	}
}

// TestReconcileJob_NeverStartedJobIsBounded: a backup Job none of whose pods
// has started a container fails the BackupJob at the start deadline, with the
// cause, and is ended so it cannot run later. Anything that has run is left
// to the run ceiling.
func TestReconcileJob_NeverStartedJobIsBounded(t *testing.T) {
	const past, within = jobStrategyStartDeadline + time.Minute, jobStrategyStartDeadline - time.Minute
	unschedulable := corev1.PodStatus{Phase: corev1.PodPending, Conditions: []corev1.PodCondition{{
		Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: "Unschedulable", Message: "0/3 nodes match the node selector",
	}}}
	waiting := func(reason string) corev1.PodStatus {
		return corev1.PodStatus{Phase: corev1.PodPending, ContainerStatuses: []corev1.ContainerStatus{{
			Name: "backup", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason, Message: "cannot pull"}},
		}}}
	}
	initStatus := func(s corev1.ContainerStatus) corev1.PodStatus {
		st := waiting("PodInitializing")
		st.InitContainerStatuses = []corev1.ContainerStatus{s}
		return st
	}
	failed := corev1.PodStatus{Phase: corev1.PodFailed}

	type pod struct {
		age    time.Duration
		status corev1.PodStatus
	}
	for _, tc := range []struct {
		name       string
		jobAge     time.Duration
		jobStatus  batchv1.JobStatus
		pods       []pod
		jobLabel   string
		wantFailed string
	}{
		{name: "unschedulable within the deadline", jobAge: within, pods: []pod{{within, unschedulable}}},
		{name: "unschedulable past the deadline", jobAge: past, pods: []pod{{past, unschedulable}}, wantFailed: "0/3 nodes match the node selector"},
		{name: "image not pulled past the deadline", jobAge: past, pods: []pod{{past, waiting("ImagePullBackOff")}}, wantFailed: "ImagePullBackOff"},
		{name: "no pod was ever created", jobAge: past, wantFailed: "no pod"},
		{name: "running", jobAge: past, pods: []pod{{past, corev1.PodStatus{Phase: corev1.PodRunning}}}},
		{name: "running, Job labelled after its pod", jobAge: past, jobLabel: "policy.example.com/checked", pods: []pod{{past, corev1.PodStatus{Phase: corev1.PodRunning}}}},
		{name: "init container running", jobAge: past, pods: []pod{{past, initStatus(corev1.ContainerStatus{State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}})}}},
		{name: "init container finished", jobAge: past, pods: []pod{{past, initStatus(corev1.ContainerStatus{State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}})}}},
		{name: "init container restarting", jobAge: past, pods: []pod{{past, initStatus(corev1.ContainerStatus{
			State:                corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
			LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}},
		})}}},
		{name: "retry pod just created", jobAge: 3 * past, pods: []pod{{3 * past, failed}, {time.Minute, unschedulable}}},
		{name: "retry pod past the deadline", jobAge: 3 * past, pods: []pod{{3 * past, failed}, {past, unschedulable}}, wantFailed: "0/3 nodes"},
		{name: "between a failed pod and its retry", jobAge: past, pods: []pod{{past, failed}}},
		{name: "failed pod already deleted", jobAge: past, jobStatus: batchv1.JobStatus{Failed: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j := boundBackupJob()
			job := boundBatchJob(j, tc.jobAge)
			job.Status = tc.jobStatus
			objs := []client.Object{j, newJobStrategy("generic-strategy"), job}
			for i, p := range tc.pods {
				objs = append(objs, boundPod(job, "pod-"+string(rune('a'+i)), p.age, p.status))
			}
			if tc.jobLabel != "" {
				job.Labels = maps.Clone(job.Labels)
				job.Labels[tc.jobLabel] = "true"
			}
			// Another Job's pod under the same labels says nothing about this one.
			stray := boundPod(job, "stray", past, corev1.PodStatus{Phase: corev1.PodRunning})
			stray.OwnerReferences[0].UID = "other"
			objs = append(objs, stray)

			r, _ := newJobStrategyTestEnv(t, newJobStrategyApp("app-test", "tenant-test"), clientfake.NewClientBuilder().WithObjects(objs...))
			got, live := reconcileBoundJob(t, r, j)
			if tc.wantFailed == "" {
				if got.Status.Phase != backupsv1alpha1.BackupJobPhaseRunning {
					t.Fatalf("phase = %q (%s), want Running", got.Status.Phase, got.Status.Message)
				}
				if jobDeadline(live) != jobRunCeilingSeconds {
					t.Errorf("activeDeadlineSeconds = %d, want the run ceiling", jobDeadline(live))
				}
				return
			}
			if got.Status.Phase != backupsv1alpha1.BackupJobPhaseFailed {
				t.Fatalf("phase = %q, want Failed", got.Status.Phase)
			}
			for _, want := range []string{tc.wantFailed, jobStrategyStartDeadline.String()} {
				if !strings.Contains(got.Status.Message, want) {
					t.Errorf("message %q does not mention %q", got.Status.Message, want)
				}
			}
			if jobDeadline(live) != 1 {
				t.Errorf("activeDeadlineSeconds = %d, want 1 so Kubernetes ends the Job", jobDeadline(live))
			}
		})
	}
}

// TestReconcileJob_StartedPodMissedByCacheIsNotFailed: the cache can still
// show pending a pod that has started, so giving up is decided on a live read.
func TestReconcileJob_StartedPodMissedByCacheIsNotFailed(t *testing.T) {
	const past = jobStrategyStartDeadline + time.Minute
	j := boundBackupJob()
	job := boundBatchJob(j, past)
	pod := boundPod(job, "pod", past, corev1.PodStatus{Phase: corev1.PodPending})
	r, _ := newJobStrategyTestEnv(t, newJobStrategyApp("app-test", "tenant-test"),
		clientfake.NewClientBuilder().WithObjects(j, newJobStrategy("generic-strategy"), job, pod))
	r.APIReader = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if err := c.List(ctx, list, opts...); err != nil {
				return err
			}
			if pods, ok := list.(*corev1.PodList); ok {
				for i := range pods.Items {
					pods.Items[i].Status.Phase = corev1.PodRunning
				}
			}
			return nil
		},
	})
	got, live := reconcileBoundJob(t, r, j)
	if got.Status.Phase != backupsv1alpha1.BackupJobPhaseRunning || jobDeadline(live) != jobRunCeilingSeconds {
		t.Fatalf("phase = %q (%s), activeDeadlineSeconds = %d, want the running Job left alone", got.Status.Phase, got.Status.Message, jobDeadline(live))
	}
}

// TestReconcileJob_JobThatCompletesIsNotFailed: a Job that completes between
// the last look at its pods and the write that ends it is recorded as a backup.
func TestReconcileJob_JobThatCompletesIsNotFailed(t *testing.T) {
	const past = jobStrategyStartDeadline + time.Minute
	j := boundBackupJob()
	job := boundBatchJob(j, past)
	job.Spec.ActiveDeadlineSeconds = new(jobRunCeilingSeconds)
	r, _ := newJobStrategyTestEnv(t, newJobStrategyApp("app-test", "tenant-test"),
		clientfake.NewClientBuilder().WithObjects(j, newJobStrategy("generic-strategy"), job))
	plain := r.Client
	r.Client = interceptor.NewClient(plain.(client.WithWatch), interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			live := &batchv1.Job{}
			if err := c.Get(ctx, client.ObjectKeyFromObject(obj), live); err != nil {
				return err
			}
			live.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
			if err := c.Status().Update(ctx, live); err != nil {
				return err
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	})
	if _, err := r.reconcileJob(context.Background(), j, newJobStrategyResolved("generic-strategy", map[string]string{"bucketName": "b"})); !apierrors.IsConflict(err) {
		t.Fatalf("reconcileJob error = %v, want the Conflict", err)
	}
	r.Client = plain
	if got, _ := reconcileBoundJob(t, r, j); got.Status.Phase != backupsv1alpha1.BackupJobPhaseSucceeded {
		t.Fatalf("phase = %q (%s), want Succeeded", got.Status.Phase, got.Status.Message)
	}
}

// TestReconcileJob_DeadlineOfTheTemplateIsUsed: activeDeadlineSeconds of the
// strategy's pod template bounds the Job as a whole, above or below the
// default, and also a Job created without a deadline.
func TestReconcileJob_DeadlineOfTheTemplateIsUsed(t *testing.T) {
	for _, want := range []int64{60, 3 * jobRunCeilingSeconds} {
		for name, existing := range map[string]bool{"new Job": false, "Job without a deadline": true} {
			t.Run(fmt.Sprintf("%s/%d", name, want), func(t *testing.T) {
				j := boundBackupJob()
				strategy := newJobStrategy("generic-strategy")
				strategy.Spec.Template.Spec.ActiveDeadlineSeconds = new(want)
				objs := []client.Object{j, strategy}
				if existing {
					job := boundBatchJob(j, time.Minute)
					job.Spec.Template.Spec.ActiveDeadlineSeconds = new(want)
					objs = append(objs, job)
				}
				r, _ := newJobStrategyTestEnv(t, newJobStrategyApp("app-test", "tenant-test"), clientfake.NewClientBuilder().WithObjects(objs...))
				if _, job := reconcileBoundJob(t, r, j); jobDeadline(job) != want {
					t.Errorf("activeDeadlineSeconds = %d, want %d", jobDeadline(job), want)
				}
			})
		}
	}
}
