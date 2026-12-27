// SPDX-License-Identifier: Apache-2.0
package backupcontroller

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	strategyv1alpha1 "github.com/cozystack/cozystack/api/backups/strategy/v1alpha1"
	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
	"github.com/cozystack/cozystack/internal/backupcontroller/rabbitmqtypes"
)

const (
	rmqNS      = "tenant-t"
	rmqApp     = "mq"
	rmqCluster = "rabbitmq-mq"
)

// fakeBrokers answers the commands the driver runs in the brokers and records
// them by kind.
type fakeBrokers struct {
	mu      sync.Mutex
	calls   []string
	fail    map[string]error
	block   string
	release string
	// markers is what the volume of a Pod holds; definitions, what is exported.
	markers     map[string]string
	definitions string
	deleted     []string
	imported    string
}

func (f *fakeBrokers) exec(ctx context.Context, _, pod string, stdin io.Reader, stdout io.Writer, command ...string) error {
	line := strings.Join(command, " ")
	switch {
	case strings.Contains(line, rabbitmqSessionScript):
		return f.session(ctx, pod, stdin, stdout)
	case strings.Contains(line, rabbitmqMarkScript):
		return f.call(ctx, "mark", pod)
	case strings.Contains(line, " eval "):
		return f.call(ctx, "arm", pod)
	case command[0] == "cat":
		_, _ = io.WriteString(stdout, f.markers[pod])
		return nil
	case slices.Contains(command, "export_definitions"):
		_, _ = io.WriteString(stdout, f.definitions)
		return nil
	case slices.Contains(command, "delete_user"):
		f.deleted = append(f.deleted, command[len(command)-1])
		return nil
	case strings.HasSuffix(line, " import_definitions /dev/stdin"):
		raw, err := io.ReadAll(stdin)
		f.imported = string(raw)
		return err
	}
	return fmt.Errorf("unexpected command %q", line)
}

// call records a call and gives the outcome set for its kind, which a failure
// has on the broker 1 only.
func (f *fakeBrokers) call(ctx context.Context, kind, pod string) error {
	f.mu.Lock()
	f.calls = append(f.calls, kind)
	block, err := f.block == kind, f.fail[kind]
	f.mu.Unlock()
	if block {
		<-ctx.Done()
		return ctx.Err()
	}
	if strings.HasSuffix(pod, "-1") {
		return err
	}
	return nil
}

func (f *fakeBrokers) session(ctx context.Context, pod string, stdin io.Reader, stdout io.Writer) error {
	_, _ = io.WriteString(stdout, "ready\n")
	for orders := bufio.NewScanner(stdin); orders.Scan(); {
		order := orders.Text()
		if f.block == order {
			_ = f.call(context.Background(), order+" hangs", pod)
			continue
		}
		if err := f.call(ctx, order, pod); err != nil {
			_, _ = io.WriteString(stdout, err.Error()+"\n")
			break
		}
		_, _ = io.WriteString(stdout, map[string]string{"close": "closed", "sync": "synced"}[order]+"\n")
	}
	_ = f.call(ctx, "release", pod)
	report := f.release
	if report == "" {
		report = "released after 900 ms"
	}
	_, err := io.WriteString(stdout, report+"\n")
	return err
}

// order returns the kinds of calls in the order they first came. The brokers
// work in parallel, so one that failed is let go while others are still busy.
func (f *fakeBrokers) order() string {
	var kinds []string
	for _, kind := range f.calls {
		if !slices.Contains(kinds, kind) {
			kinds = append(kinds, kind)
		}
	}
	return strings.Join(kinds, " ")
}

