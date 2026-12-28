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
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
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
	cleared     []string
	unlabelled  bool
	imported    string
}

func (f *fakeBrokers) exec(ctx context.Context, _, pod string, stdin io.Reader, stdout io.Writer, command ...string) error {
	line := strings.Join(command, " ")
	switch {
	case strings.Contains(line, rabbitmqSessionScript):
		return f.session(ctx, pod, stdin, stdout)
	case strings.Contains(line, rabbitmqMarkScript):
		return f.call(ctx, "mark", pod)
	case slices.Contains(command, "check_virtual_hosts"):
		return f.call(ctx, "vhosts", pod)
	case line == "sh -c kill -QUIT 1; kill -QUIT -1":
		return f.call(ctx, "quit", pod)
	case strings.Contains(line, " eval "):
		return f.call(ctx, "arm", pod)
	case line == "cat "+rabbitmqSkipPreStopFile:
		if f.unlabelled {
			return nil
		}
		_, _ = io.WriteString(stdout, "true")
		return f.call(ctx, "label", pod)
	case slices.Contains(command, "clear_permissions"), slices.Contains(command, "clear_topic_permissions"):
		f.cleared = append(f.cleared, strings.Join(command[2:], " "))
		return nil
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
				Containers:      []corev1.Container{{Name: rabbitmqContainer, Image: "rabbitmq:4.2.4"}},
			}}},
			Status: appsv1.StatefulSetStatus{ReadyReplicas: replicas},
		},
	}
	for i := range n {
		pod := fmt.Sprintf("%s-server-%d", rmqCluster, i)
		objs = append(objs,
			&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: rmqNS, Name: pod}, Spec: corev1.PodSpec{NodeName: fmt.Sprintf("node-%d", i)}},
			&corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{Namespace: rmqNS, Name: "persistence-" + pod, UID: types.UID("claim-" + pod), Labels: map[string]string{"app.kubernetes.io/name": rmqCluster}},
				Spec: corev1.PersistentVolumeClaimSpec{
					VolumeName: fmt.Sprintf("old-%d", i), AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
					Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("3Gi")}},
				},
				Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
			},
			&corev1.PersistentVolume{
				ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("old-%d", i)},
				Spec: corev1.PersistentVolumeSpec{
					PersistentVolumeReclaimPolicy: corev1.PersistentVolumeReclaimDelete,
					ClaimRef:                      &corev1.ObjectReference{Namespace: rmqNS, Name: "persistence-" + pod, UID: types.UID("claim-" + pod)},
				},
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
	if got := strings.Join(pod.Containers[0].Args, " "); got != "--node=1 --marker=uid-b/1 --uri=s3://bkt/mq/b1/volumes/uid-b --mode=backup" {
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
	if md[rabbitmqMetaReplicas] != "3" || md[rabbitmqMetaImage] != "rabbitmq:4.2.4" || md[rabbitmqMetaMarker] != "uid-b" {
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
				j.Status.Conditions = []metav1.Condition{{Type: rabbitmqVolumesCondition, Reason: tc.step}}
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
				PersistentVolumeReclaimPolicy: corev1.PersistentVolumeReclaimDelete, ClaimRef: &corev1.ObjectReference{Namespace: rmqNS, Name: claim.Name, UID: claim.UID},
			}}))
			claim.Spec.VolumeName = volume
			must(c.Update(ctx, claim))
		}
		pv := &corev1.PersistentVolume{}
		if err := c.Get(ctx, types.NamespacedName{Name: claim.Spec.VolumeName}, pv); apierrors.IsNotFound(err) {
			continue // lost
		} else {
			must(err)
		}
		if pv.Spec.ClaimRef.UID == "" {
			pv.Spec.ClaimRef.UID = claim.UID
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
		// Without a UID the volume is kept for a claim of that name.
		if pv.Spec.ClaimRef.UID != "" && !alive[pv.Spec.ClaimRef.UID] && pv.Spec.PersistentVolumeReclaimPolicy == corev1.PersistentVolumeReclaimDelete {
			must(c.Delete(ctx, pv))
		}
	}
	sts, err := rabbitmqStatefulSet(ctx, c, rmqNS, rmqCluster)
	must(err)
	n := *sts.Spec.Replicas
	for i := range 5 {
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: rmqNS, Name: rabbitmqPod(sts, i)}}
		if i >= int(n) {
			must(client.IgnoreNotFound(c.Delete(ctx, pod)))
			continue
		}
		if err := c.Create(ctx, pod); !apierrors.IsAlreadyExists(err) {
			must(err)
		}
	}
	if n == 0 || start {
		sts.Status.ReadyReplicas = n
		must(c.Status().Update(ctx, sts))
	}
}

const rmqDefinitionsNow = `{"users":[{"name":"admin","password_hash":"now"},{"name":"new","password_hash":"n"}],
"vhosts":[{"name":"/"}],"permissions":[{"user":"admin","vhost":"/"},{"user":"new","vhost":"/"},{"user":"new","vhost":"gone"}]}`

const rmqDefinitionsBackup = `{"users":[{"name":"admin","password_hash":"then"},{"name":"-revoked","password_hash":"r"},{"name":"new","password_hash":"n"}],
"vhosts":[{"name":"/"},{"name":"old"}],"permissions":[{"user":"admin","vhost":"/"},{"user":"new","vhost":"/"},{"user":"-revoked","vhost":"/"},{"user":"new","vhost":"old"}],
"topic_permissions":[{"user":"new","vhost":"/","exchange":"e"}]}`

func rmqVolumesBackup(n int) *backupsv1alpha1.Backup {
	b := rabbitmqBackup(rmqApp)
	b.Namespace = rmqNS
	b.Spec.StrategyRef.Name = "messages"
	b.Spec.DriverMetadata = map[string]string{
		rabbitmqMetaReplicas: fmt.Sprint(n), rabbitmqMetaImage: "rabbitmq:4.2.4", rabbitmqMetaMarker: "uid-b",
	}
	b.Status.Artifact = &backupsv1alpha1.BackupArtifact{URI: "s3://bkt/mq/b1/volumes"}
	return b
}

// rmqRestore drives a restore through Reconcile, as the manager does, with the
// cluster played in between.
type rmqRestore struct {
	*testing.T
	r       *RestoreJobReconciler
	rj      *backupsv1alpha1.RestoreJob
	b       *backupsv1alpha1.Backup
	brokers *fakeBrokers
	n       int
	// starts tells whether the brokers start on the volumes of the backup.
	starts bool
	steps  []string
}

