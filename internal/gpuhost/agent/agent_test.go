// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/cozystack/cozystack/internal/gpuhost"
	"github.com/go-logr/logr"
)

const (
	testNamespace = "cozy-gpu-host-layer"
	testSelector  = "app.kubernetes.io/name=kubevirt-gpu-device-plugin,app.kubernetes.io/component=vgpu"
)

func pluginPod(name, node string, labels map[string]string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace, Labels: labels},
		Spec:       corev1.PodSpec{NodeName: node},
	}
}

var vgpuPluginLabels = map[string]string{
	"app.kubernetes.io/name":      "kubevirt-gpu-device-plugin",
	"app.kubernetes.io/component": "vgpu",
}

func newAgent(t *testing.T, root string, objects ...runtime.Object) (*Agent, *fake.Clientset) {
	t.Helper()
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node1", Labels: map[string]string{
		gpuhost.WorkloadLabel:        gpuhost.WorkloadVGPU,
		"cozystack.io/gpu-10de-26b9": "NVIDIA_L40S-24C",
	}}}
	client := fake.NewClientset(append(objects, node)...)
	return &Agent{
		Client:         client,
		NodeName:       "node1",
		Namespace:      testNamespace,
		PluginSelector: testSelector,
		SysfsRoot:      root,
		Namer:          l40sNamer(),
		Log:            logr.Discard(),
	}, client
}

func podNames(t *testing.T, client *fake.Clientset) map[string]bool {
	t.Helper()
	pods, err := client.CoreV1().Pods(testNamespace).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, p := range pods.Items {
		names[p.Name] = true
	}
	return names
}

func TestSyncRestartsOnlyThisNodesVGPUPluginAfterWriting(t *testing.T) {
	root := t.TempDir()
	writeCard(t, root, "0000:41:00.0", "10de", "26b9",
		vf{addr: "0000:41:00.4", current: "0", creatable: []string{l40s24C}},
	)
	a, client := newAgent(t, root,
		pluginPod("mine", "node1", vgpuPluginLabels),
		pluginPod("other-node", "node2", vgpuPluginLabels),
		pluginPod("passthrough", "node1", map[string]string{
			"app.kubernetes.io/name":      "kubevirt-gpu-device-plugin",
			"app.kubernetes.io/component": "passthrough",
		}),
	)

	if err := a.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := podNames(t, client)
	if got["mine"] || !got["other-node"] || !got["passthrough"] {
		t.Errorf("pods left after sync: %v; want only this node's vGPU plugin pod gone", got)
	}
}

func TestSyncLeavesThePluginAloneOnStartWhenNoRestartIsPending(t *testing.T) {
	root := t.TempDir()
	writeCard(t, root, "0000:41:00.0", "10de", "26b9", vf{addr: "0000:41:00.4", current: l40s24C})
	a, client := newAgent(t, root, pluginPod("mine", "node1", vgpuPluginLabels))
	a.StateDir = t.TempDir()

	if err := a.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !podNames(t, client)["mine"] {
		t.Error("a fresh agent restarted the plugin although no restart was pending")
	}
	if pendingRestart(t, a.StateDir) {
		t.Error("a restart is still recorded as pending after a sync that wrote nothing")
	}
}