func TestRabbitmqQuiet(t *testing.T) {
	boom := errors.New("boom")
	for _, tc := range []struct {
		name    string
		brokers *fakeBrokers
		cut     error
		want    string
		err     string
	}{
		{name: "clients are let in once the snapshots are cut", brokers: &fakeBrokers{}, want: "mark arm close sync cut release"},
		{name: "one broker cannot be prepared", brokers: &fakeBrokers{fail: map[string]error{"arm": boom}}, want: "mark arm release", err: "prepare the brokers: mq-1: boom"},
		{name: "one broker keeps its clients", brokers: &fakeBrokers{fail: map[string]error{"close": boom}}, want: "mark arm close release", err: `disconnect the clients: mq-1: the broker answered "boom"`},
		{name: "one volume is not synced", brokers: &fakeBrokers{fail: map[string]error{"sync": boom}}, want: "mark arm close sync release", err: `sync the volumes: mq-1: the broker answered "boom"`},
		{name: "the sync hangs", brokers: &fakeBrokers{block: "sync"}, want: "mark arm close sync hangs release", err: "deadline exceeded"},
		{name: "a snapshot fails", brokers: &fakeBrokers{}, cut: boom, want: "mark arm close sync cut release", err: "boom"},
		{name: "a broker opened before it was told", brokers: &fakeBrokers{release: "timeout after 30000 ms"}, want: "mark arm close sync cut release", err: "not kept out until the end: \"timeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := rabbitmqQuiet{exec: tc.brokers.exec, namespace: rmqNS, pods: []string{"mq-0", "mq-1", "mq-2"}, token: "t", limit: 200 * time.Millisecond}
			err := q.snapshot(context.Background(), []string{"m/0", "m/1", "m/2"}, func(context.Context) error {
				tc.brokers.mu.Lock()
				defer tc.brokers.mu.Unlock()
				tc.brokers.calls = append(tc.brokers.calls, "cut")
				return tc.cut
			})
			if n := len(tc.brokers.calls); tc.brokers.calls[n-1] != "release" {
				t.Errorf("the last command is %q", tc.brokers.calls[n-1])
			}
			if got := tc.brokers.order(); got != tc.want {
				t.Errorf("commands = %q, want %q", got, tc.want)
			}
			if tc.err == "" && err != nil || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
				t.Errorf("err = %v, want %q", err, tc.err)
			}
		})
	}
}

// The brokers are opened even when the driver is being shut down.
func TestRabbitmqQuiet_ReleasesWhenCancelled(t *testing.T) {
	brokers := &fakeBrokers{}
	ctx, cancel := context.WithCancel(context.Background())
	q := rabbitmqQuiet{exec: brokers.exec, namespace: rmqNS, pods: []string{"mq-0"}, token: "t", limit: time.Minute}
	err := q.snapshot(ctx, []string{"m/0"}, func(ctx context.Context) error {
		cancel()
		<-ctx.Done()
		return ctx.Err()
	})
	if !errors.Is(err, context.Canceled) || !strings.HasSuffix(brokers.order(), "release") {
		t.Errorf("err = %v, commands = %q", err, brokers.order())
	}
}

func rmqObjects(n int) []client.Object {
	replicas := int32(n)
	group := int64(999)
	objs := []client.Object{
		newRabbitmqCluster(rmqApp, rmqNS, true),
		&corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Namespace: rmqNS, Name: rmqCluster},
			Spec:       corev1.ServiceSpec{Selector: map[string]string{"app.kubernetes.io/name": rmqCluster}},
		},
		&appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{Namespace: rmqNS, Name: rmqCluster + "-server"},
			Spec: appsv1.StatefulSetSpec{Replicas: &replicas, Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				SecurityContext: &corev1.PodSecurityContext{FSGroup: &group},
				Containers:      []corev1.Container{{Name: rabbitmqContainer, Image: "rabbitmq:4"}},
			}}},
			Status: appsv1.StatefulSetStatus{ReadyReplicas: replicas},
		},
	}
	for i := range n {
		pod := fmt.Sprintf("%s-server-%d", rmqCluster, i)
		objs = append(objs,
			&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: rmqNS, Name: pod}, Spec: corev1.PodSpec{NodeName: fmt.Sprintf("node-%d", i)}},
			&corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{Namespace: rmqNS, Name: "persistence-" + pod, Labels: map[string]string{"app.kubernetes.io/name": rmqCluster}},
				Spec: corev1.PersistentVolumeClaimSpec{
					VolumeName: fmt.Sprintf("old-%d", i), AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
					Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("3Gi")}},
				},
				Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
			},
			&corev1.PersistentVolume{
				ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("old-%d", i)},
				Spec:       corev1.PersistentVolumeSpec{PersistentVolumeReclaimPolicy: corev1.PersistentVolumeReclaimDelete},
			},
		)
	}
	return objs
}

func rmqMessagesStrategy() *strategyv1alpha1.Rabbitmq {
	s := newRabbitmqStrategy("messages")
	s.Spec.ArtifactURITemplate = "s3://bkt/{{ .Release.Name }}/{{ .BackupName }}/volumes"
	s.Spec.Template.Spec.Containers[0].Args = []string{"--node={{ .Node }}", "--marker={{ .Marker }}", "--uri={{ .ArtifactURI }}", "--mode={{ .Mode }}"}
	s.Spec.Volumes = &strategyv1alpha1.RabbitmqVolumes{MaxPauseSeconds: 5}
	return s
}

