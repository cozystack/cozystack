// SPDX-License-Identifier: Apache-2.0

package labeler

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/cozystack/cozystack/internal/gpuhost"
)

var testLayout = &gpuhost.Layout{Nodes: []gpuhost.NodeProfiles{{
	Selector: metav1.LabelSelector{MatchLabels: map[string]string{"pool": "vgpu"}},
	Profiles: map[string]string{"10de:26b9": "NVIDIA_L40S-24C"},
}}}

func gpuNode(name string, labels map[string]string) *corev1.Node {
	l := map[string]string{gpuhost.GPUNodeLabel: "true"}
	for k, v := range labels {
		l[k] = v
	}
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: l},
		Status:     corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{BootID: bootA}},
	}
}

func gpuLauncher(node string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "virt-launcher-vm", Namespace: "tenant", Labels: LauncherLabels},
		Spec: corev1.PodSpec{NodeName: node, Containers: []corev1.Container{{
			Name:      "compute",
			Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{"nvidia.com/NVIDIA_L40S-12C": resource.MustParse("1")}},
		}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
}

func reconcileNode(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	c := fake.NewClientBuilder().
		WithScheme(clientgoscheme.Scheme).
		WithObjects(objs...).
		WithIndex(&corev1.Pod{}, nodeNameField, podNodeName).
		Build()
	r := &Reconciler{Client: c, Layout: testLayout}
	if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: "node1"}}); err != nil {
		t.Fatal(err)
	}
	return c
}

func labelsOf(t *testing.T, c client.Client, name string) map[string]string {
	t.Helper()
	n := &corev1.Node{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: name}, n); err != nil {
		t.Fatal(err)
	}
	return n.Labels
}

func TestReconcileLabelsAGPUNodeFromTheLayout(t *testing.T) {
	c := reconcileNode(t, gpuNode("node1", map[string]string{"pool": "vgpu"}))
	got := labelsOf(t, c, "node1")
	if got[gpuhost.WorkloadLabel] != gpuhost.WorkloadVGPU || got[l40s] != "NVIDIA_L40S-24C" {
		t.Errorf("labels = %v", got)
	}
	if got["pool"] != "vgpu" || got[gpuhost.GPUNodeLabel] != "true" {
		t.Errorf("foreign labels were touched: %v", got)
	}
}

func TestReconcileLeavesNodesWithoutAGPUAlone(t *testing.T) {
	n := gpuNode("node1", map[string]string{"pool": "vgpu"})
	delete(n.Labels, gpuhost.GPUNodeLabel)
	c := reconcileNode(t, n)
	if _, ok := labelsOf(t, c, "node1")[gpuhost.WorkloadLabel]; ok {
		t.Error("a node without an NVIDIA device got a workload label")
	}
}

func TestReconcileHoldsAProfileChangeOnANodeWithAGPUVM(t *testing.T) {
	c := reconcileNode(t,
		gpuNode("node1", map[string]string{"pool": "vgpu", gpuhost.WorkloadLabel: gpuhost.WorkloadVGPU, l40s: "NVIDIA_L40S-12C"}),
		gpuLauncher("node1"),
	)
	got := labelsOf(t, c, "node1")
	if got[l40s] != "NVIDIA_L40S-12C" || got[gpuhost.LayoutPendingLabel] != "true" {
		t.Errorf("labels = %v; want the old profile kept and the node pending", got)
	}
}

func TestReconcileIgnoresGPUVMsOnOtherNodes(t *testing.T) {
	c := reconcileNode(t,
		gpuNode("node1", map[string]string{"pool": "vgpu", gpuhost.WorkloadLabel: gpuhost.WorkloadVGPU, l40s: "NVIDIA_L40S-12C"}),
		gpuLauncher("node2"),
	)
	if got := labelsOf(t, c, "node1")[l40s]; got != "NVIDIA_L40S-24C" {
		t.Errorf("profile = %q; a GPU VM on another node held the change", got)
	}
}

