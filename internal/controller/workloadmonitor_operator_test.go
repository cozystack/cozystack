package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/cache/informertest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	cozyv1alpha1 "github.com/cozystack/cozystack/api/v1alpha1"
)

var mongoSelector = map[string]string{
	"app.kubernetes.io/name":     "percona-server-mongodb",
	"app.kubernetes.io/instance": "mongodb-test",
}

// newPerconaServerMongoDB builds the object as the PSMDB operator v1.22.0
// leaves it (pkg/controller/perconaservermongodb/status.go, updateStatus): a
// nil status is one the operator never wrote, and observedGeneration < 0
// leaves the field out.
func newPerconaServerMongoDB(name string, labels map[string]string, generation int64, status map[string]any) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(perconaServerMongoDBGVK)
	obj.SetName(name)
	obj.SetNamespace("default")
	obj.SetLabels(labels)
	obj.SetGeneration(generation)
	if status != nil {
		obj.Object["status"] = status
	}
	return obj
}

var reportedJobLabels = map[string]string{
	"app.kubernetes.io/name":                       "percona-server-mongodb",
	"app.kubernetes.io/instance":                   "mongodb-test",
	cozyv1alpha1.WorkloadMonitorReportFailureLabel: "true",
}

func newReadyPod(name string, labels map[string]string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", Labels: labels},
		Status: corev1.PodStatus{Conditions: []corev1.PodCondition{
			{Type: corev1.PodReady, Status: corev1.ConditionTrue},
		}},
	}
}

func inNamespace(namespace string, obj *unstructured.Unstructured) *unstructured.Unstructured {
	obj.SetNamespace(namespace)
	return obj
}

func psmdbStatus(state string, observedGeneration int64, message string) map[string]any {
	status := map[string]any{"state": state}
	if observedGeneration >= 0 {
		status["observedGeneration"] = observedGeneration
	}
	if message != "" {
		status["message"] = message
	}
	return status
}

func withMongos(status map[string]any, mongos map[string]any) map[string]any {
	status["mongos"] = mongos
	return status
}

func withReplsets(status map[string]any, replsets map[string]any) map[string]any {
	status["replsets"] = replsets
	return status
}

func TestPerconaServerMongoDBNotReady(t *testing.T) {
	const authError = "Error: dial: ping mongo: connection() error occurred during connection handshake: auth error"
	const unschedulable = "0/3 nodes are available: 3 Insufficient cpu."
	const crashLoop = "mongod: back-off 40s restarting failed container=mongod; "
	cases := []struct {
		name       string
		generation int64
		status     map[string]any
		want       string
	}{
		{"ready for the current spec", 2, psmdbStatus("ready", 2, ""), ""},
		{"ready for an older spec", 3, psmdbStatus("ready", 2, ""),
			"PerconaServerMongoDB m has not applied its current spec yet"},
		{"ready without observedGeneration", 1, psmdbStatus("ready", -1, ""),
			"PerconaServerMongoDB m has not applied its current spec yet"},
		{"initializing", 2, psmdbStatus("initializing", 2, ""), "PerconaServerMongoDB m is initializing"},
		{"paused", 2, psmdbStatus("paused", 2, ""), "PerconaServerMongoDB m is paused"},
		{"stopping", 2, psmdbStatus("stopping", 2, ""), "PerconaServerMongoDB m is stopping"},
		{"state this controller does not know", 2, psmdbStatus("sharding", 2, ""), "PerconaServerMongoDB m is sharding"},
		{"error carries the operator message", 2, psmdbStatus("error", 2, authError), "PerconaServerMongoDB m: " + authError},
		// The operator does not move observedGeneration on a failed reconcile,
		// so the error of the new spec comes with the old generation.
		{"error of a spec it could not apply", 3, psmdbStatus("error", 2, authError), "PerconaServerMongoDB m: " + authError},
		{"error without a message", 2, psmdbStatus("error", 2, ""), "PerconaServerMongoDB m is error"},
		{"no state yet", 1, map[string]any{}, "PerconaServerMongoDB m has not reported a state yet"},
		{"no status at all", 1, nil, "PerconaServerMongoDB m has not reported a state yet"},
		// rsStatus reports an unschedulable pod, or the message of a waiting
		// container, on its replica set and leaves the top-level state at
		// initializing with no message.
		{"replica set error behind initializing", 2,
			withReplsets(psmdbStatus("initializing", 2, ""), map[string]any{
				"rs0": map[string]any{"status": "error", "message": unschedulable},
			}),
			"PerconaServerMongoDB m is initializing: replset rs0: " + unschedulable},
		{"replica sets in name order, the ready one and the silent one left out", 2,
			withReplsets(psmdbStatus("initializing", 2, ""), map[string]any{
				"rs1": map[string]any{"status": "initializing", "message": crashLoop},
				"rs0": map[string]any{"status": "error", "message": unschedulable},
				"cfg": map[string]any{"status": "ready", "message": "stale"},
				"rs2": map[string]any{"status": "initializing"},
			}),
			"PerconaServerMongoDB m is initializing: replset rs0: " + unschedulable + "; replset rs1: " + strings.TrimSuffix(crashLoop, "; ")},
		{"replica set message behind an error without one", 2,
			withReplsets(psmdbStatus("error", 2, ""), map[string]any{
				"rs0": map[string]any{"status": "error", "message": unschedulable},
			}),
			"PerconaServerMongoDB m is error: replset rs0: " + unschedulable},
		{"replica set message behind an older spec", 3,
			withReplsets(psmdbStatus("initializing", 2, ""), map[string]any{
				"rs0": map[string]any{"status": "error", "message": unschedulable},
			}),
			"PerconaServerMongoDB m has not applied its current spec yet: replset rs0: " + unschedulable},
		{"the operator message is the whole story", 2,
			withReplsets(psmdbStatus("error", 2, authError), map[string]any{
				"rs0": map[string]any{"status": "error", "message": unschedulable},
			}),
			"PerconaServerMongoDB m: " + authError},
		// mongosStatus reports the same on the mongos routers and never sets
		// error there.
		{"mongos message behind initializing", 2,
			withMongos(withReplsets(psmdbStatus("initializing", 2, ""), map[string]any{
				"rs0": map[string]any{"status": "error", "message": unschedulable},
			}), map[string]any{"status": "initializing", "message": crashLoop}),
			"PerconaServerMongoDB m is initializing: mongos: " + strings.TrimSuffix(crashLoop, "; ") + "; replset rs0: " + unschedulable},
		{"ready mongos with a stale message", 2,
			withMongos(psmdbStatus("initializing", 2, ""), map[string]any{"status": "ready", "message": "stale"}),
			"PerconaServerMongoDB m is initializing"},
		{"ready with a stale replica set message", 2,
			withReplsets(psmdbStatus("ready", 2, ""), map[string]any{
				"rs0": map[string]any{"status": "ready", "message": "stale"},
			}),
			""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := perconaServerMongoDBNotReady(newPerconaServerMongoDB("m", nil, tc.generation, tc.status))
			if got != tc.want {
				t.Errorf("perconaServerMongoDBNotReady() = %q, want %q", got, tc.want)
			}
		})
	}
}

