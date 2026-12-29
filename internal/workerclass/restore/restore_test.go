// SPDX-License-Identifier: Apache-2.0

package restore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	corev1 "k8s.io/api/core/v1"
	ext "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// clientRender renders without a cluster, which the pools here need none for.
func clientRender(ctx context.Context, hr *helmv2.HelmRelease, chart string, values map[string]any) ([]byte, error) {
	raw, err := json.Marshal(values)
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "restore-render-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	file := filepath.Join(dir, "values.json")
	if err = os.WriteFile(file, raw, 0o600); err != nil {
		return nil, err
	}
	return exec.CommandContext(ctx, "helm", "template", hr.GetReleaseName(), chart, "--namespace", hr.GetReleaseNamespace(), "--values", file).Output()
}

// runningPool renders a pool without a class with stored, and returns the
// objects a cluster holds for it once its reconcile Job has run.
func runningPool(t *testing.T, stored map[string]any) []client.Object {
	t.Helper()
	docs := render(t, stored)
	bootstrap := liveBootstrap(t, docs["Job"])
	bootstrap.SetNamespace("tenant-test")
	bootstrap.SetName(templateNames(docs["MachineDeployment"])[0])
	objects := []client.Object{docs["MachineDeployment"], bootstrap, docs["KubevirtMachineTemplate"]}
	if ca := docs["ConfigMap"]; ca != nil {
		ca.SetNamespace("tenant-test")
		objects = append(objects, ca)
	}
	return objects
}

func classedRelease(values map[string]any) *helmv2.HelmRelease {
	raw, _ := json.Marshal(values)
	return &helmv2.HelmRelease{
		ObjectMeta: metav1.ObjectMeta{Name: "kubernetes-nodes-k-md0", Namespace: "tenant-test", ResourceVersion: "1",
			Labels: map[string]string{kindLabel: "KubernetesNodes"}},
		Spec: helmv2.HelmReleaseSpec{Values: &ext.JSON{Raw: raw}},
	}
}

func newClient(t *testing.T, objects ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := helmv2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
}

var base = map[string]any{"cluster": "k", "version": "v1.35", "instanceType": "", "resources": map[string]any{"cpu": "2", "memory": "4Gi"}, "_cluster": map[string]any{"cluster-domain": "cozy.local"}}

// The class a pool names may have been edited since the pool was rendered;
// the pool runs what it was rendered from, so that is what is restored.
func TestRestoreReadsWhatThePoolRunsNotItsClass(t *testing.T) {
	stored := MergeValues(base, map[string]any{"talos": map[string]any{
		"version": "v1.13.6", "imageFactoryURL": "https://factory.example.org", "imageFactoryCA": "",
		"registryMirrors": map[string]any{"docker.io": map[string]any{"endpoints": []any{"https://mirror.example.org"}}},
	}})
	classed := MergeValues(base, map[string]any{"workerClassName": "edited"})
	edited := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "cozystack.io/v1alpha1", "kind": "WorkerClass",
		"metadata": map[string]any{"name": "edited"}, "spec": map[string]any{"bootstrapProvider": "talos", "bootstrapConfig": map[string]any{"version": "v1.13.12"}}}}
	hr := classedRelease(classed)
	r := &Restorer{Client: newClient(t, append(runningPool(t, stored), hr, edited)...), OldChart: chart, Render: clientRender}
	values, err := r.Restore(context.Background(), hr)
	if err != nil {
		t.Fatal(err)
	}
	talos := values["talos"].(map[string]any)
	if talos["version"] != "v1.13.6" || talos["imageFactoryURL"] != "https://factory.example.org" || values["workerClassName"] != nil {
		t.Fatalf("restored %v", values)
	}
}

// The hook finds a pool's MachineDeployment under the name the chart gives
// it, which follows clusterReleaseName when the pool carries one, so restore
// has to find it there too.
func TestRestoreFindsAPoolAttachedToAnotherClusterRelease(t *testing.T) {
	stored := MergeValues(base, map[string]any{"clusterReleaseName": "other-cluster"})
	objects := runningPool(t, stored)
	if name := objects[0].GetName(); name != "other-cluster-md0" {
		t.Fatalf("the chart names the MachineDeployment %q", name)
	}
	hr := classedRelease(MergeValues(stored, map[string]any{"workerClassName": "talos"}))
	r := &Restorer{Client: newClient(t, append(objects, hr)...), OldChart: chart, Render: clientRender}
	values, err := r.Restore(context.Background(), hr)
	if err != nil {
		t.Fatal(err)
	}
	if values["workerClassName"] != nil || values["clusterReleaseName"] != "other-cluster" {
		t.Fatalf("restored %v", values)
	}
}

func TestRestoreRefusesAPoolTheEarlierChartRendersOtherwise(t *testing.T) {
	objects := runningPool(t, base)
	md := objects[0].(*unstructured.Unstructured)
	if err := unstructured.SetNestedField(md.Object, "kubernetes-k-md0-000000", "spec", "template", "spec", "infrastructureRef", "name"); err != nil {
		t.Fatal(err)
	}
	machine := objects[2].(*unstructured.Unstructured)
	machine.SetName("kubernetes-k-md0-000000")
	hr := classedRelease(MergeValues(base, map[string]any{"workerClassName": "talos"}))
	r := &Restorer{Client: newClient(t, append(objects, hr)...), OldChart: chart, Render: clientRender}
	if _, err := r.Restore(context.Background(), hr); err == nil || !strings.Contains(err.Error(), "rendered anew in a way that chart cannot reproduce") {
		t.Fatalf("err = %v", err)
	}
}

