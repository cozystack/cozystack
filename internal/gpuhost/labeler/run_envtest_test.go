// SPDX-License-Identifier: Apache-2.0
//go:build envtest

package labeler

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/cozystack/cozystack/internal/gpuhost"
)

// A layout the labeler cannot parse must not end it: the pod stays up and
// unready, says why on itself, and leaves the lease to the pods that still
// run the last good layout. Once the file parses, the pod asks to be
// restarted to load it.
func TestEnvtest_LabelerWithAnUnusableLayoutStaysUpAndSaysWhy(t *testing.T) {
	env := &envtest.Environment{ControlPlaneStartTimeout: 2 * time.Minute}
	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("start envtest: %v", err)
	}
	defer func() { _ = env.Stop() }()
	admin := kubernetes.NewForConfigOrDie(cfg)
	createNamespace(t, admin, podNS)

	// Every entry is wrong, so the error runs past what an event note takes.
	layout := filepath.Join(t.TempDir(), "layout.yaml")
	bad := "nodes:\n" + strings.Repeat("- selector:\n    matchExpressions:\n    - {key: pool, operator: Bananas, values: [a]}\n", 15)
	if err := os.WriteFile(layout, []byte(bad), 0o644); err != nil {
		t.Fatal(err)
	}
	probe := freeAddr(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, cfg, Options{
			LayoutFile:   layout,
			ProbeAddr:    probe,
			LeaderElect:  true,
			PodName:      "gpu-host-labeler-1",
			PodNamespace: podNS,
			PodUID:       "uid-1",
		}, logr.Discard())
	}()

	var note string
	waitUntil(t, done, "a LayoutInvalid event about the pod", func() bool {
		events, err := admin.EventsV1().Events(podNS).List(ctx, metav1.ListOptions{})
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range events.Items {
			if e.Reason == "LayoutInvalid" && e.Regarding.Kind == "Pod" && e.Regarding.Namespace == podNS &&
				e.Regarding.Name == "gpu-host-labeler-1" && e.Regarding.UID == "uid-1" {
				note = e.Note
			}
		}
		return note != ""
	})
	if !strings.Contains(note, "Bananas") || !strings.HasSuffix(note, invalidLayoutConsequence) || len(note) > eventNoteLimit {
		t.Errorf("event note %q, want what is wrong, what follows, and at most %d bytes", note, eventNoteLimit)
	}
	if code := get(t, probe, "/readyz"); code != http.StatusInternalServerError {
		t.Errorf("readyz = %d with a layout it cannot use, want unready so a rollout keeps the pods that can label", code)
	}
	if code := get(t, probe, "/healthz"); code != http.StatusOK {
		t.Errorf("healthz = %d while the layout is still bad, want alive", code)
	}
	time.Sleep(2 * time.Second)
	if _, err := admin.CoordinationV1().Leases(podNS).Get(ctx, leaderElectionID, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("lease lookup returned %v, want not found: no lease with a layout it cannot use", err)
	}

	if err := os.WriteFile(layout, []byte(validLayout), 0o644); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, done, "healthz to ask for a restart once the layout parses", func() bool {
		return get(t, probe, "/healthz") == http.StatusInternalServerError
	})

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Run returned %v after cancel, want nil", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
}

const validLayout = "nodes:\n- selector:\n    matchLabels: {pool: vgpu}\n  profiles:\n    \"10de:26b9\": NVIDIA_L40S-24C\n"

func TestEnvtest_LabelerWithAValidLayoutLeadsAndLabels(t *testing.T) {
	env := &envtest.Environment{ControlPlaneStartTimeout: 2 * time.Minute}
	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("start envtest: %v", err)
	}
	defer func() { _ = env.Stop() }()
	admin := kubernetes.NewForConfigOrDie(cfg)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	createNamespace(t, admin, podNS)
	if _, err := admin.CoreV1().Nodes().Create(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name:   "gpu-1",
		Labels: map[string]string{gpuhost.GPUNodeLabel: "true", "pool": "vgpu"},
	}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	layout := filepath.Join(t.TempDir(), "layout.yaml")
	if err := os.WriteFile(layout, []byte(validLayout), 0o644); err != nil {
		t.Fatal(err)
	}
	probe := freeAddr(t)

	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, cfg, Options{
			LayoutFile:   layout,
			ProbeAddr:    probe,
			LeaderElect:  true,
			PodName:      "gpu-host-labeler-1",
			PodNamespace: podNS,
			PodUID:       "uid-1",
		}, logr.Discard())
	}()

	waitUntil(t, done, "the node labelled from the layout", func() bool {
		node, err := admin.CoreV1().Nodes().Get(ctx, "gpu-1", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return node.Labels[gpuhost.WorkloadLabel] == gpuhost.WorkloadVGPU &&
			node.Labels[gpuhost.ModelLabel("10de", "26b9")] == "NVIDIA_L40S-24C"
	})
	if code := get(t, probe, "/readyz"); code != http.StatusOK {
		t.Errorf("readyz = %d with a valid layout, want ready", code)
	}
	if code := get(t, probe, "/healthz"); code != http.StatusOK {
		t.Errorf("healthz = %d with a valid layout, want alive: a failing check restarts every labeler", code)
	}
	if _, err := admin.CoordinationV1().Leases(podNS).Get(ctx, leaderElectionID, metav1.GetOptions{}); err != nil {
		t.Errorf("no lease with a valid layout: %v", err)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Run returned %v after cancel, want nil", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
}

// podNS is not default, where client-go puts an event whose object names
// no namespace, so a pod reference that lost its namespace shows.
const podNS = "gpu-host"

func createNamespace(t *testing.T, admin kubernetes.Interface, name string) {
	t.Helper()
	if _, err := admin.CoreV1().Namespaces().Create(context.Background(),
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func freeAddr(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	return listener.Addr().String()
}

func get(t *testing.T, addr, path string) int {
	t.Helper()
	resp, err := http.Get(fmt.Sprintf("http://%s%s", addr, path))
	if err != nil {
		return 0
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

// waitUntil fails the test if Run returns first or cond does not hold in time.
func waitUntil(t *testing.T, done <-chan error, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !cond() {
		select {
		case err := <-done:
			t.Fatalf("Run returned %v while waiting for %s", err, what)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(200 * time.Millisecond)
	}
}
