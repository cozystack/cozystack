// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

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

func TestSyncLogRecordsAFailureOnceUntilItChanges(t *testing.T) {
	var lines []string
	s := syncLog{log: funcr.New(func(_, args string) { lines = append(lines, args) }, funcr.Options{})}

	for _, err := range []error{
		errors.New("the card does not support NVIDIA_L40S-48C"),
		errors.New("the card does not support NVIDIA_L40S-48C"),
		errors.New("the card does not support NVIDIA_L40S-8C"),
		errors.New("the card does not support NVIDIA_L40S-8C"),
		nil,
		nil,
		errors.New("the card does not support NVIDIA_L40S-8C"),
	} {
		s.record(err)
	}
	want := []string{"L40S-48C", "L40S-8C", "sync failure cleared", "L40S-8C"}
	if len(lines) != len(want) {
		t.Fatalf("logged %d lines, want %d: %q", len(lines), len(want), lines)
	}
	for i, w := range want {
		if !strings.Contains(lines[i], w) {
			t.Errorf("line %d = %q, want it to mention %q", i, lines[i], w)
		}
	}
}

func TestRunLogsAPersistentFailureOnce(t *testing.T) {
	root := t.TempDir()
	writeCard(t, root, "0000:41:00.0", "10de", "26b9", vf{addr: "0000:41:00.4", current: l40s24C})
	a, client := newAgent(t, root)
	setProfile(t, client, "NVIDIA_L40S-48C")
	var mu sync.Mutex
	var failed, syncs int
	a.Log = funcr.New(func(_, args string) {
		mu.Lock()
		defer mu.Unlock()
		if strings.Contains(args, "sync failed") {
			failed++
		}
	}, funcr.Options{})
	client.PrependReactor("get", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
		mu.Lock()
		defer mu.Unlock()
		syncs++
		return false, nil, nil
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx, 10*time.Millisecond) }()
	waitFor(t, "several syncs", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return syncs >= 4
	})
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if failed != 1 {
		t.Errorf("%d \"sync failed\" lines over %d syncs of the same failure, want 1", failed, syncs)
	}
}