func TestReconcileDoesNotSelectOnItsOwnLabels(t *testing.T) {
	layout := &gpuhost.Layout{Nodes: []gpuhost.NodeProfiles{{
		Selector: metav1.LabelSelector{MatchLabels: map[string]string{gpuhost.WorkloadLabel: gpuhost.WorkloadPassthrough}},
		Profiles: map[string]string{"10de:26b9": "NVIDIA_L40S-24C"},
	}}}
	c := fake.NewClientBuilder().
		WithScheme(clientgoscheme.Scheme).
		WithObjects(gpuNode("node1", map[string]string{gpuhost.WorkloadLabel: gpuhost.WorkloadPassthrough})).
		WithIndex(&corev1.Pod{}, nodeNameField, podNodeName).
		Build()
	r := &Reconciler{Client: c, Layout: layout}
	if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: "node1"}}); err != nil {
		t.Fatal(err)
	}
	if got := labelsOf(t, c, "node1")[gpuhost.WorkloadLabel]; got != gpuhost.WorkloadPassthrough {
		t.Errorf("workload = %q; a selector matched the label this controller writes", got)
	}
}

func TestPodToNode(t *testing.T) {
	if got := podToNode(context.Background(), gpuLauncher("node1")); len(got) != 1 || got[0].Name != "node1" {
		t.Errorf("podToNode() = %v", got)
	}
	if got := podToNode(context.Background(), gpuLauncher("")); got != nil {
		t.Errorf("an unscheduled pod mapped to %v", got)
	}
}

func reconcileWithPatch(t *testing.T, patchErr error, objs ...client.Object) error {
	t.Helper()
	c := fake.NewClientBuilder().
		WithScheme(clientgoscheme.Scheme).
		WithObjects(objs...).
		WithIndex(&corev1.Pod{}, nodeNameField, podNodeName).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
				return patchErr
			},
		}).
		Build()
	r := &Reconciler{Client: c, Layout: testLayout}
	_, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: "node1"}})
	return err
}

func TestReconcileIgnoresANodeThatIsGone(t *testing.T) {
	if err := reconcileWithPatch(t, nil); err != nil {
		t.Errorf("reconciling a deleted node: %v", err)
	}
}

func TestReconcileIgnoresANodeDeletedBeforeThePatch(t *testing.T) {
	gone := apierrors.NewNotFound(corev1.Resource("nodes"), "node1")
	if err := reconcileWithPatch(t, gone, gpuNode("node1", map[string]string{"pool": "vgpu"})); err != nil {
		t.Errorf("a node deleted before the patch is an error: %v", err)
	}
}

func TestReconcileReturnsOtherPatchErrors(t *testing.T) {
	conflict := apierrors.NewConflict(corev1.Resource("nodes"), "node1", nil)
	if err := reconcileWithPatch(t, conflict, gpuNode("node1", map[string]string{"pool": "vgpu"})); !apierrors.IsConflict(err) {
		t.Errorf("reconcile returned %v, want the conflict", err)
	}
}

// A watch event for the labeler's own patch can arrive after the next
// reconcile has read the node, and a decision made on the labels from before
// the patch would overwrite a reboot wait with a drain wait.
func TestReconcileDoesNotOverwriteLabelsItHasNotSeen(t *testing.T) {
	h100 := gpuhost.ModelLabel("10de", "2330")
	fresh := gpuNode("node1", map[string]string{
		"pool":                             "vgpu",
		gpuhost.WorkloadLabel:              gpuhost.WorkloadVGPU,
		gpuhost.ModelLabel("10de", "26b9"): "NVIDIA_L40S-24C",
		h100:                               gpuhost.Passthrough,
		gpuhost.LayoutPendingLabel:         bootA,
	})
	stale := true
	c := fake.NewClientBuilder().
		WithScheme(clientgoscheme.Scheme).
		WithObjects(fresh, gpuLauncher("node1")).
		WithIndex(&corev1.Pod{}, nodeNameField, podNodeName).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if err := cl.Get(ctx, key, obj, opts...); err != nil {
					return err
				}
				if n, ok := obj.(*corev1.Node); ok && stale {
					stale = false
					n.ResourceVersion = "1"
					n.Labels[h100] = "NVIDIA_H100-40C"
					delete(n.Labels, gpuhost.LayoutPendingLabel)
				}
				return nil
			},
		}).
		Build()
	r := &Reconciler{Client: c, Layout: testLayout}
	_, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: "node1"}})
	if !apierrors.IsConflict(err) {
		t.Errorf("reconcile on a stale node returned %v, want a conflict", err)
	}
	n := &corev1.Node{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: "node1"}, n); err != nil {
		t.Fatal(err)
	}
	if got := n.Labels[gpuhost.LayoutPendingLabel]; got != bootA {
		t.Errorf("pending = %q, want the reboot wait %q kept", got, bootA)
	}
}