// withStorage sets the sizes in the spec, keyed by replica set name with "cfg"
// for the config servers, and records requested in the annotation as is.
func withStorage(obj *unstructured.Unstructured, requested string, sizes map[string]any) *unstructured.Unstructured {
	if requested != "" {
		obj.SetAnnotations(map[string]string{cozyv1alpha1.WorkloadMonitorRequestedStorageAnnotation: requested})
	}
	volumeSpec := func(size any) map[string]any {
		if size == nil {
			return map[string]any{"emptyDir": map[string]any{}}
		}
		return map[string]any{"persistentVolumeClaim": map[string]any{
			"resources": map[string]any{"requests": map[string]any{"storage": size}},
		}}
	}
	spec := map[string]any{}
	var replsets []any
	for _, name := range slices.Sorted(maps.Keys(sizes)) {
		if name == "cfg" {
			spec["sharding"] = map[string]any{"configsvrReplSet": map[string]any{"volumeSpec": volumeSpec(sizes[name])}}
			continue
		}
		replsets = append(replsets, map[string]any{"name": name, "volumeSpec": volumeSpec(sizes[name])})
	}
	spec["replsets"] = replsets
	obj.Object["spec"] = spec
	return obj
}

func TestPerconaServerMongoDBNotReady_RefusedResize(t *testing.T) {
	const hint = "; the operator could not expand the volumes: check the storage quota and that the StorageClass allows expansion, then set the old size back and raise it again, or request a different size"
	cases := []struct {
		name      string
		requested string
		sizes     map[string]any
		want      string
	}{
		{"applied", `{"rs0":"2Gi"}`, map[string]any{"rs0": "2Gi"}, ""},
		{"applied, written in another unit", `{"rs0":"2Gi"}`, map[string]any{"rs0": "2048Mi"}, ""},
		// The chart renders a size given in bytes as a float.
		{"applied, given in bytes", `{"rs0":"1.073741824e+09"}`, map[string]any{"rs0": "1Gi"}, ""},
		{"applied, a number in the spec", `{"rs0":"1Gi"}`, map[string]any{"rs0": int64(1073741824)}, ""},
		{"put back", `{"rs0":"2Gi"}`, map[string]any{"rs0": "1Gi"},
			"PerconaServerMongoDB m kept the old storage size: replset rs0 has 1Gi, requested 2Gi" + hint},
		// "10Gi" sorts before "9Gi" as a string.
		{"put back, compared as quantities", `{"rs0":"10Gi"}`, map[string]any{"rs0": "9Gi"},
			"PerconaServerMongoDB m kept the old storage size: replset rs0 has 9Gi, requested 10Gi" + hint},
		{"put back on one shard", `{"cfg":"3Gi","rs0":"10Gi","rs1":"20Gi"}`, map[string]any{"cfg": "3Gi", "rs0": "10Gi", "rs1": "15Gi"},
			"PerconaServerMongoDB m kept the old storage size: replset rs1 has 15Gi, requested 20Gi" + hint},
		{"put back on the config servers and a shard", `{"cfg":"5Gi","rs0":"20Gi"}`, map[string]any{"cfg": "3Gi", "rs0": "10Gi"},
			"PerconaServerMongoDB m kept the old storage size: replset cfg has 3Gi, requested 5Gi; replset rs0 has 10Gi, requested 20Gi" + hint},
		{"raised in the resource by hand", `{"rs0":"1Gi"}`, map[string]any{"rs0": "2Gi"}, ""},
		{"rendered by a chart that records no size", "", map[string]any{"rs0": "1Gi"}, ""},
		{"a replica set with no recorded size", `{"rs0":"1Gi"}`, map[string]any{"rs0": "1Gi", "rs1": "1Gi"}, ""},
		{"a replica set without a claim", `{"rs0":"1Gi"}`, map[string]any{"rs0": nil}, ""},
		{"unreadable record", `{`, map[string]any{"rs0": "1Gi"},
			"PerconaServerMongoDB m: reading annotation workloads.cozystack.io/requested-storage: unexpected end of JSON input"},
		{"unreadable requested size", `{"rs0":"big"}`, map[string]any{"rs0": "1Gi"},
			`PerconaServerMongoDB m: reading the requested storage "big" of replset rs0: ` + resource.ErrFormatWrong.Error()},
		{"unreadable requested size of the config servers", `{"cfg":"big","rs0":"1Gi"}`, map[string]any{"cfg": "3Gi", "rs0": "1Gi"},
			`PerconaServerMongoDB m: reading the requested storage "big" of replset cfg: ` + resource.ErrFormatWrong.Error()},
		{"unreadable size in the spec", `{"rs0":"1Gi"}`, map[string]any{"rs0": "big"},
			`PerconaServerMongoDB m: reading the storage "big" of replset rs0: ` + resource.ErrFormatWrong.Error()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			obj := withStorage(newPerconaServerMongoDB("m", nil, 3, psmdbStatus("ready", 3, "")), tc.requested, tc.sizes)
			if got := perconaServerMongoDBNotReady(obj); got != tc.want {
				t.Errorf("perconaServerMongoDBNotReady() = %q, want %q", got, tc.want)
			}
		})
	}
}