func newRmqRestore(t *testing.T, n int, change func(client.Object)) *rmqRestore {
	t.Helper()
	x := &rmqRestore{T: t, n: n, starts: true, b: rmqVolumesBackup(n), rj: rabbitmqRunningRestoreJob("r1", rmqApp)}
	x.rj.Namespace, x.rj.UID, x.rj.Finalizers = rmqNS, "uid-r", []string{restoreJobFinalizer}
	objs := append(rmqObjects(n), x.rj, x.b, rmqMessagesStrategy())
	if change != nil {
		for _, o := range objs {
			change(o)
		}
	}
	_, x.r = newRabbitmqTestEnv(t, newRabbitmqApp(rmqApp, rmqNS), clientfake.NewClientBuilder().
		WithStatusSubresource(&corev1.PersistentVolumeClaim{}, &appsv1.StatefulSet{}).WithObjects(objs...).
		WithInterceptorFuncs(interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if claim, ok := obj.(*corev1.PersistentVolumeClaim); ok && claim.Spec.VolumeName != "" {
				pv := &corev1.PersistentVolume{}
				if err := c.Get(ctx, types.NamespacedName{Name: claim.Spec.VolumeName}, pv); err == nil && pv.Spec.ClaimRef.UID != "" {
					t.Errorf("volume %s names another claim, so Kubernetes puts off binding it to %s", pv.Name, claim.Name)
				}
			}
			return c.Create(ctx, obj, opts...)
		}}))
	x.brokers = &fakeBrokers{definitions: rmqDefinitionsNow, markers: map[string]string{}}
	for i := range n {
		x.brokers.markers[fmt.Sprintf("%s-server-%d", rmqCluster, i)] = fmt.Sprintf("uid-b/%d", i)
	}
	x.r.execPod = x.brokers.exec
	return x
}

func (x *rmqRestore) state() *rabbitmqRestoreState {
	x.Helper()
	st, err := x.r.rabbitmqRestoreState(context.Background(), x.rj)
	if err != nil {
		x.Fatal(err)
	}
	if st == nil {
		return &rabbitmqRestoreState{}
	}
	return st
}

// age moves the start of the current step far into the past.
func (x *rmqRestore) age() {
	x.Helper()
	st := x.state()
	st.Since = metav1.NewTime(time.Unix(0, 0))
	if err := x.r.saveRabbitmqRestoreState(context.Background(), x.rj, st); err != nil {
		x.Fatal(err)
	}
}

func (x *rmqRestore) sts() *appsv1.StatefulSet {
	x.Helper()
	sts, err := rabbitmqStatefulSet(context.Background(), x.r.Client, rmqNS, rmqCluster)
	if err != nil {
		x.Fatal(err)
	}
	return sts
}

// breakBroker makes a running broker lose its readiness for good.
func (x *rmqRestore) breakBroker() {
	x.Helper()
	x.starts = false
	sts := x.sts()
	sts.Status.ReadyReplicas--
	if err := x.r.Status().Update(context.Background(), sts); err != nil {
		x.Fatal(err)
	}
}

// reconcile is one pass of the driver alone.
func (x *rmqRestore) reconcile() error {
	_, err := x.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(x.rj)})
	return err
}

// policies returns the reclaim policies of the volumes with this prefix.
func (x *rmqRestore) policies(prefix string) (out []string) {
	x.Helper()
	volumes := &corev1.PersistentVolumeList{}
	if err := x.r.List(context.Background(), volumes); err != nil {
		x.Fatal(err)
	}
	for _, pv := range volumes.Items {
		if strings.HasPrefix(pv.Name, prefix) {
			out = append(out, string(pv.Spec.PersistentVolumeReclaimPolicy))
		}
	}
	return out
}

// tick is one reconcile and all that others do until the next. It returns false
// once the RestoreJob is over or gone.
func (x *rmqRestore) tick() bool {
	x.Helper()
	ctx := context.Background()
	step := x.state().Step
	playCluster(x.T, x.r.Client, x.starts || step == rabbitmqStepRollback)
	if step != "" && (len(x.steps) == 0 || x.steps[len(x.steps)-1] != step) {
		x.steps = append(x.steps, step)
	}
	if step == rabbitmqStepStart {
		x.brokers.definitions = rmqDefinitionsBackup
	}
	if _, err := x.r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(x.rj)}); err != nil {
		x.Fatalf("at step %q: %v", step, err)
	}
	finishJobs(x.T, x.r.Client, batchv1.JobComplete)
	fresh := &backupsv1alpha1.RestoreJob{}
	if err := x.r.Get(ctx, client.ObjectKeyFromObject(x.rj), fresh); err != nil {
		if !apierrors.IsNotFound(err) {
			x.Fatal(err)
		}
		return false
	}
	x.rj = fresh
	return fresh.Status.CompletedAt == nil || fresh.DeletionTimestamp != nil
}

// until runs the restore up to a step.
func (x *rmqRestore) until(step string) {
	x.Helper()
	for range 60 {
		if x.state().Step == step {
			return
		}
		if !x.tick() {
			break
		}
	}
	x.Fatalf("step %q is not reached: %v, %s", step, x.steps, x.rj.Status.Message)
}

func (x *rmqRestore) run() {
	x.Helper()
	for range 60 {
		if !x.tick() {
			playCluster(x.T, x.r.Client, true)
			return
		}
	}
	x.Fatalf("the restore does not end: %v, %+v", x.steps, x.rj.Status)
}

// works checks that the cluster runs, on the volumes with this prefix, and is
// given back to its controllers and clients, with nothing left behind.
func (x *rmqRestore) works(prefix string) {
	x.Helper()
	ctx := context.Background()
	for i := range x.n {
		claim := &corev1.PersistentVolumeClaim{}
		if err := x.r.Get(ctx, types.NamespacedName{Namespace: rmqNS, Name: fmt.Sprintf("persistence-%s-server-%d", rmqCluster, i)}, claim); err != nil {
			x.Fatal(err)
		}
		if want := fmt.Sprintf("%s-%d", prefix, i); claim.Spec.VolumeName != want || claim.Labels["app.kubernetes.io/name"] != rmqCluster {
			x.Errorf("claim %s has volume %s, want %s; labels %v", claim.Name, claim.Spec.VolumeName, want, claim.Labels)
		}
	}
	volumes := &corev1.PersistentVolumeList{}
	if err := x.r.List(ctx, volumes); err != nil {
		x.Fatal(err)
	}
	if len(volumes.Items) != x.n {
		x.Errorf("%d volumes, want %d", len(volumes.Items), x.n)
	}
	for _, pv := range volumes.Items {
		if !strings.HasPrefix(pv.Name, prefix) || pv.Spec.PersistentVolumeReclaimPolicy != corev1.PersistentVolumeReclaimDelete {
			x.Errorf("volume %s with policy %s is left", pv.Name, pv.Spec.PersistentVolumeReclaimPolicy)
		}
	}
	sts, err := rabbitmqStatefulSet(ctx, x.r.Client, rmqNS, rmqCluster)
	if err != nil || int(*sts.Spec.Replicas) != x.n {
		x.Errorf("replicas = %v (%v)", sts.Spec.Replicas, err)
	}
	svc := &corev1.Service{}
	if err := x.r.Get(ctx, types.NamespacedName{Namespace: rmqNS, Name: rmqCluster}, svc); err != nil || len(svc.Spec.Selector) != 1 {
		x.Errorf("selector = %v (%v)", svc.Spec.Selector, err)
	}
	cluster := &rabbitmqtypes.RabbitmqCluster{}
	if err := x.r.Get(ctx, types.NamespacedName{Namespace: rmqNS, Name: rmqCluster}, cluster); err != nil || cluster.Labels[rabbitmqPauseLabel] != "" {
		x.Errorf("the operator is still paused: %v (%v)", cluster.Labels, err)
	}
	pods := &corev1.PodList{}
	if err := x.r.List(ctx, pods); err != nil {
		x.Fatal(err)
	}
	for _, pod := range pods.Items {
		if pod.Labels[rabbitmqSkipPreStopLabel] != "" {
			x.Errorf("%s may still stop without the others", pod.Name)
		}
	}
	if st := x.state(); st.Step != "" {
		x.Errorf("the state is left at step %q", st.Step)
	}
}