// The chart before WorkerClass renders Talos workers only, so a Kairos pool
// has nothing to go back to; the rollback steps remove it first.
func TestRestoreRefusesAKairosPool(t *testing.T) {
	md := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "cluster.x-k8s.io/v1beta1", "kind": "MachineDeployment",
		"metadata": map[string]any{"name": "kubernetes-k-md0", "namespace": "tenant-test"},
		"spec": map[string]any{"template": map[string]any{"spec": map[string]any{
			"bootstrap":         map[string]any{"configRef": map[string]any{"kind": "KairosConfigTemplate", "name": "kubernetes-k-md0-kairos-aaaaaa"}},
			"infrastructureRef": map[string]any{"kind": "KubevirtMachineTemplate", "name": "kubernetes-k-md0-bbbbbb"},
		}}},
	}}
	hr := classedRelease(MergeValues(base, map[string]any{"workerClassName": "kairos"}))
	r := &Restorer{Client: newClient(t, md, hr), OldChart: chart, Render: clientRender}
	_, err := r.Restore(context.Background(), hr)
	if err == nil || !strings.Contains(err.Error(), "bootstrapped by a KairosConfigTemplate, and the chart before WorkerClass renders Talos workers only: remove the pool before the rollback") {
		t.Fatalf("err = %v", err)
	}

	unstructured.RemoveNestedField(md.Object, "spec", "template", "spec", "bootstrap")
	r = &Restorer{Client: newClient(t, md, hr), OldChart: chart, Render: clientRender}
	if _, err = r.Restore(context.Background(), hr); err == nil || err.Error() != "the pool's MachineDeployment names no bootstrap template" {
		t.Fatalf("err = %v", err)
	}
}

func TestWriteHoldsThePool(t *testing.T) {
	hr := classedRelease(MergeValues(base, map[string]any{"workerClassName": "talos"}))
	c := newClient(t, hr)
	live := &helmv2.HelmRelease{}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(hr), live); err != nil {
		t.Fatal(err)
	}
	if err := Write(context.Background(), c, live, map[string]any{"cluster": "k", "talos": map[string]any{"version": "v1.13.6"}}); err != nil {
		t.Fatal(err)
	}
	got := &helmv2.HelmRelease{}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(hr), got); err != nil {
		t.Fatal(err)
	}
	if got.Annotations[HoldAnnotation] == "" || !bytes.Contains(got.Spec.Values.Raw, []byte(`"version":"v1.13.6"`)) || bytes.Contains(got.Spec.Values.Raw, []byte("workerClassName")) {
		t.Fatalf("written %v %s", got.Annotations, got.Spec.Values.Raw)
	}
}

func TestAllReportsEveryPoolAndFailsAfterTheLast(t *testing.T) {
	pool := func(name string, labels, annotations map[string]string) *helmv2.HelmRelease {
		labels[kindLabel] = "KubernetesNodes"
		return &helmv2.HelmRelease{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "tenant-a", Labels: labels, Annotations: annotations}}
	}
	c := newClient(t,
		pool("a-parent", map[string]string{RenderedByLabel: "computeplane-cluster"}, nil),
		pool("b-held", map[string]string{}, map[string]string{HoldAnnotation: heldValue}),
		pool("c-classless", map[string]string{}, nil),
		pool("d-broken", map[string]string{}, nil),
		pool("e-good", map[string]string{}, nil),
	)
	var out bytes.Buffer
	err := All(context.Background(), c, func(_ context.Context, hr *helmv2.HelmRelease) (string, error) {
		switch hr.Name {
		case "c-classless":
			return "", ErrNoClass
		case "d-broken":
			return "", errors.New("templates differ")
		}
		return "restored", nil
	}, &out)
	if err == nil || !strings.Contains(err.Error(), "1 of 5 pools failed") {
		t.Fatalf("err = %v", err)
	}
	for _, line := range []string{"a-parent: skipped: rendered by HelmRelease", "b-held: skipped", "c-classless: skipped", "d-broken: failed: templates differ", "e-good: restored"} {
		if !strings.Contains(out.String(), line) {
			t.Errorf("missing %q in:\n%s", line, out.String())
		}
	}
}

type brokenWriter struct{}

var errClosed = errors.New("output closed")

func (brokenWriter) Write([]byte) (int, error) { return 0, errClosed }

func TestAllGoesOnPastAWriteErrorAndReturnsIt(t *testing.T) {
	names := []string{"a-good", "b-broken", "c-good"}
	var objects []client.Object
	for _, name := range names {
		objects = append(objects, &helmv2.HelmRelease{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "tenant-a", Labels: map[string]string{kindLabel: "KubernetesNodes"}}})
	}
	var restored []string
	err := All(context.Background(), newClient(t, objects...), func(_ context.Context, hr *helmv2.HelmRelease) (string, error) {
		restored = append(restored, hr.Name)
		if hr.Name == "b-broken" {
			return "", errors.New("templates differ")
		}
		return "restored", nil
	}, brokenWriter{})
	if !slices.Equal(restored, names) {
		t.Fatalf("restored %v, want every pool %v", restored, names)
	}
	if !errors.Is(err, errClosed) || !strings.Contains(err.Error(), "1 of 3 pools failed") {
		t.Fatalf("err = %v, want the write error and the failure count", err)
	}
}