// A volume the CSI driver expands after the operator gave up on it leaves the
// operator failing on the size it put back itself, so its error alone would not
// mention the size the tenant asked for.
func TestPerconaServerMongoDBNotReady_RefusedResizeFollowsTheOperatorState(t *testing.T) {
	const refused = "; PerconaServerMongoDB m kept the old storage size: replset rs0 has 1Gi, requested 2Gi; "
	const smaller = "Error: requested storage (1Gi) is less than actual storage (2Gi)"
	for _, tc := range []struct {
		status map[string]any
		want   string
	}{
		{psmdbStatus("error", 3, smaller), "PerconaServerMongoDB m: " + smaller + refused},
		{psmdbStatus("ready", 2, ""), "PerconaServerMongoDB m has not applied its current spec yet" + refused},
		{psmdbStatus("initializing", 3, ""), "PerconaServerMongoDB m is initializing" + refused},
	} {
		obj := withStorage(newPerconaServerMongoDB("m", nil, 3, tc.status), `{"rs0":"2Gi"}`, map[string]any{"rs0": "1Gi"})
		if got := perconaServerMongoDBNotReady(obj); !strings.HasPrefix(got, tc.want) {
			t.Errorf("perconaServerMongoDBNotReady() = %q, want it to start with %q", got, tc.want)
		}
	}
}

type operatorMonitorCase struct {
	withReader bool
	syncing    bool
	absent     bool
	// noDataVolumeReader leaves the DataVolumes unread, as before CDI is
	// installed, so their stored verdict would stand.
	noDataVolumeReader bool
	// reverseList hands the operator resources back in reverse name order,
	// which a cache is free to do; the fake client sorts by name.
	reverseList bool
	listErr     error
	status      cozyv1alpha1.WorkloadMonitorStatus
	objs        []client.Object
}