func TestReconcileRabbitmqRestore_Volumes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		change  func(*rmqRestore)
		steps   string
		failure string
	}{
		{name: "restored", change: func(*rmqRestore) {}, steps: "stop swap start finish done"},
		{name: "a broker started on an empty volume", change: func(x *rmqRestore) { x.brokers.markers = nil }, steps: "stop swap start rollback done", failure: "does not hold the backup"},
		{name: "a virtual host does not start", change: func(x *rmqRestore) {
			x.brokers.fail = map[string]error{"vhosts": errors.New("exit code 69")}
		}, steps: "stop swap start rollback done", failure: "exit code 69"},
		{name: "the brokers do not start", change: func(x *rmqRestore) { x.starts = false }, steps: "stop swap start rollback done", failure: "waiting for the brokers to start on the restored volumes"},
		{name: "the brokers would wait for each other to stop", change: func(x *rmqRestore) { x.brokers.unlabelled = true }, steps: "stop rollback done", failure: "being prepared to stop"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := newRmqRestore(t, 3, nil)
			tc.change(x)
			for range 60 {
				step := x.state().Step
				svc := &corev1.Service{}
				if err := x.r.Get(context.Background(), types.NamespacedName{Namespace: rmqNS, Name: rmqCluster}, svc); err != nil {
					t.Fatal(err)
				}
				if slices.Contains([]string{rabbitmqStepSwap, rabbitmqStepStart}, step) && svc.Spec.Selector[rabbitmqRestoringSelector] == "" {
					t.Fatalf("at step %q clients can reach the brokers", step)
				}
				if step == rabbitmqStepStart && (!x.starts || x.brokers.fail != nil && rabbitmqReplicas(x.sts()) > 0) || step == rabbitmqStepStop && x.brokers.unlabelled {
					x.age()
				}
				if !x.tick() {
					break
				}
			}
			playCluster(t, x.r.Client, true)
			if got := strings.Join(x.steps, " "); got != tc.steps {
				t.Errorf("steps = %q, want %q", got, tc.steps)
			}
			want, phase := "new", backupsv1alpha1.RestoreJobPhaseSucceeded
			if tc.failure != "" {
				want, phase = "old", backupsv1alpha1.RestoreJobPhaseFailed
			}
			if x.rj.Status.Phase != phase || !strings.Contains(x.rj.Status.Message, tc.failure) {
				t.Fatalf("phase = %s: %s", x.rj.Status.Phase, x.rj.Status.Message)
			}
			x.works(want)
			if tc.failure != "" {
				return
			}
			brokers := x.brokers
			if got := strings.Join(brokers.deleted, " "); got != "-revoked" {
				t.Errorf("deleted users = %q", got)
			}
			if got := strings.Join(brokers.cleared, "; "); got != "clear_topic_permissions -p / -- new e" {
				t.Errorf("cleared permissions = %q", got)
			}
			imported := `{"users":[{"name":"admin","password_hash":"now"},{"name":"new","password_hash":"n"}],"permissions":[{"user":"admin","vhost":"/"},{"user":"new","vhost":"/"}],"topic_permissions":[]}`
			if brokers.imported != imported {
				t.Errorf("imported = %s\nwant       %s", brokers.imported, imported)
			}
		})
	}
}

// Deleting the RestoreJob, at any step, must not leave the brokers stopped.
func TestReconcileRabbitmqRestore_VolumesJobDeleted(t *testing.T) {
	for step, want := range map[string]string{
		rabbitmqStepStop: "old", rabbitmqStepSwap: "old", rabbitmqStepStart: "old", rabbitmqStepRollback: "old", rabbitmqStepFinish: "new", rabbitmqStepDone: "new",
	} {
		t.Run(step, func(t *testing.T) {
			ctx := context.Background()
			x := newRmqRestore(t, 3, nil)
			if step == rabbitmqStepRollback {
				x.brokers.markers = nil
			}
			x.until(step)
			if err := x.r.Delete(ctx, x.rj); err != nil {
				t.Fatal(err)
			}
			x.run()
			if err := x.r.Get(ctx, client.ObjectKeyFromObject(x.rj), &backupsv1alpha1.RestoreJob{}); !apierrors.IsNotFound(err) {
				t.Errorf("the RestoreJob is still there: %v", err)
			}
			x.works(want)
		})
	}
}

// A deleted RestoreJob can outlive our finalizer, held by one of somebody else.
func TestReconcileRabbitmqRestore_VolumesForeignFinalizer(t *testing.T) {
	ctx := context.Background()
	x := newRmqRestore(t, 3, nil)
	x.until(rabbitmqStepStart)
	x.rj.Finalizers = []string{"example.com/hold"}
	if err := x.r.Update(ctx, x.rj); err != nil {
		t.Fatal(err)
	}
	if err := x.r.Delete(ctx, x.rj); err != nil {
		t.Fatal(err)
	}
	for range 60 {
		if x.state().Step == "" {
			break
		}
		x.tick()
	}
	if step := x.state().Step; step != "" {
		t.Fatalf("the restore is left at step %q", step)
	}
	playCluster(t, x.r.Client, true)
	x.works("old")

	before, calls := x.sts().ResourceVersion, x.brokers.order()
	if err := x.reconcile(); err != nil {
		t.Fatal(err)
	}
	if after := x.sts().ResourceVersion; after != before {
		t.Errorf("the StatefulSet was changed after the restore had been undone")
	}
	if again := x.brokers.order(); again != calls {
		t.Errorf("the brokers were called after the restore had been undone: %q, then %q", calls, again)
	}
	x.works("old")
}

// Nor must the Backup or the strategy going away.
func TestReconcileRabbitmqRestore_VolumesBackupDeleted(t *testing.T) {
	x := newRmqRestore(t, 3, nil)
	x.until(rabbitmqStepSwap)
	for _, obj := range []client.Object{x.b, rmqMessagesStrategy()} {
		if err := x.r.Delete(context.Background(), obj); err != nil {
			t.Fatal(err)
		}
	}
	x.run()
	if x.rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseSucceeded {
		t.Errorf("phase = %s: %s", x.rj.Status.Phase, x.rj.Status.Message)
	}
	x.works("new")
}

