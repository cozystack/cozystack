// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"errors"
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

func TestSyncRestartsThePluginOnceAfterTheAgentStarts(t *testing.T) {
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
	a.pluginCurrent = true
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
	a.pluginCurrent = true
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