// reconcileOperatorMonitor reconciles a monitor that selects one ready pod, so
// only an operator resource or a stored verdict can make it not operational.
func reconcileOperatorMonitor(t *testing.T, tc operatorMonitorCase) (*cozyv1alpha1.WorkloadMonitor, reconcile.Result, []string, error) {
	t.Helper()
	s := newTestScheme()
	monitor := &cozyv1alpha1.WorkloadMonitor{
		ObjectMeta: metav1.ObjectMeta{Name: "mongodb-test", Namespace: "default"},
		Spec:       cozyv1alpha1.WorkloadMonitorSpec{Selector: mongoSelector, MinReplicas: ptr.To[int32](1)},
		Status:     tc.status,
	}
	pod := newReadyPod("mongodb-test-rs0-0", mongoSelector)
	builder := fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(append([]client.Object{monitor, pod}, tc.objs...)...).
		WithStatusSubresource(monitor)
	if tc.listErr != nil || tc.reverseList {
		builder = builder.WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				u, ok := list.(*unstructured.UnstructuredList)
				if !ok || u.GroupVersionKind().Group != perconaServerMongoDBGVK.Group {
					return c.List(ctx, list, opts...)
				}
				if tc.listErr != nil {
					return tc.listErr
				}
				if err := c.List(ctx, list, opts...); err != nil {
					return err
				}
				slices.Reverse(u.Items)
				return nil
			},
		})
	}
	fakeClient := builder.Build()
	recorder := record.NewFakeRecorder(10)
	reconciler := &WorkloadMonitorReconciler{Client: fakeClient, Scheme: s, Recorder: recorder}
	// Both kinds are read through the fake client: a DataVolume read that
	// finds none must not clear an operator verdict.
	if !tc.noDataVolumeReader {
		reconciler.dataVolumes.reader = fakeClient
	}
	if tc.withReader {
		reconciler.operatorResources[0].reader = fakeClient
	}
	reconciler.operatorResources[0].syncing = tc.syncing
	reconciler.operatorResources[0].absent = tc.absent
	req := reconcile.Request{NamespacedName: types.NamespacedName{Name: monitor.Name, Namespace: monitor.Namespace}}
	result, err := reconciler.Reconcile(context.TODO(), req)
	updated := &cozyv1alpha1.WorkloadMonitor{}
	if gerr := fakeClient.Get(context.TODO(), req.NamespacedName, updated); gerr != nil {
		t.Fatalf("Failed to get updated WorkloadMonitor: %v", gerr)
	}
	close(recorder.Events)
	var events []string
	for e := range recorder.Events {
		events = append(events, e)
	}
	return updated, result, events, err
}

func TestReconcile_OperatorResourceDecidesOperational(t *testing.T) {
	cases := []struct {
		name        string
		obj         *unstructured.Unstructured
		operational bool
		message     string
	}{
		{"ready", newPerconaServerMongoDB("mongodb-test", mongoSelector, 2, psmdbStatus("ready", 2, "")), true, ""},
		{"initializing", newPerconaServerMongoDB("mongodb-test", mongoSelector, 2, psmdbStatus("initializing", 2, "")), false,
			"PerconaServerMongoDB mongodb-test is initializing"},
		{"current spec not applied", newPerconaServerMongoDB("mongodb-test", mongoSelector, 3, psmdbStatus("ready", 2, "")), false,
			"PerconaServerMongoDB mongodb-test has not applied its current spec yet"},
		{"error", newPerconaServerMongoDB("mongodb-test", mongoSelector, 2, psmdbStatus("error", 2, "Error: auth failed")), false,
			"PerconaServerMongoDB mongodb-test: Error: auth failed"},
		{"outside the selector", newPerconaServerMongoDB("other", map[string]string{"app.kubernetes.io/instance": "other"}, 2, psmdbStatus("error", 2, "Error: x")), true, ""},
		// Tenants name their applications alike, so the same labels show up in
		// another namespace.
		{"another tenant's namespace", inNamespace("tenant-other", newPerconaServerMongoDB("mongodb-test", mongoSelector, 2, psmdbStatus("error", 2, "Error: x"))), true, ""},
		{"several unsettled, in a stable order", nil, false,
			"PerconaServerMongoDB mongodb-a is initializing; PerconaServerMongoDB mongodb-b is paused"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			objs := []client.Object{tc.obj}
			if tc.obj == nil {
				objs = []client.Object{
					newPerconaServerMongoDB("mongodb-b", mongoSelector, 2, psmdbStatus("paused", 2, "")),
					newPerconaServerMongoDB("mongodb-a", mongoSelector, 2, psmdbStatus("initializing", 2, "")),
				}
			}
			got, _, _, err := reconcileOperatorMonitor(t, operatorMonitorCase{withReader: true, reverseList: true, objs: objs})
			if err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			if got.Status.Operational == nil || *got.Status.Operational != tc.operational || got.Status.Message != tc.message {
				t.Fatalf("Operational=%v Message=%q, want %v and %q", got.Status.Operational, got.Status.Message, tc.operational, tc.message)
			}
			wantReason := ""
			if tc.message != "" {
				wantReason = cozyv1alpha1.WorkloadMonitorReasonOperatorResourceNotReady
			}
			if got.Status.Reason != wantReason {
				t.Errorf("Reason = %q, want %q", got.Status.Reason, wantReason)
			}
		})
	}
}