// With the application gone there is nothing to start; its volumes go too.
func TestReconcileRabbitmqRestore_VolumesApplicationDeleted(t *testing.T) {
	ctx := context.Background()
	x := newRmqRestore(t, 3, nil)
	x.until(rabbitmqStepStart)
	if err := x.r.Delete(ctx, &rabbitmqtypes.RabbitmqCluster{ObjectMeta: metav1.ObjectMeta{Namespace: rmqNS, Name: rmqCluster}}); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		if err := x.r.Delete(ctx, &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: rmqNS, Name: fmt.Sprintf("persistence-%s-server-%d", rmqCluster, i)}}); err != nil {
			t.Fatal(err)
		}
	}
	x.run()
	if !strings.Contains(x.rj.Status.Message, "the application was deleted") {
		t.Errorf("message = %q", x.rj.Status.Message)
	}
	volumes := &corev1.PersistentVolumeList{}
	if err := x.r.List(ctx, volumes); err != nil || len(volumes.Items) != 0 {
		t.Errorf("%d volumes are left (%v)", len(volumes.Items), err)
	}
}

// A claim that takes long to go still holds the only copy of the old data.
func TestReconcileRabbitmqRestore_VolumesOldClaimHangs(t *testing.T) {
	ctx := context.Background()
	x := newRmqRestore(t, 1, func(o client.Object) {
		if c, ok := o.(*corev1.PersistentVolumeClaim); ok {
			c.Finalizers = []string{"kubernetes.io/pvc-protection"}
		}
	})
	x.until(rabbitmqStepSwap)
	x.tick()
	x.tick()
	x.age()
	x.until(rabbitmqStepRollback)
	for range 5 {
		x.tick()
	}
	pv := &corev1.PersistentVolume{}
	if err := x.r.Get(ctx, types.NamespacedName{Name: "old-0"}, pv); err != nil || pv.Spec.PersistentVolumeReclaimPolicy != corev1.PersistentVolumeReclaimRetain {
		t.Fatalf("the old volume has policy %s (%v)", pv.Spec.PersistentVolumeReclaimPolicy, err)
	}
	claim := &corev1.PersistentVolumeClaim{}
	if err := x.r.Get(ctx, types.NamespacedName{Namespace: rmqNS, Name: "persistence-" + rmqCluster + "-server-0"}, claim); err != nil {
		t.Fatal(err)
	}
	claim.Finalizers = nil
	if err := x.r.Update(ctx, claim); err != nil {
		t.Fatal(err)
	}
	x.run()
	x.works("old")
}

// The data from before the restore is the only way back, so it goes last.
func TestReconcileRabbitmqRestore_VolumesOldDataKept(t *testing.T) {
	ctx := context.Background()
	get := func(x *rmqRestore, name string, obj client.Object) {
		x.Helper()
		if err := x.r.Get(ctx, types.NamespacedName{Namespace: rmqNS, Name: name}, obj); err != nil {
			x.Fatal(err)
		}
	}
	claimName := "persistence-" + rmqCluster + "-server-1"
	for name, disturb := range map[string]func(*rmqRestore){
		"a broker is not ready": func(x *rmqRestore) {
			x.breakBroker()
		},
		"a claim is bound to another volume": func(x *rmqRestore) {
			claim := &corev1.PersistentVolumeClaim{}
			get(x, claimName, claim)
			claim.Spec.VolumeName = "old-1"
			if err := x.r.Update(ctx, claim); err != nil {
				x.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			x := newRmqRestore(t, 3, nil)
			x.until(rabbitmqStepStart)
			if err := x.reconcile(); err != nil {
				t.Fatal(err)
			}
			playCluster(t, x.r.Client, true)
			disturb(x)
			for range 5 {
				if !x.tick() {
					t.Fatalf("the RestoreJob ended: %+v", x.rj.Status)
				}
			}
			for i := range 3 {
				pv := &corev1.PersistentVolume{}
				if err := x.r.Get(ctx, types.NamespacedName{Name: fmt.Sprintf("old-%d", i)}, pv); err != nil {
					t.Fatal(err)
				}
				if pv.Spec.PersistentVolumeReclaimPolicy != corev1.PersistentVolumeReclaimRetain {
					t.Errorf("volume %s has policy %s", pv.Name, pv.Spec.PersistentVolumeReclaimPolicy)
				}
			}
		})
	}
}

// Two live claims must not name the same volume.
func TestReconcileRabbitmqRestore_VolumesFilledClaimHangs(t *testing.T) {
	ctx := context.Background()
	x := newRmqRestore(t, 1, nil)
	x.until(rabbitmqStepStop)
	key := types.NamespacedName{Namespace: rmqNS, Name: rabbitmqVolumesName(x.rj.UID, 0)}
	hold := func(finalizers ...string) {
		claim := &corev1.PersistentVolumeClaim{}
		if err := x.r.Get(ctx, key, claim); err != nil {
			t.Fatal(err)
		}
		claim.Finalizers = finalizers
		if err := x.r.Update(ctx, claim); err != nil {
			t.Fatal(err)
		}
	}
	hold("kubernetes.io/pvc-protection")
	x.until(rabbitmqStepSwap)
	for range 5 {
		x.tick()
	}
	claim := &corev1.PersistentVolumeClaim{}
	if err := x.r.Get(ctx, types.NamespacedName{Namespace: rmqNS, Name: "persistence-" + rmqCluster + "-server-0"}, claim); err != nil || claim.Spec.VolumeName != "old-0" {
		t.Errorf("the broker's claim has volume %q (%v)", claim.Spec.VolumeName, err)
	}
	hold()
	x.run()
	x.works("new")
}

// A broker that waits for the others does not stop by itself: in its preStop
// hook, or because the signal came while it was starting.
func TestReconcileRabbitmqRestore_VolumesRollbackStopsBrokers(t *testing.T) {
	ctx := context.Background()
	for name, fail := range map[string]error{"it takes the signal": nil, "it is between two starts": errors.New("container not found")} {
		t.Run(name, func(t *testing.T) {
			x := newRmqRestore(t, 3, nil)
			x.starts = false
			x.until(rabbitmqStepStart)
			x.tick()
			playCluster(t, x.r.Client, false)
			x.age()
			pods := &corev1.PodList{}
			if err := x.r.List(ctx, pods); err != nil || len(pods.Items) != 3 {
				t.Fatalf("%d brokers (%v)", len(pods.Items), err)
			}
			for i := range pods.Items {
				pods.Items[i].Finalizers = []string{"test/hangs"}
				if err := x.r.Update(ctx, &pods.Items[i]); err != nil {
					t.Fatal(err)
				}
			}
			x.brokers.calls, x.brokers.fail = nil, map[string]error{"quit": fail}
			reconcile := func() {
				t.Helper()
				if err := x.reconcile(); err != nil || x.state().Step != rabbitmqStepRollback {
					t.Fatalf("step = %q (%v)", x.state().Step, err)
				}
			}
			reconcile() // the start is late
			reconcile() // to none
			reconcile()
			if len(x.brokers.calls) != 0 {
				t.Errorf("calls = %v for brokers whose containers would start again", x.brokers.calls)
			}
			playCluster(t, x.r.Client, false)
			reconcile()
			if want := []string{"quit", "quit", "quit"}; !slices.Equal(x.brokers.calls, want) {
				t.Errorf("calls = %v, want %v", x.brokers.calls, want)
			}
			for i := range pods.Items {
				claim := &corev1.PersistentVolumeClaim{}
				if err := x.r.Get(ctx, types.NamespacedName{Namespace: rmqNS, Name: fmt.Sprintf("persistence-%s-server-%d", rmqCluster, i)}, claim); err != nil || !strings.HasPrefix(claim.Spec.VolumeName, "new") {
					t.Errorf("a volume is exchanged under a running broker: %s (%v)", claim.Spec.VolumeName, err)
				}
				if err := x.r.Get(ctx, client.ObjectKeyFromObject(&pods.Items[i]), &pods.Items[i]); err != nil {
					t.Fatal(err)
				}
				pods.Items[i].Finalizers = nil
				if err := x.r.Update(ctx, &pods.Items[i]); err != nil {
					t.Fatal(err)
				}
			}
			x.run()
			x.works("old")
		})
	}
}