func rmqBackupJob() *backupsv1alpha1.BackupJob {
	now := metav1.Now()
	return &backupsv1alpha1.BackupJob{
		ObjectMeta: metav1.ObjectMeta{Namespace: rmqNS, Name: "b1", UID: "uid-b"},
		Spec:       backupsv1alpha1.BackupJobSpec{ApplicationRef: newRabbitmqRef(rmqApp)},
		Status:     backupsv1alpha1.BackupJobStatus{Phase: backupsv1alpha1.BackupJobPhaseRunning, StartedAt: &now},
	}
}

// cutOnCreate plays the snapshot controller and the storage: a VolumeSnapshot
// gets a content, and is cut at once if asked.
func cutOnCreate(cut bool) interceptor.Funcs {
	return interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
		if u, ok := obj.(*unstructured.Unstructured); ok {
			u.SetUID(types.UID("s-" + u.GetName()))
			content := &unstructured.Unstructured{}
			content.SetGroupVersionKind(volumeSnapshotContentGVK)
			content.SetName("snapcontent-" + string(u.GetUID()))
			if cut {
				_ = unstructured.SetNestedField(content.Object, int64(1767323045000000000), "status", "creationTime")
				_ = unstructured.SetNestedField(u.Object, "2026-01-02T03:04:05Z", "status", "creationTime")
				_ = unstructured.SetNestedField(u.Object, true, "status", "readyToUse")
			}
			if err := c.Create(ctx, content); err != nil {
				return err
			}
		}
		return c.Create(ctx, obj, opts...)
	}}
}

func rmqSnapshots(t *testing.T, c client.Client) []unstructured.Unstructured {
	t.Helper()
	l := &unstructured.UnstructuredList{}
	l.SetGroupVersionKind(volumeSnapshotGVK)
	if err := c.List(context.Background(), l); err != nil {
		t.Fatal(err)
	}
	return l.Items
}

func finishJobs(t *testing.T, c client.Client, cond batchv1.JobConditionType) {
	t.Helper()
	jobs := &batchv1.JobList{}
	if err := c.List(context.Background(), jobs); err != nil {
		t.Fatal(err)
	}
	for i := range jobs.Items {
		jobs.Items[i].Status.Conditions = []batchv1.JobCondition{{Type: cond, Status: corev1.ConditionTrue, Message: "job says so"}}
		if err := c.Status().Update(context.Background(), &jobs.Items[i]); err != nil {
			t.Fatal(err)
		}
	}
}