func TestReconcile_SettledOperatorResourceClearsTheLastVerdict(t *testing.T) {
	for _, noDataVolumeReader := range []bool{false, true} {
		t.Run(fmt.Sprintf("DataVolumes unread=%v", noDataVolumeReader), func(t *testing.T) {
			got, _, _, err := reconcileOperatorMonitor(t, operatorMonitorCase{
				withReader:         true,
				noDataVolumeReader: noDataVolumeReader,
				status: cozyv1alpha1.WorkloadMonitorStatus{
					Operational: ptr.To(false),
					Message:     "PerconaServerMongoDB mongodb-test is initializing",
					Reason:      cozyv1alpha1.WorkloadMonitorReasonOperatorResourceNotReady,
				},
				objs: []client.Object{newPerconaServerMongoDB("mongodb-test", mongoSelector, 2, psmdbStatus("ready", 2, ""))},
			})
			if err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			if !*got.Status.Operational || got.Status.Message != "" || got.Status.Reason != "" {
				t.Errorf("Operational=%v Message=%q Reason=%q, want the verdict cleared", *got.Status.Operational, got.Status.Message, got.Status.Reason)
			}
		})
	}
}

func TestReconcile_OperatorKindNotServedIsNoOperatorResource(t *testing.T) {
	noMatch := &meta.NoKindMatchError{GroupKind: perconaServerMongoDBGVK.GroupKind(), SearchedVersions: []string{perconaServerMongoDBGVK.Version}}
	got, _, _, err := reconcileOperatorMonitor(t, operatorMonitorCase{withReader: true, listErr: noMatch})
	if err != nil || !*got.Status.Operational {
		t.Errorf("Operational=%v err=%v when the kind is not served, want true and no error", *got.Status.Operational, err)
	}
}

// Until the reader is installed, or while the List fails, the last verdict
// stands: a controller restart must not report a broken database as healthy.
func TestReconcile_UnreadOperatorResourcesKeepTheLastVerdict(t *testing.T) {
	const broken = "PerconaServerMongoDB mongodb-test: Error: auth failed"
	stored := cozyv1alpha1.WorkloadMonitorStatus{
		Operational: ptr.To(false),
		Message:     broken,
		Reason:      cozyv1alpha1.WorkloadMonitorReasonOperatorResourceNotReady,
	}
	for _, tc := range []struct {
		name    string
		c       operatorMonitorCase
		wantErr bool
	}{
		{"no reader", operatorMonitorCase{status: stored}, false},
		{"failed list", operatorMonitorCase{withReader: true, listErr: fmt.Errorf("apiserver unavailable"), status: stored}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, _, events, err := reconcileOperatorMonitor(t, tc.c)
			if (err != nil) != tc.wantErr {
				t.Errorf("err = %v, want an error: %v", err, tc.wantErr)
			}
			if tc.wantErr && (len(events) != 1 || !strings.HasPrefix(events[0], "Warning OperatorResourcesUnavailable ")) {
				t.Errorf("events = %q, want one Warning OperatorResourcesUnavailable event", events)
			}
			if *got.Status.Operational || got.Status.Message != broken || got.Status.Reason != cozyv1alpha1.WorkloadMonitorReasonOperatorResourceNotReady {
				t.Errorf("Operational=%v Message=%q Reason=%q, want the stored verdict kept", *got.Status.Operational, got.Status.Message, got.Status.Reason)
			}
		})
	}
}

func TestReconcile_SyncingOperatorWatchRequeuesWithoutAnError(t *testing.T) {
	_, result, events, err := reconcileOperatorMonitor(t, operatorMonitorCase{syncing: true})
	if err != nil || result.RequeueAfter <= 0 || len(events) != 0 {
		t.Errorf("Reconcile = %+v, %v, events %q, want a requeue, no error and no event", result, err, events)
	}
}

// A stuck disk is the more specific cause, and a failed Job or an
// unprovisioned bucket the less specific one.
func TestReconcile_OperatorVerdictRanksBetweenDataVolumesAndJobs(t *testing.T) {
	busy := "ImportInProgress"
	initializing := newPerconaServerMongoDB("mongodb-test", mongoSelector, 2, psmdbStatus("initializing", 2, ""))

	got, _, _, err := reconcileOperatorMonitor(t, operatorMonitorCase{withReader: true, objs: []client.Object{
		initializing, newDataVolume("mongodb-test", mongoSelector, &busy),
	}})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if got.Status.Reason != cozyv1alpha1.WorkloadMonitorReasonDataVolumeNotReady {
		t.Errorf("Reason = %q with a stuck DataVolume, want %q", got.Status.Reason, cozyv1alpha1.WorkloadMonitorReasonDataVolumeNotReady)
	}

	got, _, _, err = reconcileOperatorMonitor(t, operatorMonitorCase{withReader: true, objs: []client.Object{
		initializing, newJob("mongodb-test-job", reportedJobLabels, jobFailed("BackoffLimitExceeded", "")),
	}})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if got.Status.Reason != cozyv1alpha1.WorkloadMonitorReasonOperatorResourceNotReady {
		t.Errorf("Reason = %q with a failed Job, want %q", got.Status.Reason, cozyv1alpha1.WorkloadMonitorReasonOperatorResourceNotReady)
	}
}