// The application may be resized while its HelmRelease is suspended. The
// operator applies that once it has the cluster back, and then the driver must
// have nothing left to do with the number of brokers.
func TestReconcileRabbitmqRestore_VolumesResizedMeanwhile(t *testing.T) {
	ctx := context.Background()
	for _, broken := range []bool{false, true} {
		t.Run(fmt.Sprintf("rolled back %t", broken), func(t *testing.T) {
			x := newRmqRestore(t, 3, nil)
			if broken {
				x.brokers.markers = nil
			}
			for range 60 {
				cluster := &rabbitmqtypes.RabbitmqCluster{}
				if err := x.r.Get(ctx, types.NamespacedName{Namespace: rmqNS, Name: rmqCluster}, cluster); err != nil {
					t.Fatal(err)
				}
				if len(x.steps) > 0 && cluster.Labels[rabbitmqPauseLabel] == "" && x.state().Step != rabbitmqStepStop {
					if err := x.r.Patch(ctx, x.sts(), client.RawPatch(types.MergePatchType, []byte(`{"spec":{"replicas":5}}`))); err != nil {
						t.Fatal(err)
					}
					x.starts = false
				}
				if !x.tick() {
					break
				}
			}
			if got := rabbitmqReplicas(x.sts()); got != 5 {
				t.Errorf("replicas = %d", got)
			}
			if x.rj.Status.CompletedAt == nil {
				t.Errorf("the restore does not end: %v", x.steps)
			}
			if got := x.policies(""); !slices.Equal(got, []string{"Delete", "Delete", "Delete"}) {
				t.Errorf("policies = %v", got)
			}
		})
	}
}

// The driver may have to repeat its last pass after that.
func TestReconcileRabbitmqRestore_VolumesReturnedTwice(t *testing.T) {
	ctx := context.Background()
	x := newRmqRestore(t, 3, nil)
	x.brokers.markers = nil
	x.until(rabbitmqStepRollback)
	for {
		own, err := x.r.rabbitmqVolumesInUse(ctx, rmqNS, x.state(), oldRabbitmqVolume)
		if err != nil {
			t.Fatal(err)
		}
		if own {
			break
		}
		x.tick()
	}
	if _, err := x.r.scaleRabbitmq(ctx, rmqNS, rmqCluster, 3, 3); err != nil {
		t.Fatal(err)
	}
	if err := x.r.returnRabbitmq(ctx, x.rj, x.state()); err != nil {
		t.Fatal(err)
	}
	for range 10 {
		if err := x.r.Patch(ctx, x.sts(), client.RawPatch(types.MergePatchType, []byte(`{"spec":{"replicas":5}}`))); err != nil {
			t.Fatal(err)
		}
		if !x.tick() {
			break
		}
		if got := rabbitmqReplicas(x.sts()); got != 5 {
			t.Fatalf("the driver set %d brokers", got)
		}
	}
	if x.rj.Status.CompletedAt == nil {
		t.Errorf("the restore does not end: %v", x.steps)
	}
}

// Whatever goes wrong, the restore ends: on the old volumes, or failed with the
// old data kept.
func TestReconcileRabbitmqRestore_VolumesLimits(t *testing.T) {
	ctx := context.Background()
	refuseClaims := func(x *rmqRestore) func() {
		inner := x.r.Client
		x.r.Client = interceptor.NewClient(inner.(client.WithWatch), interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, ok := obj.(*corev1.PersistentVolumeClaim); ok {
					return errors.New("admission denied")
				}
				return c.Create(ctx, obj, opts...)
			},
		})
		return func() { x.r.Client = inner }
	}
	// untilOver lets every step reach its limit.
	untilOver := func(x *rmqRestore) {
		x.Helper()
		for i := range 60 {
			playCluster(x.T, x.r.Client, x.starts)
			_ = x.reconcile()
			if err := x.r.Get(ctx, client.ObjectKeyFromObject(x.rj), x.rj); err != nil {
				x.Fatal(err)
			}
			if x.rj.Status.Phase == backupsv1alpha1.RestoreJobPhaseFailed {
				return
			}
			if i%8 == 7 && x.state().Step != "" {
				x.age()
			}
		}
		x.Fatalf("the restore does not end, step %q", x.state().Step)
	}
	remove := func(x *rmqRestore) {
		x.Helper()
		if err := x.r.Delete(ctx, x.rj); err != nil {
			x.Fatal(err)
		}
		x.starts = true
		x.run()
	}

	t.Run("the exchange fails and then the rollback", func(t *testing.T) {
		x := newRmqRestore(t, 3, nil)
		x.until(rabbitmqStepSwap)
		allow := refuseClaims(x)
		untilOver(x)
		if m := x.rj.Status.Message; !strings.Contains(m, "admission denied") || !strings.Contains(m, "is kept") {
			t.Errorf("message = %q", m)
		}
		if got := x.policies("old"); !slices.Equal(got, []string{"Retain", "Retain", "Retain"}) {
			t.Errorf("policies of the old volumes = %v", got)
		}
		if got := rabbitmqReplicas(x.sts()); got != 0 {
			t.Errorf("%d brokers would start on empty volumes", got)
		}
		allow()
		remove(x)
		x.works("old")
	})
	t.Run("the exchange fails once", func(t *testing.T) {
		x := newRmqRestore(t, 3, nil)
		x.until(rabbitmqStepSwap)
		allow := refuseClaims(x)
		for range 3 {
			playCluster(t, x.r.Client, true)
			_ = x.reconcile()
		}
		x.age()
		_ = x.reconcile()
		if step := x.state().Step; step != rabbitmqStepRollback {
			t.Errorf("step = %q", step)
		}
		allow()
		x.run()
		x.works("old")
	})
	t.Run("a new volume is lost", func(t *testing.T) {
		x := newRmqRestore(t, 3, nil)
		x.until(rabbitmqStepStart)
		x.starts = false
		if err := x.r.Delete(ctx, &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "new-1"}}); err != nil {
			t.Fatal(err)
		}
		x.age()
		_ = x.reconcile()
		x.run()
		x.works("old")
	})
	t.Run("the brokers do not start on the old volumes either", func(t *testing.T) {
		x := newRmqRestore(t, 3, nil)
		x.until(rabbitmqStepSwap)
		x.starts = false
		untilOver(x)
		if m := x.rj.Status.Message; !strings.Contains(m, "have their data from before the restore again") {
			t.Errorf("message = %q", m)
		}
		playCluster(t, x.r.Client, true)
		x.works("old")
	})
	t.Run("one request fails at the end of the rollback", func(t *testing.T) {
		x := newRmqRestore(t, 3, nil)
		x.brokers.markers = nil
		x.until(rabbitmqStepRollback)
		inner, failed := x.r.Client, false
		x.r.Client = interceptor.NewClient(inner.(client.WithWatch), interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if _, ok := obj.(*corev1.Service); ok && !failed {
					failed = true
					return errors.New("etcdserver: request timed out")
				}
				return c.Patch(ctx, obj, patch, opts...)
			},
		})
		for range 20 {
			playCluster(t, x.r.Client, true)
			_ = x.reconcile()
			if x.state().Step == rabbitmqStepDone {
				break
			}
		}
		if !failed {
			t.Fatal("no request failed")
		}
		x.run()
		x.works("old")
	})
}