func TestSyncRestartsThePluginWhenARestartWasPending(t *testing.T) {
	root := t.TempDir()
	writeCard(t, root, "0000:41:00.0", "10de", "26b9", vf{addr: "0000:41:00.4", current: l40s24C})
	a, client := newAgent(t, root, pluginPod("mine", "node1", vgpuPluginLabels))
	a.StateDir = t.TempDir()
	if err := os.WriteFile(filepath.Join(a.StateDir, pendingRestartFile), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := a.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if podNames(t, client)["mine"] {
		t.Error("the plugin was not restarted although a restart was pending")
	}
	if pendingRestart(t, a.StateDir) {
		t.Error("the restart is still recorded as pending after it happened")
	}
}

// The first agent dies right after its sysfs write, before it gets to the
// plugin; a second agent on the same node must still restart the plugin.
func TestSyncRestartsThePluginAfterTheAgentDiedBetweenWriteAndRestart(t *testing.T) {
	root := t.TempDir()
	stateDir := t.TempDir()
	writeCard(t, root, "0000:41:00.0", "10de", "26b9",
		vf{addr: "0000:41:00.4", current: "0", creatable: []string{l40s24C}},
	)
	first, _ := newAgent(t, root, pluginPod("mine", "node1", vgpuPluginLabels))
	first.StateDir = stateDir
	orig := writeSysfs
	t.Cleanup(func() { writeSysfs = orig })
	writeSysfs = func(path, value string) error {
		if err := orig(path, value); err != nil {
			return err
		}
		panic("agent killed")
	}
	func() {
		defer func() { _ = recover() }()
		_ = first.Sync(context.Background())
		t.Fatal("the first agent survived its write")
	}()
	writeSysfs = orig
	if current(t, root, "0000:41:00.4") != l40s24C {
		t.Fatal("the first agent did not write the profile")
	}
	if !pendingRestart(t, stateDir) {
		t.Fatal("no pending restart was recorded for the written profile")
	}

	second, secondClient := newAgent(t, root, pluginPod("mine", "node1", vgpuPluginLabels))
	second.StateDir = stateDir
	if err := second.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if podNames(t, secondClient)["mine"] {
		t.Error("the second agent did not restart the plugin, so the written profile stays unadvertised")
	}
	if pendingRestart(t, stateDir) {
		t.Error("the restart is still recorded as pending after the second agent made it")
	}
}

func TestSyncKeepsThePendingRestartWhenTheRestartFails(t *testing.T) {
	root := t.TempDir()
	stateDir := t.TempDir()
	writeCard(t, root, "0000:41:00.0", "10de", "26b9",
		vf{addr: "0000:41:00.4", current: "0", creatable: []string{l40s24C}},
	)
	first, firstClient := newAgent(t, root, pluginPod("mine", "node1", vgpuPluginLabels))
	first.StateDir = stateDir
	firstClient.PrependReactor("delete", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("apiserver unavailable")
	})
	if err := first.Sync(context.Background()); err == nil {
		t.Fatal("no error when the plugin pod could not be deleted")
	}
	if !pendingRestart(t, stateDir) {
		t.Fatal("the pending restart was cleared although the restart failed")
	}

	second, secondClient := newAgent(t, root, pluginPod("mine", "node1", vgpuPluginLabels))
	second.StateDir = stateDir
	if err := second.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if podNames(t, secondClient)["mine"] {
		t.Error("the next agent did not make the restart the first one failed")
	}
}