func TestWatchOptionalKinds_StartsTheOperatorWatchOnceTheKindIsServed(t *testing.T) {
	s := newTestScheme()
	monitor := &cozyv1alpha1.WorkloadMonitor{
		ObjectMeta: metav1.ObjectMeta{Name: "m", Namespace: "default"},
		Spec:       cozyv1alpha1.WorkloadMonitorSpec{MinReplicas: ptr.To[int32](0)},
	}
	fakeClient := fake.NewClientBuilder().WithScheme(s).WithObjects(monitor).WithStatusSubresource(monitor).Build()
	r := &WorkloadMonitorReconciler{Client: fakeClient, Scheme: s}
	informers := &informertest.FakeInformers{}
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(perconaServerMongoDBGVK)
	if _, err := informers.FakeInformerFor(context.Background(), obj); err != nil {
		t.Fatal(err)
	}
	// Only the operator kind is served, so the DataVolume watch keeps polling
	// discovery and cannot be what installs a reader.
	mapper := meta.NewDefaultRESTMapper(nil)
	mapper.Add(perconaServerMongoDBGVK, meta.RESTScopeNamespace)
	ctx := t.Context()
	go r.watchOptionalKinds(ctx, mapper, &startingWatcher{}, informers, time.Hour)

	if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "m", Namespace: "default"}}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	err := wait.PollUntilContextTimeout(ctx, 10*time.Millisecond, 5*time.Second, true, func(context.Context) (bool, error) {
		reader, _ := r.operatorResources[0].getReader()
		return reader != nil, nil
	})
	if err != nil {
		t.Fatal("the PerconaServerMongoDB reader was not installed after the first reconcile")
	}
	if reader, _ := r.dataVolumes.getReader(); reader != nil {
		t.Error("a DataVolume reader was installed while the kind is not served")
	}
}

// A PerconaServerMongoDB can turn to error with no pod changing, the restore
// case, so its own event has to queue the monitor that selects it.
func TestTryStartKindWatch_OperatorResourceEventQueuesItsMonitor(t *testing.T) {
	s := newTestScheme()
	monitor := &cozyv1alpha1.WorkloadMonitor{
		ObjectMeta: metav1.ObjectMeta{Name: "mongodb-test", Namespace: "default"},
		Spec:       cozyv1alpha1.WorkloadMonitorSpec{Selector: mongoSelector},
	}
	r := &WorkloadMonitorReconciler{Client: fake.NewClientBuilder().WithScheme(s).WithObjects(monitor).Build(), Scheme: s}
	informers := &informertest.FakeInformers{}
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(perconaServerMongoDBGVK)
	informer, err := informers.FakeInformerFor(context.Background(), obj)
	if err != nil {
		t.Fatal(err)
	}
	mapper := meta.NewDefaultRESTMapper(nil)
	mapper.Add(perconaServerMongoDBGVK, meta.RESTScopeNamespace)
	w := &startingWatcher{}
	if done, err := r.tryStartKindWatch(t.Context(), &r.operatorResources[0], perconaServerMongoDBGVK, mapper, w, informers, time.Second); err != nil || !done {
		t.Fatalf("done=%v err=%v, want the watch started", done, err)
	}
	if n := w.queue.Len(); n != 0 {
		t.Fatalf("queued %d before any event, want 0: a monitor with no verdict is not requeued on start", n)
	}

	// The source registers its handler asynchronously; waiting for it orders
	// the registration before the update below.
	src, ok := w.sources[0].(source.SyncingSource)
	if !ok {
		t.Fatalf("source %T does not sync", w.sources[0])
	}
	if err := src.WaitForSync(t.Context()); err != nil {
		t.Fatalf("WaitForSync: %v", err)
	}
	informer.Update(
		newPerconaServerMongoDB("mongodb-test", mongoSelector, 2, psmdbStatus("ready", 2, "")),
		newPerconaServerMongoDB("mongodb-test", mongoSelector, 2, psmdbStatus("error", 2, "Error: x")),
	)
	if w.queue.Len() == 0 {
		t.Fatal("an update of the PerconaServerMongoDB queued no monitor")
	}
	item, _ := w.queue.Get()
	want := reconcile.Request{NamespacedName: types.NamespacedName{Name: "mongodb-test", Namespace: "default"}}
	if item != want || w.queue.Len() != 0 {
		t.Fatalf("queued %v and %d more, want only %v", item, w.queue.Len(), want)
	}
}