func TestReconcileRabbitmq_Volumes(t *testing.T) {
	ctx := context.Background()
	j := rmqBackupJob()
	r, _ := newRabbitmqTestEnv(t, newRabbitmqApp(rmqApp, rmqNS), clientfake.NewClientBuilder().
		WithInterceptorFuncs(cutOnCreate(true)).WithObjects(append(rmqObjects(3), j, rmqMessagesStrategy())...))
	brokers := &fakeBrokers{}
	r.execPod = brokers.exec
	resolved := newRabbitmqResolved("messages", nil)
	reconcile := func() {
		t.Helper()
		if err := r.Get(ctx, client.ObjectKeyFromObject(j), j); err != nil {
			t.Fatal(err)
		}
		if _, err := r.reconcileRabbitmq(ctx, j, resolved); err != nil {
			t.Fatal(err)
		}
	}

	reconcile()
	if got := brokers.order(); got != "mark arm close sync release" {
		t.Fatalf("commands = %q", got)
	}
	if got := len(rmqSnapshots(t, r.Client)); got != 3 {
		t.Fatalf("%d snapshots, want 3", got)
	}

	// The brokers going down now must not matter: the data is in the snapshots.
	if err := r.Update(ctx, func() client.Object {
		c := &rabbitmqtypes.RabbitmqCluster{}
		_ = r.Get(ctx, types.NamespacedName{Namespace: rmqNS, Name: rmqCluster}, c)
		c.Status.Conditions[0].Status = metav1.ConditionFalse
		return c
	}()); err != nil {
		t.Fatal(err)
	}
	reconcile()
	job := &batchv1.Job{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: rmqNS, Name: rabbitmqVolumesName(j.UID, 1)}, job); err != nil {
		t.Fatal(err)
	}
	pod := job.Spec.Template.Spec
	if got := strings.Join(pod.Containers[0].Args, " "); got != "--node=1 --marker=uid-b/1 --uri=s3://bkt/mq/b1/volumes --mode=backup" {
		t.Errorf("args = %q", got)
	}
	if got := pod.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms[0].MatchFields[0].Values[0]; got != "node-1" {
		t.Errorf("the Job runs on %q", got)
	}
	if *pod.SecurityContext.FSGroup != 999 || !pod.Containers[0].VolumeMounts[0].ReadOnly {
		t.Errorf("security context %v, mounts %v", pod.SecurityContext, pod.Containers[0].VolumeMounts)
	}
	claim := &corev1.PersistentVolumeClaim{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(job), claim); err != nil {
		t.Fatal(err)
	}
	if claim.Annotations[selectedNodeAnnotation] != "node-1" || claim.Spec.DataSource.Name != job.Name || claim.Spec.VolumeName != "" {
		t.Errorf("claim = %+v", claim)
	}

	finishJobs(t, r.Client, batchv1.JobComplete)
	reconcile()
	if j.Status.Phase != backupsv1alpha1.BackupJobPhaseSucceeded {
		t.Fatalf("phase = %s: %s", j.Status.Phase, j.Status.Message)
	}
	b := &backupsv1alpha1.Backup{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: rmqNS, Name: j.Status.BackupRef.Name}, b); err != nil {
		t.Fatal(err)
	}
	md := b.Spec.DriverMetadata
	if md[rabbitmqMetaReplicas] != "3" || md[rabbitmqMetaImage] != "rabbitmq:4" || md[rabbitmqMetaMarker] != "uid-b" {
		t.Errorf("metadata = %v", md)
	}
	if got := b.Spec.TakenAt.UTC().Format(time.RFC3339); got != "2026-01-02T03:04:05Z" {
		t.Errorf("takenAt = %s", got)
	}
	if left := rmqSnapshots(t, r.Client); len(left) != 0 {
		t.Errorf("%d snapshots are left", len(left))
	}
}

func TestReconcileRabbitmq_VolumesFail(t *testing.T) {
	for _, tc := range []struct {
		name string
		step string
		cut  bool
		jobs batchv1.JobConditionType
		want string
	}{
		{name: "the snapshots do not fit into the pause", want: "was not cut within the pause"},
		{name: "the driver died in the pause", step: rabbitmqStepPause, want: "restarted while the snapshots were being cut"},
		{name: "a volume came out empty", cut: true, jobs: batchv1.JobFailed, want: "cannot store the volume of broker 0: job says so"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			j := rmqBackupJob()
			strategy := rmqMessagesStrategy()
			strategy.Spec.Volumes.MaxPauseSeconds = 1
			objs := append(rmqObjects(1), j, strategy)
			if tc.step != "" {
				j.Annotations = map[string]string{rabbitmqVolumesStepAnnotation: tc.step}
				s := &unstructured.Unstructured{}
				s.SetGroupVersionKind(volumeSnapshotGVK)
				s.SetNamespace(rmqNS)
				s.SetName(rabbitmqVolumesName(j.UID, 0))
				objs = append(objs, s)
			}
			r, _ := newRabbitmqTestEnv(t, newRabbitmqApp(rmqApp, rmqNS), clientfake.NewClientBuilder().
				WithInterceptorFuncs(cutOnCreate(tc.cut)).WithObjects(objs...))
			brokers := &fakeBrokers{}
			r.execPod = brokers.exec
			for range 3 {
				if err := r.Get(ctx, client.ObjectKeyFromObject(j), j); err != nil {
					t.Fatal(err)
				}
				if j.Status.Phase == backupsv1alpha1.BackupJobPhaseFailed {
					break
				}
				if _, err := r.reconcileRabbitmq(ctx, j, newRabbitmqResolved("messages", nil)); err != nil {
					t.Fatal(err)
				}
				if tc.jobs != "" {
					finishJobs(t, r.Client, tc.jobs)
				}
			}
			if j.Status.Phase != backupsv1alpha1.BackupJobPhaseFailed || !strings.Contains(j.Status.Message, tc.want) {
				t.Errorf("phase = %s, message = %q, want %q", j.Status.Phase, j.Status.Message, tc.want)
			}
			if len(brokers.calls) > 0 && brokers.calls[len(brokers.calls)-1] != "release" {
				t.Errorf("commands = %q, want a release at the end", brokers.order())
			}
			if left := rmqSnapshots(t, r.Client); len(left) != 0 {
				t.Errorf("%d snapshots are left", len(left))
			}
			claims := &corev1.PersistentVolumeClaimList{}
			if err := r.List(ctx, claims); err != nil || len(claims.Items) != 1 {
				t.Errorf("claims = %d (%v), want the broker's only", len(claims.Items), err)
			}
		})
	}
}

