// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/cozystack/cozystack/internal/gpuhost"
)

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestRunSyncsAtStartAndWhenTheNodeLabelsChange(t *testing.T) {
	root := t.TempDir()
	writeCard(t, root, "0000:41:00.0", "10de", "26b9",
		vf{addr: "0000:41:00.4", current: "0", creatable: []string{l40s24C}},
	)
	a, client := newAgent(t, root, pluginPod("mine", "node1", vgpuPluginLabels))
	ctx := context.Background()
	node, err := client.CoreV1().Nodes().Get(ctx, "node1", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	node.Labels[gpuhost.WorkloadLabel] = gpuhost.WorkloadPassthrough
	if node, err = client.CoreV1().Nodes().Update(ctx, node, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}

	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- a.Run(runCtx, time.Hour) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()

	waitFor(t, "the first sync to restart the plugin", func() bool { return !podNames(t, client)["mine"] })

	node.Labels[gpuhost.WorkloadLabel] = gpuhost.WorkloadVGPU
	if _, err := client.CoreV1().Nodes().Update(ctx, node, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the label change to write the profile", func() bool { return current(t, root, "0000:41:00.4") == l40s24C })
}

func TestRunResyncPicksUpVFsCreatedAfterTheStart(t *testing.T) {
	root := t.TempDir()
	writeCard(t, root, "0000:41:00.0", "10de", "26b9")
	a, client := newAgent(t, root, pluginPod("mine", "node1", vgpuPluginLabels))

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx, 20*time.Millisecond) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()

	waitFor(t, "the first sync to restart the plugin", func() bool { return !podNames(t, client)["mine"] })

	// The node does not change from here on, so only the resync can see
	// the VF the host creates now.
	writeCard(t, root, "0000:41:00.0", "10de", "26b9",
		vf{addr: "0000:41:00.4", current: "0", creatable: []string{l40s24C}},
	)
	waitFor(t, "the resync to write the new VF", func() bool { return current(t, root, "0000:41:00.4") == l40s24C })
}