// A cluster rarely runs every operator the table names, and one kind that
// cannot be read must not hide what another operator reports.
func TestReadOperatorResources_KindsAreReadIndependently(t *testing.T) {
	widgetGVK := schema.GroupVersionKind{Group: "example.com", Version: "v1", Kind: "Widget"}
	kinds := []operatorKind{
		{gvk: widgetGVK, notReady: func(obj *unstructured.Unstructured) string { return "Widget " + obj.GetName() + " is broken" }},
		{gvk: perconaServerMongoDBGVK, notReady: perconaServerMongoDBNotReady},
	}
	monitor := &cozyv1alpha1.WorkloadMonitor{
		ObjectMeta: metav1.ObjectMeta{Name: "mongodb-test", Namespace: "default"},
		Spec:       cozyv1alpha1.WorkloadMonitorSpec{Selector: mongoSelector},
	}
	paused := newPerconaServerMongoDB("m", mongoSelector, 2, psmdbStatus("paused", 2, ""))
	readable := fake.NewClientBuilder().WithScheme(newTestScheme()).WithObjects(paused).Build()
	errList := errors.New("cache is broken")
	failing := interceptor.NewClient(readable, interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error { return errList },
	})
	const pausedMessage = "PerconaServerMongoDB m is paused"

	cases := []struct {
		name    string
		widget  kindWatch
		psmdb   kindWatch
		message string
		read    bool
		syncing bool
		err     error
	}{
		{name: "the other kind is not installed", widget: kindWatch{absent: true}, psmdb: kindWatch{reader: readable}, message: pausedMessage, read: true},
		{name: "the other kind is not looked up yet", psmdb: kindWatch{reader: readable}, message: pausedMessage},
		{name: "the other kind is syncing", widget: kindWatch{syncing: true}, psmdb: kindWatch{reader: readable}, message: pausedMessage, syncing: true},
		{name: "the other kind cannot be listed", widget: kindWatch{reader: failing}, psmdb: kindWatch{reader: readable}, message: pausedMessage, err: errList},
		{name: "a sync does not hide a failed list", widget: kindWatch{syncing: true}, psmdb: kindWatch{reader: failing}, syncing: true, err: errList},
		{name: "a kind not looked up yet does not hide a sync", widget: kindWatch{syncing: true}, syncing: true},
		{name: "a later kind does not hide a failed list", widget: kindWatch{reader: failing}, psmdb: kindWatch{syncing: true}, syncing: true, err: errList},
		{name: "no kind is installed", widget: kindWatch{absent: true}, psmdb: kindWatch{absent: true}, read: true},
	}
	for i := range cases {
		tc := &cases[i]
		t.Run(tc.name, func(t *testing.T) {
			got := readOperatorResources(context.Background(), monitor, kinds, []*kindWatch{&tc.widget, &tc.psmdb})
			if got.message != tc.message || got.read != tc.read || got.syncing != tc.syncing || !errors.Is(got.err, tc.err) {
				t.Errorf("got %+v, want message=%q read=%v syncing=%v err=%v", got, tc.message, tc.read, tc.syncing, tc.err)
			}
		})
	}
}

// Removing the CRD removes its objects, so a verdict on one of them has
// nothing left to describe.
func TestReconcile_KindNoLongerInstalledClearsTheOperatorVerdict(t *testing.T) {
	got, _, _, err := reconcileOperatorMonitor(t, operatorMonitorCase{
		absent: true,
		status: cozyv1alpha1.WorkloadMonitorStatus{
			Operational: ptr.To(false),
			Reason:      cozyv1alpha1.WorkloadMonitorReasonOperatorResourceNotReady,
			Message:     "PerconaServerMongoDB mongodb-test: Error: x",
		},
	})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if got.Status.Operational == nil || !*got.Status.Operational || got.Status.Message != "" || got.Status.Reason != "" {
		t.Errorf("status = %+v, want operational with no verdict", got.Status)
	}
}

func TestTryStartKindWatch_TracksWhetherTheKindIsInstalled(t *testing.T) {
	r := watchReconciler()
	informers := &informertest.FakeInformers{}
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(perconaServerMongoDBGVK)
	if _, err := informers.FakeInformerFor(context.Background(), obj); err != nil {
		t.Fatal(err)
	}
	w := &r.operatorResources[0]
	if w.isAbsent() {
		t.Fatal("a kind nobody looked up counts as not installed, so a restart would drop its verdict")
	}
	mapper := meta.NewDefaultRESTMapper(nil)
	if done, err := r.tryStartKindWatch(t.Context(), w, perconaServerMongoDBGVK, mapper, &startingWatcher{}, informers, time.Second); err != nil || done {
		t.Fatalf("done=%v err=%v, want the watch left for later", done, err)
	}
	if !w.isAbsent() {
		t.Fatal("a kind the API server does not serve must count as not installed")
	}
	mapper.Add(perconaServerMongoDBGVK, meta.RESTScopeNamespace)
	absentDuringWatch := true
	watcher := &startingWatcher{onWatch: func() { absentDuringWatch = w.isAbsent() }}
	if done, err := r.tryStartKindWatch(t.Context(), w, perconaServerMongoDBGVK, mapper, watcher, informers, time.Second); err != nil || !done {
		t.Fatalf("done=%v err=%v, want the watch started", done, err)
	}
	if absentDuringWatch || w.isAbsent() {
		t.Errorf("absent: during the sync %v, after it %v, want false for both", absentDuringWatch, w.isAbsent())
	}
}