// playCluster does what the volume binder, the StatefulSet controller and the
// volume reclaimer do between two reconciles.
func playCluster(t *testing.T, c client.Client, start bool) {
	t.Helper()
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	claims := &corev1.PersistentVolumeClaimList{}
	must(c.List(ctx, claims))
	alive := map[types.UID]bool{}
	for i := range claims.Items {
		claim := &claims.Items[i]
		if claim.UID == "" {
			claim.UID = types.UID(claim.Name + "-" + claim.Spec.VolumeName)
			must(c.Update(ctx, claim))
		}
		alive[claim.UID] = true
		if claim.Spec.VolumeName == "" {
			volume := "new-" + claim.Name[len(claim.Name)-1:]
			must(c.Create(ctx, &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: volume}, Spec: corev1.PersistentVolumeSpec{
				PersistentVolumeReclaimPolicy: corev1.PersistentVolumeReclaimDelete, ClaimRef: &corev1.ObjectReference{UID: claim.UID},
			}}))
			claim.Spec.VolumeName = volume
			must(c.Update(ctx, claim))
		}
		pv := &corev1.PersistentVolume{}
		must(c.Get(ctx, types.NamespacedName{Name: claim.Spec.VolumeName}, pv))
		if pv.Spec.ClaimRef == nil {
			pv.Spec.ClaimRef = &corev1.ObjectReference{UID: claim.UID}
			must(c.Update(ctx, pv))
		}
		if pv.Spec.ClaimRef.UID == claim.UID && claim.Status.Phase != corev1.ClaimBound {
			claim.Status.Phase = corev1.ClaimBound
			must(c.Status().Update(ctx, claim))
		}
	}
	volumes := &corev1.PersistentVolumeList{}
	must(c.List(ctx, volumes))
	for i := range volumes.Items {
		pv := &volumes.Items[i]
		if !alive[pv.Spec.ClaimRef.UID] && pv.Spec.PersistentVolumeReclaimPolicy == corev1.PersistentVolumeReclaimDelete {
			must(c.Delete(ctx, pv))
		}
	}
	sts, err := rabbitmqStatefulSet(ctx, c, rmqNS, rmqCluster)
	must(err)
	n := *sts.Spec.Replicas
	for i := range 3 {
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: rmqNS, Name: rabbitmqPod(sts, i)}}
		if n == 0 {
			must(client.IgnoreNotFound(c.Delete(ctx, pod)))
		}
	}
	if n == 0 || start {
		sts.Status.ReadyReplicas = n
		must(c.Status().Update(ctx, sts))
	}
}

const rmqDefinitionsNow = `{"users":[{"name":"admin","password_hash":"now"},{"name":"new","password_hash":"n"}],
"vhosts":[{"name":"/"}],"permissions":[{"user":"admin","vhost":"/"},{"user":"new","vhost":"/"},{"user":"new","vhost":"gone"}]}`

const rmqDefinitionsBackup = `{"users":[{"name":"admin","password_hash":"then"},{"name":"-revoked","password_hash":"r"}],
"vhosts":[{"name":"/"}],"permissions":[{"user":"admin","vhost":"/"},{"user":"-revoked","vhost":"/"}]}`

func rmqVolumesBackup(n int) *backupsv1alpha1.Backup {
	b := rabbitmqBackup(rmqApp)
	b.Namespace = rmqNS
	b.Spec.StrategyRef.Name = "messages"
	b.Spec.DriverMetadata = map[string]string{
		rabbitmqMetaReplicas: fmt.Sprint(n), rabbitmqMetaImage: "rabbitmq:4", rabbitmqMetaMarker: "uid-b",
	}
	b.Status.Artifact = &backupsv1alpha1.BackupArtifact{URI: "s3://bkt/mq/b1/volumes"}
	return b
}