// A RestoreJob that failed with the brokers stopped has work left. Another one
// must not start before that is done.
func TestReconcileRabbitmqRestore_VolumesOneAtATime(t *testing.T) {
	ctx := context.Background()
	x := newRmqRestore(t, 3, nil)
	x.until(rabbitmqStepStart)
	st := x.state()
	st.Step = rabbitmqStepRollback
	if err := x.r.saveRabbitmqRestoreState(ctx, x.rj, st); err != nil {
		t.Fatal(err)
	}
	x.rj.Status.Phase = backupsv1alpha1.RestoreJobPhaseFailed
	if err := x.r.Status().Update(ctx, x.rj); err != nil {
		t.Fatal(err)
	}
	if err := x.r.Patch(ctx, x.sts(), client.RawPatch(types.MergePatchType, []byte(`{"spec":{"replicas":0}}`))); err != nil {
		t.Fatal(err)
	}

	second := *x
	second.rj = rabbitmqRunningRestoreJob("r2", rmqApp)
	second.rj.Namespace, second.rj.UID, second.rj.Finalizers = rmqNS, "uid-2", []string{restoreJobFinalizer}
	if err := x.r.Create(ctx, second.rj); err != nil {
		t.Fatal(err)
	}
	second.run()
	if m := second.rj.Status.Message; second.rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseFailed || !strings.Contains(m, "RestoreJob r1 did not finish") {
		t.Errorf("%s: %s", second.rj.Status.Phase, m)
	}
	if got := x.state(); got.Step != rabbitmqStepRollback {
		t.Errorf("the first one is at step %q", got.Step)
	}

	if err := x.r.Delete(ctx, x.rj); err != nil {
		t.Fatal(err)
	}
	x.run()
	x.works("old")
}

// A RestoreJob whose finalizer was removed by hand leaves the brokers as they
// were at that moment. The next one puts that right and goes on.
func TestReconcileRabbitmqRestore_VolumesFinalizerRemoved(t *testing.T) {
	ctx := context.Background()
	for _, step := range []string{rabbitmqStepStop, rabbitmqStepSwap, rabbitmqStepStart, rabbitmqStepRollback, rabbitmqStepFinish} {
		t.Run(step, func(t *testing.T) {
			x := newRmqRestore(t, 3, nil)
			if step == rabbitmqStepRollback {
				x.brokers.markers = nil
			}
			x.until(step)
			x.rj.Finalizers = nil
			if err := x.r.Update(ctx, x.rj); err != nil {
				t.Fatal(err)
			}
			if err := x.r.Delete(ctx, x.rj); err != nil {
				t.Fatal(err)
			}
			x.rj = rabbitmqRunningRestoreJob("r2", rmqApp)
			x.rj.Namespace, x.rj.UID, x.rj.Finalizers = rmqNS, "uid-2", []string{restoreJobFinalizer}
			if err := x.r.Create(ctx, x.rj); err != nil {
				t.Fatal(err)
			}

			for i, done := 0, false; !done; i++ {
				if i == 60 {
					t.Fatal("the first restore does not end")
				}
				var err error
				if done, err = x.r.undoOrphanedRabbitmqRestore(ctx, x.rj, rmqCluster); err != nil {
					t.Fatal(err)
				}
				playCluster(t, x.r.Client, true)
			}
			if step == rabbitmqStepFinish {
				x.works("new")
				return
			}
			x.works("old")

			x.brokers.markers = newRmqRestore(t, 3, nil).brokers.markers
			x.run()
			if x.rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseSucceeded {
				t.Fatalf("%s: %s", x.rj.Status.Phase, x.rj.Status.Message)
			}
			x.works("new")
		})
	}
}

// The next RestoreJob does so before it asks for ready brokers.
func TestReconcileRabbitmqRestore_VolumesFinalizerRemovedBrokersStopped(t *testing.T) {
	ctx := context.Background()
	x := newRmqRestore(t, 3, nil)
	x.until(rabbitmqStepSwap)
	left := x.state()
	x.rj.Finalizers = nil
	if err := x.r.Update(ctx, x.rj); err != nil {
		t.Fatal(err)
	}
	if err := x.r.Delete(ctx, x.rj); err != nil {
		t.Fatal(err)
	}
	cluster := &rabbitmqtypes.RabbitmqCluster{}
	key := types.NamespacedName{Namespace: rmqNS, Name: rmqCluster}
	if err := x.r.Get(ctx, key, cluster); err != nil {
		t.Fatal(err)
	}
	for i := range cluster.Status.Conditions {
		cluster.Status.Conditions[i].Status = metav1.ConditionFalse
	}
	if err := x.r.Update(ctx, cluster); err != nil {
		t.Fatal(err)
	}
	// The same name does not make it the same RestoreJob.
	x.rj = rabbitmqRunningRestoreJob(x.rj.Name, rmqApp)
	x.rj.Namespace, x.rj.UID, x.rj.Finalizers = rmqNS, "uid-2", []string{restoreJobFinalizer}
	if err := x.r.Create(ctx, x.rj); err != nil {
		t.Fatal(err)
	}
	x.tick()
	x.tick()
	if st, err := x.r.storedRabbitmqRestore(ctx, rmqNS, rmqCluster); err != nil || st == nil || st.Step == left.Step {
		t.Errorf("the first restore is not being undone: %+v (%v), %s", st, err, x.rj.Status.Message)
	}
}

