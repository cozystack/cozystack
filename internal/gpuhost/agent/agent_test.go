// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
	// The fake leaves generateName alone, so a second event would collide.
	generated := 0
	client.PrependReactor("create", "events", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if e := action.(k8stesting.CreateAction).GetObject().(*corev1.Event); e.Name == "" {
			generated++
			e.Name = fmt.Sprintf("%s%d", e.GenerateName, generated)
		}
		return false, nil, nil
	})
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
	a, client := newAgent(t, root, pluginPod("plugin-a", "node1", vgpuPluginLabels), agentPod("agent-node1"))
	a.PodName = "agent-node1"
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
	// The profiles are on the GPUs and the plugin was restarted; the record
	// left behind costs a plugin restart on each start until it can be
	// removed, nothing else.
	if cond := layoutCondition(t, client, "agent-node1"); cond == nil || cond.Status != corev1.ConditionTrue {
		t.Errorf("condition = %+v, want True: the layout is applied", cond)
	}
	if n := len(nodeWarnings(t, client)); n != 0 {
		t.Errorf("%d node warnings for a layout that is applied", n)
	}
}

// A stuck record stays out of the condition, but a layout failure in the
// same sync still reaches it.
func TestSyncReportsALayoutFailureBesideAStuckRestartRecord(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root removes files from a read-only directory")
	}
	root := t.TempDir()
	writeCard(t, root, "0000:41:00.0", "10de", "26b9", vf{addr: "0000:41:00.4", current: l40s24C})
	a, client := newAgent(t, root, pluginPod("plugin-a", "node1", vgpuPluginLabels), agentPod("agent-node1"))
	a.PodName = "agent-node1"
	a.StateDir = t.TempDir()
	setProfile(t, client, "NVIDIA_L40S-48C")
	if err := os.WriteFile(filepath.Join(a.StateDir, pendingRestartFile), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(a.StateDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(a.StateDir, 0o755) })

	err := a.Sync(context.Background())
	if err == nil || !strings.Contains(err.Error(), "NVIDIA_L40S-48C") || !strings.Contains(err.Error(), "clearing the pending plugin restart") {
		t.Errorf("Sync returned %v, want both the refusal and the record it could not clear", err)
	}
	if cond := layoutCondition(t, client, "agent-node1"); cond == nil || cond.Status != corev1.ConditionFalse || cond.Reason != "ProfileNotSupported" {
		t.Errorf("condition = %+v, want False/ProfileNotSupported", cond)
	}
	if n := len(nodeWarnings(t, client)); n != 1 {
		t.Errorf("%d node warnings, want the refusal recorded once", n)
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

func agentPod(name string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
		Spec:       corev1.PodSpec{NodeName: "node1"},
	}
}