func TestReconcileRabbitmqRestore_Volumes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		marker  string
		starts  bool
		failure string
	}{
		{name: "restored", marker: "uid-b/", starts: true},
		{name: "a broker started on an empty volume", marker: "", starts: true, failure: "does not hold the backup"},
		{name: "the brokers do not start", marker: "uid-b/", starts: false, failure: "did not start on the restored volumes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			rj := rabbitmqRunningRestoreJob("r1", rmqApp)
			rj.Namespace, rj.UID = rmqNS, "uid-r"
			b := rmqVolumesBackup(3)
			_, r := newRabbitmqTestEnv(t, newRabbitmqApp(rmqApp, rmqNS), clientfake.NewClientBuilder().
				WithStatusSubresource(&corev1.PersistentVolumeClaim{}, &appsv1.StatefulSet{}).
				WithObjects(append(rmqObjects(3), rj, b, rmqMessagesStrategy())...))
			brokers := &fakeBrokers{definitions: rmqDefinitionsNow, markers: map[string]string{}}
			for i := range 3 {
				if tc.marker != "" {
					brokers.markers[fmt.Sprintf("%s-server-%d", rmqCluster, i)] = fmt.Sprintf("%s%d", tc.marker, i)
				}
			}
			r.execPod = brokers.exec

			var steps []string
			for range 40 {
				playCluster(t, r.Client, tc.starts || rj.Annotations[rabbitmqVolumesStepAnnotation] == rabbitmqStepRollback)
				if err := r.Get(ctx, client.ObjectKeyFromObject(rj), rj); err != nil {
					t.Fatal(err)
				}
				step := rj.Annotations[rabbitmqVolumesStepAnnotation]
				if len(steps) == 0 || steps[len(steps)-1] != step {
					steps = append(steps, step)
				}
				if rj.Status.CompletedAt != nil {
					break
				}
				svc := &corev1.Service{}
				if err := r.Get(ctx, types.NamespacedName{Namespace: rmqNS, Name: rmqCluster}, svc); err != nil {
					t.Fatal(err)
				}
				detached := svc.Spec.Selector[rabbitmqRestoringSelector] != ""
				if slices.Contains([]string{rabbitmqStepSwap, rabbitmqStepStart, rabbitmqStepFinish}, step) && !detached {
					t.Fatalf("at step %q clients can reach the brokers", step)
				}
				if step == rabbitmqStepStart {
					brokers.definitions = rmqDefinitionsBackup
					if !tc.starts {
						rj.Annotations[rabbitmqVolumesPlanAnnotation] = agePlan(rj.Annotations[rabbitmqVolumesPlanAnnotation])
					}
				}
				if _, err := r.reconcileRabbitmqRestore(ctx, rj, b); err != nil {
					t.Fatalf("at step %q: %v", step, err)
				}
				finishJobs(t, r.Client, batchv1.JobComplete)
			}
			playCluster(t, r.Client, true)

			wantVolume, wantPhase, wantSteps := "new", backupsv1alpha1.RestoreJobPhaseSucceeded, " stop swap start finish"
			if tc.failure != "" {
				wantVolume, wantPhase, wantSteps = "old", backupsv1alpha1.RestoreJobPhaseFailed, " stop swap start rollback"
			}
			if got := strings.Join(steps, " "); got != wantSteps {
				t.Errorf("steps = %q, want %q", got, wantSteps)
			}
			if rj.Status.Phase != wantPhase || !strings.Contains(rj.Status.Message, tc.failure) {
				t.Fatalf("phase = %s: %s", rj.Status.Phase, rj.Status.Message)
			}
			for i := range 3 {
				claim := &corev1.PersistentVolumeClaim{}
				if err := r.Get(ctx, types.NamespacedName{Namespace: rmqNS, Name: fmt.Sprintf("persistence-%s-server-%d", rmqCluster, i)}, claim); err != nil {
					t.Fatal(err)
				}
				if want := fmt.Sprintf("%s-%d", wantVolume, i); claim.Spec.VolumeName != want || claim.Labels["app.kubernetes.io/name"] != rmqCluster {
					t.Errorf("claim %s has volume %s, want %s; labels %v", claim.Name, claim.Spec.VolumeName, want, claim.Labels)
				}
			}
			volumes := &corev1.PersistentVolumeList{}
			if err := r.List(ctx, volumes); err != nil {
				t.Fatal(err)
			}
			for _, pv := range volumes.Items {
				if !strings.HasPrefix(pv.Name, wantVolume) || pv.Spec.PersistentVolumeReclaimPolicy != corev1.PersistentVolumeReclaimDelete {
					t.Errorf("volume %s with policy %s is left", pv.Name, pv.Spec.PersistentVolumeReclaimPolicy)
				}
			}
			sts, err := rabbitmqStatefulSet(ctx, r.Client, rmqNS, rmqCluster)
			if err != nil || *sts.Spec.Replicas != 3 {
				t.Errorf("replicas = %v (%v)", sts.Spec.Replicas, err)
			}
			svc := &corev1.Service{}
			if err := r.Get(ctx, types.NamespacedName{Namespace: rmqNS, Name: rmqCluster}, svc); err != nil || len(svc.Spec.Selector) != 1 {
				t.Errorf("selector = %v (%v)", svc.Spec.Selector, err)
			}
			cluster := &rabbitmqtypes.RabbitmqCluster{}
			if err := r.Get(ctx, types.NamespacedName{Namespace: rmqNS, Name: rmqCluster}, cluster); err != nil || cluster.Labels[rabbitmqPauseLabel] != "" {
				t.Errorf("the operator is still paused: %v (%v)", cluster.Labels, err)
			}
			if tc.failure != "" {
				return
			}
			if got := strings.Join(brokers.deleted, " "); got != "-revoked" {
				t.Errorf("deleted users = %q", got)
			}
			want := `{"users":[{"name":"admin","password_hash":"now"},{"name":"new","password_hash":"n"}],"permissions":[{"user":"new","vhost":"/"}],"topic_permissions":[]}`
			if brokers.imported != want {
				t.Errorf("imported = %s\nwant       %s", brokers.imported, want)
			}
		})
	}
}