// A marker the agent cannot look for is not a marker that is absent: taking
// it for one would skip the restart a dead agent left pending.
func TestSyncRestartsAPendingRestartItCouldNotSeeAtFirst(t *testing.T) {
	root := t.TempDir()
	writeCard(t, root, "0000:41:00.0", "10de", "26b9", vf{addr: "0000:41:00.4", current: l40s24C})
	a, client := newAgent(t, root, pluginPod("plugin-a", "node1", vgpuPluginLabels))
	a.StateDir = filepath.Join(t.TempDir(), "state")
	if err := os.WriteFile(a.StateDir, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := a.Sync(context.Background()); err == nil {
		t.Fatal("no error when the state directory is a file")
	}
	if err := os.Remove(a.StateDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(a.StateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(a.StateDir, pendingRestartFile), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := a.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if podNames(t, client)["plugin-a"] {
		t.Error("the plugin was not restarted although a restart was pending")
	}
}

func TestSyncReportsAPendingRestartItCannotClear(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root removes files from a read-only directory")
	}
	root := t.TempDir()
	writeCard(t, root, "0000:41:00.0", "10de", "26b9", vf{addr: "0000:41:00.4", current: l40s24C})
	a, _ := newAgent(t, root, pluginPod("plugin-a", "node1", vgpuPluginLabels))
	a.StateDir = t.TempDir()
	if err := os.WriteFile(filepath.Join(a.StateDir, pendingRestartFile), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(a.StateDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(a.StateDir, 0o755) })

	if err := a.Sync(context.Background()); err == nil || !strings.Contains(err.Error(), "clearing the pending plugin restart") {
		t.Errorf("Sync returned %v, want the marker it could not clear", err)
	}
}

func TestSyncWritesNoProfileWhenItCannotRecordAPendingRestart(t *testing.T) {
	root := t.TempDir()
	writeCard(t, root, "0000:41:00.0", "10de", "26b9",
		vf{addr: "0000:41:00.4", current: "0", creatable: []string{l40s24C}},
	)
	a, _ := newAgent(t, root, pluginPod("mine", "node1", vgpuPluginLabels))
	a.StateDir = filepath.Join(t.TempDir(), "missing")

	if err := a.Sync(context.Background()); err == nil {
		t.Fatal("no error when the pending restart cannot be recorded")
	}
	if got := current(t, root, "0000:41:00.4"); got != "0" {
		t.Errorf("current_vgpu_type = %s, written without a record of the restart it needs", got)
	}
}

func pendingRestart(t *testing.T, dir string) bool {
	t.Helper()
	_, err := os.Stat(filepath.Join(dir, pendingRestartFile))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return err == nil
}

func TestSyncRestartsThePluginOnceAfterTheAgentStartsWithoutAStateDir(t *testing.T) {
	root := t.TempDir()
	writeCard(t, root, "0000:41:00.0", "10de", "26b9", vf{addr: "0000:41:00.4", current: l40s24C})
	a, client := newAgent(t, root, pluginPod("mine", "node1", vgpuPluginLabels))

	if err := a.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if podNames(t, client)["mine"] {
		t.Error("a fresh agent did not restart the plugin, so a write whose restart was lost before the agent restarted stays unadvertised")
	}

	if _, err := client.CoreV1().Pods(testNamespace).Create(context.Background(), pluginPod("next", "node1", vgpuPluginLabels), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := a.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !podNames(t, client)["next"] {
		t.Error("the plugin was restarted again although no profile changed")
	}
}

func TestSyncRestartsThePluginWhenAnotherCardFails(t *testing.T) {
	root := t.TempDir()
	writeCard(t, root, "0000:41:00.0", "10de", "26b9",
		vf{addr: "0000:41:00.4", current: "0", creatable: []string{l40s24C}},
	)
	writeCard(t, root, "0000:81:00.0", "10de", "26b9",
		vf{addr: "0000:81:00.4", current: "0", creatable: []string{l40s24C}},
	)
	a, client := newAgent(t, root)
	a.StateDir = t.TempDir()
	a.Namer = &fakeNamer{
		names:  map[string]map[string]string{"0000:41:00.0": l40sNames},
		errFor: map[string]error{"0000:81:00.0": errors.New("nvml down")},
	}
	if _, err := client.CoreV1().Pods(testNamespace).Create(context.Background(), pluginPod("mine", "node1", vgpuPluginLabels), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	if err := a.Sync(context.Background()); err == nil {
		t.Error("no error for the card whose vGPU types could not be read")
	}
	if current(t, root, "0000:41:00.4") != l40s24C {
		t.Fatal("the readable card was not written")
	}
	if podNames(t, client)["mine"] {
		t.Error("the plugin was not restarted after a write, because another card failed")
	}
}

func TestSyncRetriesAFailedRestart(t *testing.T) {
	root := t.TempDir()
	writeCard(t, root, "0000:41:00.0", "10de", "26b9",
		vf{addr: "0000:41:00.4", current: "0", creatable: []string{l40s24C}},
	)
	a, client := newAgent(t, root, pluginPod("mine", "node1", vgpuPluginLabels))
	failing := true
	client.PrependReactor("delete", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		if failing {
			return true, nil, errors.New("apiserver unavailable")
		}
		return false, nil, nil
	})

	if err := a.Sync(context.Background()); err == nil {
		t.Fatal("no error when the plugin pod could not be deleted")
	}
	failing = false
	if err := a.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if podNames(t, client)["mine"] {
		t.Error("the restart was dropped after a failed delete, although the profiles were already written")
	}
}

func TestSyncWritesNothingOnAPassthroughNode(t *testing.T) {
	root := t.TempDir()
	writeCard(t, root, "0000:41:00.0", "10de", "26b9",
		vf{addr: "0000:41:00.4", current: "0", creatable: []string{l40s24C}},
	)
	a, client := newAgent(t, root, pluginPod("mine", "node1", vgpuPluginLabels))
	a.StateDir = t.TempDir()
	node, _ := client.CoreV1().Nodes().Get(context.Background(), "node1", metav1.GetOptions{})
	node.Labels[gpuhost.WorkloadLabel] = gpuhost.WorkloadPassthrough
	if _, err := client.CoreV1().Nodes().Update(context.Background(), node, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}

	if err := a.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if current(t, root, "0000:41:00.4") != "0" || !podNames(t, client)["mine"] {
		t.Error("a passthrough node had a profile written or its plugin restarted")
	}
}

func TestSyncTreatsAPluginPodGoneBeforeTheDeleteAsRestarted(t *testing.T) {
	root := t.TempDir()
	writeCard(t, root, "0000:41:00.0", "10de", "26b9", vf{addr: "0000:41:00.4", current: l40s24C})
	a, client := newAgent(t, root, pluginPod("mine", "node1", vgpuPluginLabels))
	client.PrependReactor("delete", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewNotFound(corev1.Resource("pods"), "mine")
	})

	if err := a.Sync(context.Background()); err != nil {
		t.Fatalf("a plugin pod that vanished before the delete is an error: %v", err)
	}
	if !a.pluginCurrent {
		t.Error("the restart is retried although the pod was already gone")
	}
}