// A state whose work is done is not in the way, even if it was not deleted.
func TestReconcileRabbitmqRestore_VolumesDoneStateLeft(t *testing.T) {
	x := newRmqRestore(t, 1, nil)
	other := x.rj.DeepCopy()
	other.UID, other.Name = "uid-0", "r0"
	left := &rabbitmqRestoreState{RestoreJob: "r0", Namespace: rmqNS, Cluster: rmqCluster, Step: rabbitmqStepDone}
	if err := x.r.saveRabbitmqRestoreState(context.Background(), other, left); err != nil {
		t.Fatal(err)
	}
	x.run()
	x.works("new")
}

// A cluster made anew under the same name is not the one being restored.
func TestReconcileRabbitmqRestore_VolumesClusterRecreated(t *testing.T) {
	ctx := context.Background()
	x := newRmqRestore(t, 1, nil)
	x.until(rabbitmqStepSwap)
	cluster := &rabbitmqtypes.RabbitmqCluster{}
	if err := x.r.Get(ctx, types.NamespacedName{Namespace: rmqNS, Name: rmqCluster}, cluster); err != nil {
		t.Fatal(err)
	}
	if err := x.r.Delete(ctx, cluster); err != nil {
		t.Fatal(err)
	}
	cluster.ResourceVersion, cluster.UID = "", "another"
	if err := x.r.Create(ctx, cluster); err != nil {
		t.Fatal(err)
	}
	x.run()
	if !strings.Contains(x.rj.Status.Message, "the application was deleted") {
		t.Errorf("message = %q", x.rj.Status.Message)
	}
}

// RestoreJobs of all applications wait for each other.
func TestPodExecutorOutput_Limited(t *testing.T) {
	limited := false
	e := podExecutor(func(ctx context.Context, _, _ string, _ io.Reader, _ io.Writer, _ ...string) error {
		_, limited = ctx.Deadline()
		return nil
	})
	if _, err := e.output(context.Background(), "ns", "pod", nil, "cat"); err != nil || !limited {
		t.Errorf("limited = %t (%v)", limited, err)
	}
}

// An API server that is briefly unwell is not a reason to give up.
func TestReconcileRabbitmqRestore_VolumesFillRetried(t *testing.T) {
	x := newRmqRestore(t, 1, nil)
	failures := 1
	x.r.Client = interceptor.NewClient(x.r.Client.(client.WithWatch), interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*batchv1.Job); ok && failures > 0 {
				failures--
				return apierrors.NewInternalError(errors.New("etcd is away"))
			}
			return c.Create(ctx, obj, opts...)
		},
	})
	if _, err := x.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(x.rj)}); err == nil {
		t.Error("the error is swallowed")
	}
	x.run()
	x.works("new")
}

// The driver writes to volumes of the whole cluster, so it must take their names
// from nowhere users can write, and refuse those that are not the application's.
func TestReconcileRabbitmqRestore_VolumesOfOthers(t *testing.T) {
	ctx := context.Background()
	victim := func() *corev1.PersistentVolume {
		return &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "victim"}, Spec: corev1.PersistentVolumeSpec{
			PersistentVolumeReclaimPolicy: corev1.PersistentVolumeReclaimRetain,
			ClaimRef:                      &corev1.ObjectReference{Namespace: "other", Name: "db", UID: "claim-db"},
		}}
	}
	untouched := func(t *testing.T, x *rmqRestore) {
		t.Helper()
		pv := &corev1.PersistentVolume{}
		if err := x.r.Get(ctx, types.NamespacedName{Name: "victim"}, pv); err != nil || !equality.Semantic.DeepEqual(pv.Spec, victim().Spec) {
			t.Errorf("the volume is changed: %+v (%v)", pv.Spec, err)
		}
	}

	t.Run("named in annotations", func(t *testing.T) {
		x := newRmqRestore(t, 1, func(o client.Object) {
			if rj, ok := o.(*backupsv1alpha1.RestoreJob); ok {
				rj.Annotations = map[string]string{
					rabbitmqMetaPrefix + "volumes-step": "finish",
					rabbitmqMetaPrefix + "volumes-plan": `{"volumes":[{"claim":"mine","old":{"volume":"victim","policy":"Delete"},"new":{"volume":"victim","policy":"Delete"}}]}`,
				}
			}
		})
		if err := x.r.Create(ctx, victim()); err != nil {
			t.Fatal(err)
		}
		x.tick()
		if step := x.state().Step; step != "" {
			t.Errorf("step = %q", step)
		}
		untouched(t, x)
	})
	for _, step := range []string{rabbitmqStepSwap, rabbitmqStepFinish, rabbitmqStepRollback} {
		t.Run("in the state at "+step, func(t *testing.T) {
			x := newRmqRestore(t, 1, nil)
			if step == rabbitmqStepRollback {
				x.brokers.markers = nil
			}
			x.until(step)
			if err := x.r.Create(ctx, victim()); err != nil {
				t.Fatal(err)
			}
			st := x.state()
			st.Volumes[0].Old = rabbitmqVolumeRef{Volume: "victim", Policy: corev1.PersistentVolumeReclaimDelete}
			if err := x.r.saveRabbitmqRestoreState(ctx, x.rj, st); err != nil {
				t.Fatal(err)
			}
			var err error
			for range 5 {
				playCluster(t, x.r.Client, true)
				if _, err = x.r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(x.rj)}); err != nil {
					break
				}
			}
			if err == nil || !strings.Contains(err.Error(), "victim does not belong to claim") {
				t.Errorf("err = %v", err)
			}
			untouched(t, x)
		})
	}
}

func TestRabbitmqCanOpen(t *testing.T) {
	for _, tc := range []struct{ have, wrote, err string }{
		{"rabbitmq:4.2.4-management", "rabbitmq:4.2.4-management", ""},
		{"mirror:5000/rabbitmq:4.2.5-management", "rabbitmq:4.2.4-management@sha256:aa", ""},
		{"rabbitmq:4.2.10-management", "rabbitmq:4.2.9-management", ""},
		{"rabbitmq:4.2.3-management", "rabbitmq:4.2.4-management", "cannot open its data"},
		{"rabbitmq:4.2.4-management", "rabbitmq:4.1.8-management", "taken from RabbitMQ 4.1"},
		{"rabbitmq:4.1.8-management", "rabbitmq:4.2.4-management", "taken from RabbitMQ 4.2"},
		{"rabbitmq:latest", "rabbitmq:latest", ""},
		{"rabbitmq:latest", "rabbitmq:4.2.4", "have to be the same"},
		{"", "", "have to be the same"},
	} {
		err := rabbitmqCanOpen(tc.have, tc.wrote)
		if tc.err == "" && err != nil || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
			t.Errorf("%s on data of %s: %v, want %q", tc.have, tc.wrote, err, tc.err)
		}
	}
}