// The first reconcile after a restart can run before the first lookup and
// keep the stored verdict; nothing else reconciles the monitor of a kind that
// is gone.
func TestTryStartKindWatch_MissingKindQueuesMonitorsWithAVerdictOnce(t *testing.T) {
	s := newTestScheme()
	monitor := func(name, message string) *cozyv1alpha1.WorkloadMonitor {
		m := &cozyv1alpha1.WorkloadMonitor{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}}
		if message != "" {
			m.Status.Message = message
			m.Status.Reason = cozyv1alpha1.WorkloadMonitorReasonOperatorResourceNotReady
		}
		return m
	}
	stuck, healthy := monitor("stuck", "PerconaServerMongoDB m: Error: x"), monitor("healthy", "")
	fakeClient := fake.NewClientBuilder().WithScheme(s).WithObjects(stuck, healthy).WithStatusSubresource(stuck).Build()
	r := &WorkloadMonitorReconciler{Client: fakeClient, Scheme: s}
	r.dataVolumes.reader = fakeClient
	kind := &r.operatorResources[0]
	req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(stuck)}
	if _, err := r.Reconcile(t.Context(), req); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	mapper := meta.NewDefaultRESTMapper(nil)
	lookup := func(w *startingWatcher) error {
		done, err := r.tryStartKindWatch(t.Context(), kind, perconaServerMongoDBGVK, mapper, w, &informertest.FakeInformers{}, time.Second)
		if done {
			t.Fatal("the watch of a kind that is not served was started")
		}
		return err
	}
	if err := lookup(&startingWatcher{err: errors.New("no queue")}); err == nil || kind.isAbsent() {
		t.Fatalf("err=%v absent=%v, want an error and the lookup repeated: the monitors were not queued", err, kind.isAbsent())
	}
	w := &startingWatcher{onWatch: func() {
		if !kind.isAbsent() {
			t.Error("monitors queued before the kind counts as missing would keep the verdict again")
		}
	}}
	if err := lookup(w); err != nil {
		t.Fatalf("lookup: %v", err)
	}
	if n := w.queue.Len(); n != 1 {
		t.Fatalf("queued %d monitors, want only the one holding a verdict", n)
	}
	queued, _ := w.queue.Get()
	w.queue.Done(queued)
	if _, err := r.Reconcile(t.Context(), queued); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	got := &cozyv1alpha1.WorkloadMonitor{}
	if err := fakeClient.Get(t.Context(), req.NamespacedName, got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Message != "" || got.Status.Reason != "" {
		t.Errorf("status = %+v, want the verdict cleared", got.Status)
	}
	if err := lookup(w); err != nil || len(w.sources) != 1 {
		t.Errorf("err=%v, listed monitors %d times, want once and not on every poll", err, len(w.sources))
	}
}

// The fixtures are PerconaServerMongoDB objects read off a cluster running
// operator v1.22.0, seconds and minutes after backup.enabled was turned on for
// a one-replica application; only names and the namespace are changed. The
// application reported WorkloadsReady=True for the first one. Its conditions
// keep a ready=True from the first rollout next to state initializing, so the
// state is the field to read.
//
// The refused resize was read off the same operator version a minute after the
// size went from 1Gi to 2Gi under a requests.storage quota of 1536Mi; the
// last-applied annotation of kubectl is left out.
func TestReconcile_LivePerconaServerMongoDB(t *testing.T) {
	for _, tc := range []struct {
		file        string
		operational bool
		message     string
	}{
		{"testdata/psmdb-initializing.json", false, "PerconaServerMongoDB mongodb-test is initializing"},
		{"testdata/psmdb-ready.json", true, ""},
		{"testdata/psmdb-resize-refused.json", false, "PerconaServerMongoDB mongodb-test kept the old storage size: replset rs0 has 1Gi, requested 2Gi" +
			"; the operator could not expand the volumes: check the storage quota and that the StorageClass allows expansion, then set the old size back and raise it again, or request a different size"},
	} {
		t.Run(tc.file, func(t *testing.T) {
			raw, err := os.ReadFile(tc.file)
			if err != nil {
				t.Fatal(err)
			}
			obj := &unstructured.Unstructured{}
			if err := obj.UnmarshalJSON(raw); err != nil {
				t.Fatal(err)
			}
			got, _, _, err := reconcileOperatorMonitor(t, operatorMonitorCase{withReader: true, objs: []client.Object{obj}})
			if err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			if *got.Status.Operational != tc.operational || got.Status.Message != tc.message {
				t.Errorf("Operational=%v Message=%q, want %v and %q", *got.Status.Operational, got.Status.Message, tc.operational, tc.message)
			}
		})
	}
}