func layoutCondition(t *testing.T, client *fake.Clientset, pod string) *corev1.PodCondition {
	t.Helper()
	p, err := client.CoreV1().Pods(testNamespace).Get(context.Background(), pod, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for i := range p.Status.Conditions {
		if p.Status.Conditions[i].Type == LayoutAppliedCondition {
			return &p.Status.Conditions[i]
		}
	}
	return nil
}

func nodeWarnings(t *testing.T, client *fake.Clientset) []corev1.Event {
	t.Helper()
	events, err := client.CoreV1().Events("default").List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var out []corev1.Event
	for _, e := range events.Items {
		if e.Type == corev1.EventTypeWarning && e.InvolvedObject.Kind == "Node" && e.InvolvedObject.Name == "node1" {
			out = append(out, e)
		}
	}
	return out
}

func setProfile(t *testing.T, client *fake.Clientset, profile string) {
	t.Helper()
	node, err := client.CoreV1().Nodes().Get(context.Background(), "node1", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	node.Labels["cozystack.io/gpu-10de-26b9"] = profile
	if _, err := client.CoreV1().Nodes().Update(context.Background(), node, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func TestSyncReportsARefusedProfileOnItsPodAndNode(t *testing.T) {
	root := t.TempDir()
	writeCard(t, root, "0000:41:00.0", "10de", "26b9", vf{addr: "0000:41:00.4", current: l40s24C})
	a, client := newAgent(t, root, agentPod("agent-node1"))
	a.PodName = "agent-node1"
	setProfile(t, client, "NVIDIA_L40S-48C")

	if err := a.Sync(context.Background()); err == nil {
		t.Fatal("no error for a profile the card does not offer")
	}
	cond := layoutCondition(t, client, "agent-node1")
	if cond == nil || cond.Status != corev1.ConditionFalse || cond.Reason != "ProfileNotSupported" ||
		!strings.Contains(cond.Message, "NVIDIA_L40S-48C") {
		t.Errorf("condition = %+v, want False/ProfileNotSupported naming the profile", cond)
	}
	warnings := nodeWarnings(t, client)
	if len(warnings) != 1 || warnings[0].Reason != "ProfileNotSupported" || !strings.Contains(warnings[0].Message, "NVIDIA_L40S-48C") {
		t.Errorf("node warnings = %+v, want one ProfileNotSupported naming the profile", warnings)
	}
}

func TestSyncTurnsTheConditionTrueOnceTheLayoutIsFixed(t *testing.T) {
	root := t.TempDir()
	writeCard(t, root, "0000:41:00.0", "10de", "26b9", vf{addr: "0000:41:00.4", current: l40s24C})
	a, client := newAgent(t, root, agentPod("agent-node1"))
	a.PodName = "agent-node1"
	setProfile(t, client, "NVIDIA_L40S-48C")
	_ = a.Sync(context.Background())

	setProfile(t, client, "NVIDIA_L40S-24C")
	if err := a.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	cond := layoutCondition(t, client, "agent-node1")
	if cond == nil || cond.Status != corev1.ConditionTrue || cond.Reason != "Applied" {
		t.Errorf("condition = %+v, want True/Applied once the layout names a profile the card offers", cond)
	}
	if n := len(nodeWarnings(t, client)); n != 1 {
		t.Errorf("%d node warnings, want only the one from the refusal", n)
	}

	setProfile(t, client, "NVIDIA_L40S-48C")
	_ = a.Sync(context.Background())
	if cond := layoutCondition(t, client, "agent-node1"); cond == nil || cond.Status != corev1.ConditionFalse {
		t.Errorf("condition = %+v, want False again after the layout breaks again", cond)
	}
	if n := len(nodeWarnings(t, client)); n != 2 {
		t.Errorf("%d node warnings, want a second one for the same failure after it was fixed", n)
	}
}

func TestSyncRetriesAWarningItCouldNotRecord(t *testing.T) {
	root := t.TempDir()
	writeCard(t, root, "0000:41:00.0", "10de", "26b9", vf{addr: "0000:41:00.4", current: l40s24C})
	a, client := newAgent(t, root)
	setProfile(t, client, "NVIDIA_L40S-48C")
	failing := true
	client.PrependReactor("create", "events", func(k8stesting.Action) (bool, runtime.Object, error) {
		return failing, nil, errors.New("apiserver unavailable")
	})

	_ = a.Sync(context.Background())
	failing = false
	_ = a.Sync(context.Background())
	if n := len(nodeWarnings(t, client)); n != 1 {
		t.Errorf("%d node warnings, want the one that failed recorded on the next sync", n)
	}
}

func TestStatusOfReportsTheFailureThatNeedsTheOperator(t *testing.T) {
	noVFs := &NoVirtualFunctionsError{Model: "10de:26b9"}
	unsupported := fmt.Errorf("0000:41:00.0: %w", &UnsupportedProfileError{PF: "0000:41:00.0", Profile: "NVIDIA_L40S-48C"})
	broken := errors.New("0000:42:00.0: listing supported vGPU types: nvml down")
	for _, tc := range []struct {
		name   string
		err    error
		status corev1.ConditionStatus
		reason string
	}{
		{"a failure outranks an unsupported profile", errors.Join(unsupported, broken), corev1.ConditionFalse, "ApplyFailed"},
		{"an unsupported profile outranks missing VFs", errors.Join(noVFs, unsupported), corev1.ConditionFalse, "ProfileNotSupported"},
		{"missing VFs alone are not a failure", errors.Join(noVFs), corev1.ConditionUnknown, "NoVirtualFunctions"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if st := statusOf(tc.err); st.status != tc.status || st.reason != tc.reason {
				t.Errorf("statusOf = %s/%s, want %s/%s", st.status, st.reason, tc.status, tc.reason)
			}
		})
	}
}

// A host has several cards of more than one model, and what each model
// offers instead is a long list; every failure must survive the cut, ahead
// of the lists, and in the order the reason is picked.
func TestStatusOfNamesEveryFailureBeforeWhatTheCardsOffer(t *testing.T) {
	offered := func(model string) []string {
		out := make([]string, 40)
		for i := range out {
			out[i] = fmt.Sprintf("NVIDIA_%s-%dQ", model, i+1)
		}
		return out
	}
	leaves := []error{&NoVirtualFunctionsError{Model: "10de:2236"}}
	for _, pf := range []string{"0000:41:00.0", "0000:42:00.0", "0000:43:00.0"} {
		leaves = append(leaves, fmt.Errorf("%s: %w", pf, &UnsupportedProfileError{PF: pf, Profile: "NVIDIA_L40S-48C", Offered: offered("L40S")}))
	}
	leaves = append(leaves,
		fmt.Errorf("0000:81:00.0: %w", &UnsupportedProfileError{PF: "0000:81:00.0", Profile: "NVIDIA_A40-48Q", Offered: offered("A40")}),
		errors.New("0000:c1:00.0: listing supported vGPU types: nvml down"),
	)

	st := statusOf(errors.Join(leaves...))
	if st.reason != "ApplyFailed" {
		t.Errorf("reason = %s, want ApplyFailed", st.reason)
	}
	order := []string{
		"0000:c1:00.0: listing",
		"0000:41:00.0, 0000:42:00.0, 0000:43:00.0: the cards do not support NVIDIA_L40S-48C",
		"0000:81:00.0: the card does not support NVIDIA_A40-48Q",
		"no 10de:2236 GPU",
		"instead of NVIDIA_L40S-48C the cards offer NVIDIA_L40S-1Q",
	}
	last := -1
	for _, part := range order {
		i := strings.Index(st.message, part)
		if i <= last {
			t.Fatalf("message %q: %q missing or out of order", st.message, part)
		}
		last = i
	}
}

// The driver reports what it offers per card, so one profile can meet more
// than one list, and then each list names its cards.
func TestStatusOfListsEachOfferOnceWithTheCardsThatMakeIt(t *testing.T) {
	refusal := func(pf string, offered ...string) error {
		return fmt.Errorf("%s: %w", pf, &UnsupportedProfileError{PF: pf, Profile: "NVIDIA_A100-4C", Offered: offered})
	}
	st := statusOf(errors.Join(
		fmt.Errorf("0000:21:00.0: %w", &UnsupportedProfileError{PF: "0000:21:00.0", Profile: "NVIDIA_A40-48Q", Offered: []string{"NVIDIA_A40-24Q"}}),
		refusal("0000:41:00.0", "NVIDIA_A100-10C"),
		refusal("0000:42:00.0", "NVIDIA_A100-10C"),
		refusal("0000:43:00.0", "NVIDIA_A100-7-40C"),
	))
	for _, line := range []string{
		"0000:21:00.0: the card does not support NVIDIA_A40-48Q",
		"0000:41:00.0, 0000:42:00.0, 0000:43:00.0: the cards do not support NVIDIA_A100-4C",
		"instead of NVIDIA_A100-4C: 0000:41:00.0, 0000:42:00.0 offer NVIDIA_A100-10C",
		"instead of NVIDIA_A100-4C: 0000:43:00.0 offers NVIDIA_A100-7-40C",
		"instead of NVIDIA_A40-48Q the card offers NVIDIA_A40-24Q",
	} {
		if n := strings.Count(st.message, line); n != 1 {
			t.Errorf("message %q has %q %d times, want once", st.message, line, n)
		}
	}
}

// Sixteen cards of one model refusing at once take one line, so with 29 types
// offered the message still names each card and carries the whole list.
func TestStatusOfFitsSixteenRefusalsAndTheirList(t *testing.T) {
	var offered []string
	for _, series := range []string{"A", "B", "C", "Q"} {
		for _, size := range []int{1, 2, 3, 4, 6, 8, 12} {
			offered = append(offered, fmt.Sprintf("NVIDIA_L40S-%d%s", size, series))
		}
	}
	offered = append(offered, "NVIDIA_L40S-48Q")
	var leaves []error
	var pfs []string
	for i := range 16 {
		pf := fmt.Sprintf("0000:%02x:00.0", 0x18+i)
		pfs = append(pfs, pf)
		leaves = append(leaves, fmt.Errorf("%s: %w", pf, &UnsupportedProfileError{PF: pf, Profile: "NVIDIA_L40S-48C", Offered: offered}))
	}
	st := statusOf(errors.Join(leaves...))
	if !strings.HasPrefix(st.message, strings.Join(pfs, ", ")+": ") ||
		!strings.HasSuffix(st.message, "instead of NVIDIA_L40S-48C the cards offer "+strings.Join(offered, ", ")) {
		t.Errorf("message %q, want every card named and the whole list they offer", st.message)
	}
}

func TestStatusOfCutsALongMessage(t *testing.T) {
	if st := statusOf(errors.New(strings.Repeat("x", 2000))); len(st.message) != 1024 || !strings.HasSuffix(st.message, "...") {
		t.Errorf("message of %d bytes ending %q, want it cut to 1024 and marked", len(st.message), st.message[len(st.message)-3:])
	}
}

func TestDropLeavesKeepsEveryFailureButMissingVFs(t *testing.T) {
	err := dropLeaves(errors.Join(
		&NoVirtualFunctionsError{Model: "10de:26b9"},
		errors.New("0000:42:00.0: listing supported vGPU types: nvml down"),
	), isMissingVFs)
	if err == nil || !strings.Contains(err.Error(), "0000:42:00.0") || strings.Contains(err.Error(), "10de:26b9") {
		t.Errorf("dropLeaves = %v, want only the failing card", err)
	}
}

func TestSyncReportsACatalogItCannotReadAsApplyFailed(t *testing.T) {
	root := t.TempDir()
	writeCard(t, root, "0000:41:00.0", "10de", "26b9",
		vf{addr: "0000:41:00.4", current: "0", creatable: []string{l40s24C}},
	)
	catalog := filepath.Join(root, "0000:41:00.4", "nvidia", "creatable_vgpu_types")
	if err := os.Remove(catalog); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(catalog, 0o755); err != nil {
		t.Fatal(err)
	}
	a, client := newAgent(t, root, agentPod("agent-node1"))
	a.PodName = "agent-node1"

	_ = a.Sync(context.Background())
	if cond := layoutCondition(t, client, "agent-node1"); cond == nil || cond.Status != corev1.ConditionFalse || cond.Reason != "ApplyFailed" {
		t.Errorf("condition = %+v, want False/ApplyFailed", cond)
	}
}

func TestSyncDoesNotRewriteAnUnchangedCondition(t *testing.T) {
	root := t.TempDir()
	writeCard(t, root, "0000:41:00.0", "10de", "26b9", vf{addr: "0000:41:00.4", current: l40s24C})
	a, client := newAgent(t, root, agentPod("agent-node1"))
	a.PodName = "agent-node1"
	a.StateDir = t.TempDir()

	for range 3 {
		if err := a.Sync(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	patches := 0
	for _, action := range client.Actions() {
		if action.GetVerb() == "patch" && action.GetSubresource() == "status" {
			patches++
		}
	}
	if patches != 1 {
		t.Errorf("%d status patches over three identical syncs, want 1", patches)
	}
}

func TestSyncRetriesAConditionItCouldNotWrite(t *testing.T) {
	root := t.TempDir()
	writeCard(t, root, "0000:41:00.0", "10de", "26b9", vf{addr: "0000:41:00.4", current: l40s24C})
	a, client := newAgent(t, root, agentPod("agent-node1"))
	a.PodName = "agent-node1"
	a.StateDir = t.TempDir()
	failing := true
	client.PrependReactor("patch", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if failing && action.GetSubresource() == "status" {
			return true, nil, errors.New("apiserver unavailable")
		}
		return false, nil, nil
	})

	_ = a.Sync(context.Background())
	failing = false
	if err := a.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if cond := layoutCondition(t, client, "agent-node1"); cond == nil || cond.Status != corev1.ConditionTrue {
		t.Errorf("condition = %+v, want True written on the sync after the failed patch", cond)
	}
}

func TestSyncWarnsOnTheNodeWhenTheConditionCannotBeWritten(t *testing.T) {
	root := t.TempDir()
	writeCard(t, root, "0000:41:00.0", "10de", "26b9", vf{addr: "0000:41:00.4", current: l40s24C})
	a, client := newAgent(t, root, agentPod("agent-node1"))
	a.PodName = "agent-node1"
	setProfile(t, client, "NVIDIA_L40S-48C")
	client.PrependReactor("patch", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		return action.GetSubresource() == "status", nil, errors.New("forbidden")
	})

	_ = a.Sync(context.Background())
	if n := len(nodeWarnings(t, client)); n != 1 {
		t.Errorf("%d node warnings, want 1 although the condition could not be written", n)
	}
}

func TestSyncKeepsTheTransitionTimeWhileTheStatusStays(t *testing.T) {
	root := t.TempDir()
	writeCard(t, root, "0000:41:00.0", "10de", "26b9", vf{addr: "0000:41:00.4", current: l40s24C})
	a, client := newAgent(t, root, agentPod("agent-node1"))
	a.PodName = "agent-node1"
	setProfile(t, client, "NVIDIA_L40S-48C")
	_ = a.Sync(context.Background())
	first := layoutCondition(t, client, "agent-node1").LastTransitionTime

	time.Sleep(1100 * time.Millisecond)
	setProfile(t, client, "NVIDIA_L40S-8C")
	_ = a.Sync(context.Background())
	cond := layoutCondition(t, client, "agent-node1")
	if !strings.Contains(cond.Message, "NVIDIA_L40S-8C") {
		t.Fatalf("condition = %+v, want the new refusal", cond)
	}
	if !cond.LastTransitionTime.Equal(&first) {
		t.Errorf("lastTransitionTime moved from %v to %v while the status stayed False", first, cond.LastTransitionTime)
	}
}

func TestSyncReportsAModelWithoutVFsAsUnknownWithoutAWarning(t *testing.T) {
	root := t.TempDir()
	writeCard(t, root, "0000:41:00.0", "10de", "26b9")
	a, client := newAgent(t, root, agentPod("agent-node1"))
	a.PodName = "agent-node1"
	a.StateDir = t.TempDir()

	if err := a.Sync(context.Background()); err != nil {
		t.Errorf("Sync returned %v for VFs that do not exist yet", err)
	}
	cond := layoutCondition(t, client, "agent-node1")
	if cond == nil || cond.Status != corev1.ConditionUnknown || cond.Reason != "NoVirtualFunctions" {
		t.Errorf("condition = %+v, want Unknown/NoVirtualFunctions", cond)
	}
	if n := len(nodeWarnings(t, client)); n != 0 {
		t.Errorf("%d node warnings for VFs that a boot creates a moment later", n)
	}
}

// Each step is checked against the one before: the condition is patched only
// when the outcome changes, its transition time moves only when the status
// does, and each change to a failure is recorded on the node once.
func TestSyncReportsEachChangeOfOutcomeOnce(t *testing.T) {
	root := t.TempDir()
	writeCard(t, root, "0000:41:00.0", "10de", "26b9", vf{addr: "0000:41:00.4", current: l40s24C})
	pod := agentPod("agent-node1")
	earlier := metav1.NewTime(time.Now().Add(-time.Hour).Truncate(time.Second))
	pod.Status.Conditions = []corev1.PodCondition{{
		Type: LayoutAppliedCondition, Status: corev1.ConditionFalse, Reason: "ProfileNotSupported",
		Message: "old", LastTransitionTime: earlier,
	}}
	a, client := newAgent(t, root, pod)
	a.PodName = "agent-node1"
	a.StateDir = t.TempDir()
	patches := 0
	client.PrependReactor("patch", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() == "status" {
			patches++
		}
		return false, nil, nil
	})

	for i, step := range []struct {
		profile     string
		status      corev1.ConditionStatus
		patches     int
		keptEarlier bool
		warnings    int
	}{
		{"NVIDIA_L40S-48C", corev1.ConditionFalse, 1, true, 1},
		{"NVIDIA_L40S-48C", corev1.ConditionFalse, 1, true, 1},
		{"NVIDIA_L40S-24C", corev1.ConditionTrue, 2, false, 1},
		{"NVIDIA_L40S-48C", corev1.ConditionFalse, 3, false, 2},
		{"NVIDIA_L40S-8C", corev1.ConditionFalse, 4, false, 3},
	} {
		setProfile(t, client, step.profile)
		_ = a.Sync(context.Background())
		cond := layoutCondition(t, client, "agent-node1")
		if cond == nil || cond.Status != step.status {
			t.Fatalf("step %d (%s): condition = %+v, want %s", i, step.profile, cond, step.status)
		}
		if patches != step.patches {
			t.Errorf("step %d (%s): %d status patches so far, want %d", i, step.profile, patches, step.patches)
		}
		if kept := cond.LastTransitionTime.Equal(&earlier); kept != step.keptEarlier {
			t.Errorf("step %d (%s): transition time %v, kept from before = %t, want %t",
				i, step.profile, cond.LastTransitionTime, kept, step.keptEarlier)
		}
		if n := len(nodeWarnings(t, client)); n != step.warnings {
			t.Errorf("step %d (%s): %d node warnings so far, want %d", i, step.profile, n, step.warnings)
		}
	}
}

// Without its pod name the agent has no condition to write: it reports a
// failure as a node event and neither reads nor patches its own pod.
func TestSyncWithoutAPodNameLeavesItsOwnPodAlone(t *testing.T) {
	root := t.TempDir()
	writeCard(t, root, "0000:41:00.0", "10de", "26b9", vf{addr: "0000:41:00.4", current: l40s24C})
	a, client := newAgent(t, root, agentPod("agent-node1"))
	a.StateDir = t.TempDir()
	setProfile(t, client, "NVIDIA_L40S-48C")
	client.ClearActions()

	_ = a.Sync(context.Background())
	for _, action := range client.Actions() {
		if action.GetResource().Resource != "pods" {
			continue
		}
		if list, ok := action.(k8stesting.ListAction); ok && strings.Contains(list.GetListRestrictions().Fields.String(), "metadata.name") {
			t.Errorf("listed pods by name %q without a pod name", list.GetListRestrictions().Fields)
		}
		if action.GetSubresource() == "status" {
			t.Errorf("%s pods/status without a pod name", action.GetVerb())
		}
	}
	if n := len(nodeWarnings(t, client)); n != 1 {
		t.Errorf("%d node warnings, want the refusal recorded on the node", n)
	}
}

func TestSyncKeepsTheTransitionTimeAcrossAnAgentRestart(t *testing.T) {
	root := t.TempDir()
	writeCard(t, root, "0000:41:00.0", "10de", "26b9", vf{addr: "0000:41:00.4", current: l40s24C})
	pod := agentPod("agent-node1")
	earlier := metav1.NewTime(time.Now().Add(-time.Hour).Truncate(time.Second))
	pod.Status.Conditions = []corev1.PodCondition{{
		Type: LayoutAppliedCondition, Status: corev1.ConditionFalse, Reason: "ProfileNotSupported",
		Message: "old", LastTransitionTime: earlier,
	}}
	a, client := newAgent(t, root, pod)
	a.PodName = "agent-node1"
	setProfile(t, client, "NVIDIA_L40S-48C")

	_ = a.Sync(context.Background())
	cond := layoutCondition(t, client, "agent-node1")
	if cond == nil || !cond.LastTransitionTime.Equal(&earlier) {
		t.Errorf("condition = %+v, want the transition time %v kept from before the agent restarted", cond, earlier)
	}
}

func TestSyncKeepsTheTransitionTimeOfAConditionWrittenLate(t *testing.T) {
	root := t.TempDir()
	writeCard(t, root, "0000:41:00.0", "10de", "26b9", vf{addr: "0000:41:00.4", current: l40s24C})
	a, client := newAgent(t, root, agentPod("agent-node1"))
	a.PodName = "agent-node1"
	if err := a.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	failing := true
	client.PrependReactor("patch", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if failing && action.GetSubresource() == "status" {
			return true, nil, errors.New("apiserver unavailable")
		}
		return false, nil, nil
	})
	setProfile(t, client, "NVIDIA_L40S-48C")
	_ = a.Sync(context.Background())

	time.Sleep(2100 * time.Millisecond)
	retry := time.Now()
	failing = false
	_ = a.Sync(context.Background())
	cond := layoutCondition(t, client, "agent-node1")
	if cond == nil || cond.Status != corev1.ConditionFalse {
		t.Fatalf("condition = %+v, want False after the retry", cond)
	}
	if !cond.LastTransitionTime.Before(&metav1.Time{Time: retry.Add(-time.Second)}) {
		t.Errorf("lastTransitionTime %v is the retry at %v, not the transition", cond.LastTransitionTime, retry)
	}
}

func TestSyncWritesNoConditionBeforeItCouldReadThePod(t *testing.T) {
	root := t.TempDir()
	writeCard(t, root, "0000:41:00.0", "10de", "26b9", vf{addr: "0000:41:00.4", current: l40s24C})
	a, client := newAgent(t, root, agentPod("agent-node1"))
	a.PodName = "agent-node1"
	a.StateDir = t.TempDir()
	failing := true
	client.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		if failing {
			return true, nil, errors.New("forbidden")
		}
		return false, nil, nil
	})

	_ = a.Sync(context.Background())
	if cond := layoutCondition(t, client, "agent-node1"); cond != nil {
		t.Errorf("condition %+v written before the existing one could be read", cond)
	}
	failing = false
	_ = a.Sync(context.Background())
	if cond := layoutCondition(t, client, "agent-node1"); cond == nil || cond.Status != corev1.ConditionTrue {
		t.Errorf("condition = %+v, want True once the pod could be read", cond)
	}
}