// A Backup outlives its BackupJob, so its name may be used again.
func TestReconcileRabbitmq_NameTaken(t *testing.T) {
	for _, strategy := range []*strategyv1alpha1.Rabbitmq{rmqMessagesStrategy(), newRabbitmqStrategy("definitions")} {
		t.Run(strategy.Name, func(t *testing.T) {
			ctx := context.Background()
			j, first := rmqBackupJob(), rmqVolumesBackup(1)
			first.Name = j.Name
			r, _ := newRabbitmqTestEnv(t, newRabbitmqApp(rmqApp, rmqNS), clientfake.NewClientBuilder().
				WithInterceptorFuncs(cutOnCreate(true)).WithObjects(append(rmqObjects(1), j, first, strategy)...))
			brokers := &fakeBrokers{}
			r.execPod = brokers.exec
			if _, err := r.reconcileRabbitmq(ctx, j, newRabbitmqResolved(strategy.Name, nil)); err != nil {
				t.Fatal(err)
			}
			if j.Status.Phase != backupsv1alpha1.BackupJobPhaseFailed || !strings.Contains(j.Status.Message, "already exists") {
				t.Errorf("phase = %s: %s", j.Status.Phase, j.Status.Message)
			}
			jobs := &batchv1.JobList{}
			if err := r.List(ctx, jobs); err != nil || len(jobs.Items)+len(brokers.calls) != 0 {
				t.Errorf("%d Jobs, commands %q (%v)", len(jobs.Items), brokers.order(), err)
			}
		})
	}
}

// The Backup says whether the definitions are stored too, and a list that
// cannot be read counts as a no.
func TestReconcileRabbitmq_VolumesDefinitions(t *testing.T) {
	volume := s3ObjectInfo{Key: "mq/b1/volumes/uid-b/node-0.tar.zst", Size: 10}
	for _, tc := range []struct {
		name string
		s3   fakeS3Lister
		want bool
		size int64
	}{
		{name: "stored", s3: fakeS3Lister{objects: []s3ObjectInfo{{Key: "mq/b1/volumes/uid-b/definitions.json", Size: 3}, volume}}, want: true, size: 13},
		{name: "missing", s3: fakeS3Lister{objects: []s3ObjectInfo{volume}}, size: 10},
		{name: "unknown", s3: fakeS3Lister{err: errors.New("no answer")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			j, creds := rmqBackupJob(), s3CredsSecret(rmqNS, "creds")
			creds.Data["bucketName"], creds.Data["endpoint"] = []byte("bkt"), []byte("s3")
			r, _ := newRabbitmqTestEnv(t, newRabbitmqApp(rmqApp, rmqNS), clientfake.NewClientBuilder().
				WithInterceptorFuncs(cutOnCreate(true)).WithObjects(append(rmqObjects(1), j, rmqMessagesStrategy(), creds)...))
			r.execPod = (&fakeBrokers{}).exec
			r.CredentialsConfig.TargetSecretName = creds.Name
			r.newS3ObjectLister = func(s3Connection) (s3ObjectLister, error) { return &tc.s3, nil }
			for range 3 {
				if err := r.Get(ctx, client.ObjectKeyFromObject(j), j); err != nil {
					t.Fatal(err)
				}
				if _, err := r.reconcileRabbitmq(ctx, j, newRabbitmqResolved("messages", nil)); err != nil {
					t.Fatal(err)
				}
				finishJobs(t, r.Client, batchv1.JobComplete)
			}
			if j.Status.Phase != backupsv1alpha1.BackupJobPhaseSucceeded || tc.s3.calls != map[bool]int{true: 2, false: 1}[tc.s3.err != nil] {
				t.Fatalf("phase = %s: %s; %d lists", j.Status.Phase, j.Status.Message, tc.s3.calls)
			}
			b := &backupsv1alpha1.Backup{}
			if err := r.Get(ctx, client.ObjectKeyFromObject(j), b); err != nil {
				t.Fatal(err)
			}
			if got := rabbitmqBackupHasDefinitions(b); got != tc.want || b.Status.Artifact.SizeBytes != tc.size {
				t.Errorf("definitions = %v, size = %d", got, b.Status.Artifact.SizeBytes)
			}
			ready := apimeta.FindStatusCondition(j.Status.Conditions, "Ready")
			if got := !strings.Contains(ready.Message, "only be restored into the application"); got != tc.want {
				t.Errorf("message = %q", ready.Message)
			}
		})
	}
}

// Another application gets the definitions from a single Job, which has neither
// a broker number nor a volume, and is not stopped.
func TestReconcileRabbitmqRestore_VolumesIntoAnother(t *testing.T) {
	ctx := context.Background()
	rj := rabbitmqRunningRestoreJob("r1", rmqApp)
	rj.Namespace, rj.UID = rmqNS, "uid-r"
	b := rmqVolumesBackup(5)
	b.Spec.ApplicationRef.Name = "other"
	b.Spec.DriverMetadata[rabbitmqMetaDefinitions] = "true"
	strategy := rmqMessagesStrategy()
	strategy.Spec.Template.Spec.Containers[0].Args = []string{"--node={{ with .Node }}{{ . }}{{ end }}", "--uri={{ .ArtifactURI }}", "--mode={{ .Mode }}"}
	_, r := newRabbitmqTestEnv(t, newRabbitmqApp(rmqApp, rmqNS), clientfake.NewClientBuilder().WithObjects(append(rmqObjects(3), rj, b, strategy)...))
	brokers := &fakeBrokers{}
	r.execPod = brokers.exec
	for range 2 {
		if _, err := r.reconcileRabbitmqRestore(ctx, rj, b); err != nil {
			t.Fatal(err)
		}
		finishJobs(t, r.Client, batchv1.JobComplete)
	}
	jobs := &batchv1.JobList{}
	if err := r.List(ctx, jobs); err != nil || len(jobs.Items) != 1 {
		t.Fatalf("%d Jobs (%v), want 1", len(jobs.Items), err)
	}
	pod := jobs.Items[0].Spec.Template.Spec
	if got := strings.Join(pod.Containers[0].Args, " "); got != "--node= --uri=s3://bkt/mq/b1/volumes --mode=restore" || len(pod.Volumes) != 0 {
		t.Errorf("args = %q, volumes = %v", got, pod.Volumes)
	}
	if rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseSucceeded || len(brokers.calls) != 0 {
		t.Errorf("phase = %s: %s; commands %q", rj.Status.Phase, rj.Status.Message, brokers.order())
	}
	if ready := apimeta.FindStatusCondition(rj.Status.Conditions, "Ready"); ready == nil || !strings.Contains(ready.Message, "the messages are not restored") {
		t.Errorf("Ready = %+v", ready)
	}
}

// A refusal, and a failure to fill the new volumes, must leave the brokers alone.
func TestReconcileRabbitmqRestore_VolumesNothingTouched(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*backupsv1alpha1.Backup)
		want   string
	}{
		{name: "another number of brokers", change: func(b *backupsv1alpha1.Backup) { b.Spec.DriverMetadata[rabbitmqMetaReplicas] = "1" }, want: "holds 1 brokers and the application has 3"},
		{name: "another version", change: func(b *backupsv1alpha1.Backup) { b.Spec.DriverMetadata[rabbitmqMetaImage] = "rabbitmq:4.2.5" }, want: "runs the earlier 4.2.4"},
		{name: "another application without the definitions", change: func(b *backupsv1alpha1.Backup) { b.Spec.ApplicationRef.Name = "other" }, want: "only be restored into the application"},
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