func reconcileRecorded(t *testing.T, objs ...client.Object) []string {
	t.Helper()
	c := fake.NewClientBuilder().
		WithScheme(clientgoscheme.Scheme).
		WithObjects(objs...).
		WithIndex(&corev1.Pod{}, nodeNameField, podNodeName).
		Build()
	rec := events.NewFakeRecorder(10)
	r := &Reconciler{Client: c, Layout: testLayout, Recorder: rec}
	if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: "node1"}}); err != nil {
		t.Fatal(err)
	}
	close(rec.Events)
	var events []string
	for e := range rec.Events {
		events = append(events, e)
	}
	return events
}

func TestReconcileRecordsAChangeThatWaitsForGPUVMs(t *testing.T) {
	events := reconcileRecorded(t,
		gpuNode("node1", map[string]string{"pool": "vgpu", gpuhost.WorkloadLabel: gpuhost.WorkloadVGPU, l40s: "NVIDIA_L40S-12C"}),
		gpuLauncher("node1"),
	)
	if len(events) != 1 || !strings.HasPrefix(events[0], "Warning LayoutChangeWaitsForGPUVMs ") {
		t.Fatalf("events = %q, want one LayoutChangeWaitsForGPUVMs warning", events)
	}
	// Nodes stop offering a profile the layout dropped as their changes finish,
	// so advising a plain move leaves a VM on such a profile nowhere to start.
	for _, want := range []string{"Stop the GPU VMs", "no layout entry names", "to one the new layout offers"} {
		if !strings.Contains(events[0], want) {
			t.Errorf("event %q does not say %q", events[0], want)
		}
	}
	if strings.Contains(events[0], "Move or stop") {
		t.Errorf("event %q still advises moving the VMs anywhere", events[0])
	}
}

func TestReconcileRecordsAChangeThatWaitsForAReboot(t *testing.T) {
	events := reconcileRecorded(t,
		gpuNode("node1", map[string]string{gpuhost.WorkloadLabel: gpuhost.WorkloadVGPU, l40s: "NVIDIA_L40S-12C"}),
	)
	if len(events) != 1 || !strings.HasPrefix(events[0], "Warning LayoutChangeWaitsForReboot ") {
		t.Errorf("events = %q, want one LayoutChangeWaitsForReboot warning", events)
	}
}

func TestReconcileRecordsNothingForAChangeThatApplies(t *testing.T) {
	if events := reconcileRecorded(t, gpuNode("node1", map[string]string{"pool": "vgpu"})); len(events) != 0 {
		t.Errorf("events = %q for a change that applies at once", events)
	}
}

// The labeler expects a conflict whenever its cache lags its own last patch,
// so a wait it could not write must not be announced.
func TestReconcileRecordsNoWaitItCouldNotWrite(t *testing.T) {
	c := fake.NewClientBuilder().
		WithScheme(clientgoscheme.Scheme).
		WithObjects(
			gpuNode("node1", map[string]string{"pool": "vgpu", gpuhost.WorkloadLabel: gpuhost.WorkloadVGPU, l40s: "NVIDIA_L40S-12C"}),
			gpuLauncher("node1"),
		).
		WithIndex(&corev1.Pod{}, nodeNameField, podNodeName).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
				return apierrors.NewConflict(corev1.Resource("nodes"), "node1", nil)
			},
		}).
		Build()
	rec := events.NewFakeRecorder(10)
	r := &Reconciler{Client: c, Layout: testLayout, Recorder: rec}
	if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: "node1"}}); !apierrors.IsConflict(err) {
		t.Fatalf("reconcile returned %v, want the conflict", err)
	}
	if n := len(rec.Events); n != 0 {
		t.Errorf("%d events for a pending label that was never written", n)
	}
}