// agePlan moves the start of the current step far into the past.
func agePlan(plan string) string {
	_, rest, _ := strings.Cut(strings.TrimPrefix(plan, `{"since":"`), `"`)
	return `{"since":"2020-01-01T00:00:00Z"` + rest
}

// A refusal, and a failure to fill the new volumes, must leave the brokers alone.
func TestReconcileRabbitmqRestore_VolumesNothingTouched(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*backupsv1alpha1.Backup)
		want   string
	}{
		{name: "another number of brokers", change: func(b *backupsv1alpha1.Backup) { b.Spec.DriverMetadata[rabbitmqMetaReplicas] = "1" }, want: "holds 1 brokers and the application has 3"},
		{name: "another version", change: func(b *backupsv1alpha1.Backup) { b.Spec.DriverMetadata[rabbitmqMetaImage] = "rabbitmq:3" }, want: "taken from rabbitmq:3"},
		{name: "another application", change: func(b *backupsv1alpha1.Backup) { b.Spec.ApplicationRef.Name = "other" }, want: "only be restored into the application"},
		{name: "a volume is not filled", change: func(*backupsv1alpha1.Backup) {}, want: "cannot fill the new volume of broker 0: job says so. The brokers were not touched"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			rj := rabbitmqRunningRestoreJob("r1", rmqApp)
			rj.Namespace, rj.UID = rmqNS, "uid-r"
			b := rmqVolumesBackup(3)
			tc.change(b)
			_, r := newRabbitmqTestEnv(t, newRabbitmqApp(rmqApp, rmqNS), clientfake.NewClientBuilder().
				WithObjects(append(rmqObjects(3), rj, b, rmqMessagesStrategy())...))
			brokers := &fakeBrokers{}
			r.execPod = brokers.exec
			for range 2 {
				if rj.Status.CompletedAt != nil {
					break
				}
				if _, err := r.reconcileRabbitmqRestore(ctx, rj, b); err != nil {
					t.Fatal(err)
				}
				finishJobs(t, r.Client, batchv1.JobFailed)
			}
			if rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseFailed || !strings.Contains(rj.Status.Message, tc.want) {
				t.Errorf("phase = %s, message = %q", rj.Status.Phase, rj.Status.Message)
			}
			if len(brokers.calls) != 0 {
				t.Errorf("commands = %q, want none", brokers.order())
			}
			for i := range 3 {
				err := r.Get(ctx, types.NamespacedName{Namespace: rmqNS, Name: rabbitmqVolumesName(rj.UID, i)}, &corev1.PersistentVolumeClaim{})
				if !apierrors.IsNotFound(err) {
					t.Errorf("the new claim %d is left: %v", i, err)
				}
			}
		})
	}
}
