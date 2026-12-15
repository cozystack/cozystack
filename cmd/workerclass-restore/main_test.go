package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"strings"
	"testing"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/cozystack/cozystack/internal/kubernetesworker/config"
	"github.com/cozystack/cozystack/internal/kubernetesworker/controller"
	"github.com/cozystack/cozystack/internal/kubernetesworker/restore"
	appsv1alpha1 "github.com/cozystack/cozystack/pkg/apis/apps/v1alpha1"
)

func TestRequiresExplicitTargetAndRenderProofInputs(t *testing.T) {
	if err := run(nil); err == nil {
		t.Fatal("implicit kubeconfig/target allowed")
	}
	all := map[string]string{"kubeconfig": "/nonexistent/kubeconfig", "context": "c", "namespace": "tenant-a", "release": "pool", "current-chart": "/current", "old-chart": "/old"}
	for missing := range all {
		var args []string
		for name, value := range all {
			if name != missing {
				args = append(args, "--"+name+"="+value)
			}
		}
		err := run(args)
		if err == nil || !strings.Contains(err.Error(), "are required") {
			t.Fatalf("without --%s: %v", missing, err)
		}
	}
}

func TestHelmTemplateCommandUsesEffectiveReleaseIdentity(t *testing.T) {
	const (
		poolRelease      = "kubernetes-nodes-k-md0"
		poolRecord       = "pool-record"
		tenantNamespace  = "tenant-test"
		controlNamespace = "flux-system"
	)
	tests := []struct {
		name, record, namespace, release, target, wantName, wantNamespace string
	}{
		{
			name: "default identity", record: poolRelease, namespace: tenantNamespace,
			wantName: poolRelease, wantNamespace: tenantNamespace,
		},
		{
			name: "explicit release name", record: poolRecord, namespace: tenantNamespace,
			release: poolRelease, wantName: poolRelease, wantNamespace: tenantNamespace,
		},
		{
			name: "explicit target namespace", record: poolRecord, namespace: controlNamespace,
			release: poolRelease, target: tenantNamespace,
			wantName: poolRelease, wantNamespace: tenantNamespace,
		},
		{
			name: "target namespace default name", record: poolRecord, namespace: controlNamespace,
			target: tenantNamespace, wantName: "tenant-test-pool-record", wantNamespace: tenantNamespace,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hr := &helmv2.HelmRelease{
				ObjectMeta: metav1.ObjectMeta{Name: tt.record, Namespace: tt.namespace},
				Spec: helmv2.HelmReleaseSpec{
					ReleaseName: tt.release, TargetNamespace: tt.target,
				},
			}
			cmd := helmTemplateCommand(context.Background(), hr, "chart", "kubeconfig", "context", "values.json")
			want := []string{
				"helm", "template", tt.wantName, "chart", "--namespace", tt.wantNamespace,
				"--kubeconfig", "kubeconfig", "--kube-context", "context", "--dry-run=server", "--values", "values.json",
			}
			if !reflect.DeepEqual(cmd.Args, want) {
				t.Errorf("arguments = %q, want %q", cmd.Args, want)
			}
		})
	}
}

func TestAClasslessPoolIsRefusedAsLegacyBeforeAnyClassRead(t *testing.T) {
	_, err := poolClass(context.Background(), nil, "")
	if !errors.Is(err, errLegacy) || err.Error() != "pool is already legacy" {
		t.Fatalf("err = %v, want the legacy refusal", err)
	}
}

func TestAClassSetThroughValuesFromIsRefusedBeforeTheInlineName(t *testing.T) {
	references := map[string]any{"workerClassName": "other"}
	for _, inline := range []map[string]any{{"workerClassName": "custom"}, {}} {
		if _, err := inlineClass(inline, references); err == nil || !strings.Contains(err.Error(), "set through valuesFrom") {
			t.Fatalf("inline %v: err = %v, want the valuesFrom refusal", inline, err)
		}
	}
	inline := map[string]any{"workerClassName": "custom"}
	if got, _ := config.ClassName(restore.MergeValues(references, inline)); got != "custom" {
		t.Fatalf("effective class = %q, want the inline one", got)
	}
	if name, err := inlineClass(inline, map[string]any{}); err != nil || name != "custom" {
		t.Fatalf("references without a class: %q, %v", name, err)
	}
}

func TestRestorationAndHoldAreOneConditionalWrite(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := helmv2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	writes := 0
	hr := &helmv2.HelmRelease{ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: "tenant-a", ResourceVersion: "3"}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(hr).WithInterceptorFuncs(interceptor.Funcs{Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
		writes++
		data, err := patch.Data(obj)
		if err != nil {
			return err
		}
		var body map[string]any
		if err := json.Unmarshal(data, &body); err != nil {
			return err
		}
		metadata := body["metadata"].(map[string]any)
		if metadata["resourceVersion"] != "3" || metadata["annotations"].(map[string]any)[config.RollbackHoldAnnotation] != config.RestoredForRollback {
			t.Fatalf("patch does not carry version and hold: %s", data)
		}
		values := body["spec"].(map[string]any)["values"].(map[string]any)
		if _, exists := values[config.ClassField]; exists || values["talos"] == nil {
			t.Fatalf("patch does not restore the values: %s", data)
		}
		return cl.Patch(ctx, obj, patch, opts...)
	}}).Build()
	if err := writeRestored(context.Background(), c, hr, []byte(`{"cluster":"k","talos":{"version":"v1.13.6"}}`)); err != nil {
		t.Fatal(err)
	}
	if writes != 1 {
		t.Fatalf("writes %d, want one", writes)
	}
}

func TestRepairTakesTheCurrentChartOnly(t *testing.T) {
	base := []string{"--kubeconfig=/nonexistent/kubeconfig", "--context=c", "--namespace=tenant-a", "--release=pool", "--current-chart=/current", "--repair"}
	if err := run(append(base, "--old-chart=/old")); err == nil || !strings.Contains(err.Error(), "takes no old-chart") {
		t.Fatalf("repair with an old chart: %v", err)
	}
	if err := run(base); err == nil || strings.Contains(err.Error(), "are required") {
		t.Fatalf("repair without an old chart stopped at argument checks: %v", err)
	}
	if err := run(base[:len(base)-1]); err == nil || !strings.Contains(err.Error(), "are required") {
		t.Fatalf("a rollback without an old chart: %v", err)
	}
}

func TestRepairComparesWithTheLiveMachineDeploymentOfTheRender(t *testing.T) {
	rendered := []byte(`apiVersion: cluster.x-k8s.io/v1beta1
kind: MachineDeployment
metadata:
  name: kubernetes-k-md0
  namespace: tenant-a
spec:
  template:
    spec:
      bootstrap:
        configRef:
          name: talos-b
      infrastructureRef:
        name: machine-a
`)
	live := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "cluster.x-k8s.io/v1beta1", "kind": "MachineDeployment",
		"metadata": map[string]any{"name": "kubernetes-k-md0", "namespace": "tenant-a", "annotations": map[string]any{"workerclasses.cozystack.io/renderer": "class-aware"}},
		"spec":     map[string]any{"template": map[string]any{"spec": map[string]any{"bootstrap": map[string]any{"configRef": map[string]any{"name": "talos-b"}}, "infrastructureRef": map[string]any{"name": "machine-a"}}}},
	}}
	c := fake.NewClientBuilder().WithObjects(live).Build()
	if err := verifyRepair(context.Background(), c, rendered); err != nil {
		t.Fatal(err)
	}
	if err := verifyRepair(context.Background(), fake.NewClientBuilder().Build(), rendered); err == nil || !strings.Contains(err.Error(), "live MachineDeployment") {
		t.Fatalf("missing live MachineDeployment: %v", err)
	}
	other := bytes.Replace(rendered, []byte("talos-b"), []byte("talos-c"), 1)
	if err := verifyRepair(context.Background(), c, other); err == nil || !strings.Contains(err.Error(), "other templates") {
		t.Fatalf("changed bootstrap template: %v", err)
	}
}

func poolRelease(namespace, name, kind string, labels, annotations map[string]string) *helmv2.HelmRelease {
	all := map[string]string{appsv1alpha1.ApplicationKindLabel: kind}
	maps.Copy(all, labels)
	return &helmv2.HelmRelease{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, Labels: all, Annotations: annotations}}
}

func releaseClient(t *testing.T, objects ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := helmv2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
}

func TestAllModeVisitsThePoolReleasesOfEveryNamespace(t *testing.T) {
	c := releaseClient(t,
		poolRelease("tenant-b", "kubernetes-nodes-k-md0", "KubernetesNodes", nil, nil),
		poolRelease("tenant-a", "kubernetes-nodes-k-md1", "KubernetesNodes", nil, nil),
		poolRelease("tenant-a", "kubernetes-k", "Kubernetes", nil, nil),
	)
	var visited []string
	var out bytes.Buffer
	err := restoreAll(context.Background(), c, func(_ context.Context, hr *helmv2.HelmRelease) ([]byte, error) {
		visited = append(visited, hr.Namespace+"/"+hr.Name)
		return []byte(`{}`), nil
	}, false, &out)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"tenant-a/kubernetes-nodes-k-md1", "tenant-b/kubernetes-nodes-k-md0"}; !reflect.DeepEqual(visited, want) {
		t.Fatalf("visited %v, want %v", visited, want)
	}
	if !strings.Contains(out.String(), "tenant-a/kubernetes-nodes-k-md1: proven, not written") {
		t.Fatalf("a run without --apply does not say nothing was written:\n%s", out.String())
	}
}

func TestAllModeNamesWhyAPoolIsLeftAlone(t *testing.T) {
	c := releaseClient(t,
		poolRelease("tenant-a", "computeplane-md0", "KubernetesNodes", map[string]string{controller.RenderedByLabel: "computeplane"}, nil),
		poolRelease("tenant-a", "held", "KubernetesNodes", nil, map[string]string{config.RollbackHoldAnnotation: config.RestoredForRollback}),
		poolRelease("tenant-a", "legacy", "KubernetesNodes", nil, nil),
	)
	var visited []string
	var out bytes.Buffer
	err := restoreAll(context.Background(), c, func(_ context.Context, hr *helmv2.HelmRelease) ([]byte, error) {
		visited = append(visited, hr.Name)
		return nil, errLegacy
	}, true, &out)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(visited, []string{"legacy"}) {
		t.Fatalf("restored %v, want only the pool neither rendered by a parent nor held", visited)
	}
	for _, want := range []string{
		"tenant-a/computeplane-md0: skipped: rendered by HelmRelease computeplane",
		"tenant-a/held: skipped: " + config.RollbackHoldAnnotation + " is \"" + config.RestoredForRollback + "\"",
		"tenant-a/legacy: skipped: pool is already legacy",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
}

func TestAllModeReportsEveryPoolAndFailsAfterTheLast(t *testing.T) {
	c := releaseClient(t,
		poolRelease("tenant-a", "broken", "KubernetesNodes", nil, nil),
		poolRelease("tenant-b", "fine", "KubernetesNodes", nil, nil),
	)
	var visited []string
	var out bytes.Buffer
	err := restoreAll(context.Background(), c, func(_ context.Context, hr *helmv2.HelmRelease) ([]byte, error) {
		visited = append(visited, hr.Name)
		if hr.Name == "broken" {
			return nil, errors.New("worker templates differ")
		}
		return []byte(`{"cluster":"k"}`), nil
	}, true, &out)
	if err == nil || err.Error() != "1 of 2 pools failed" {
		t.Fatalf("err = %v, want the failure count", err)
	}
	if !reflect.DeepEqual(visited, []string{"broken", "fine"}) {
		t.Fatalf("visited %v: a failed pool hid the next one", visited)
	}
	for _, want := range []string{"tenant-a/broken: failed: worker templates differ", "tenant-b/fine: restored\n{\"cluster\":\"k\"}"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
}

func TestAllModeTakesNoSinglePoolTarget(t *testing.T) {
	base := []string{"--kubeconfig=/nonexistent/kubeconfig", "--context=c", "--current-chart=/current", "--old-chart=/old", "--all"}
	for _, extra := range []string{"--namespace=tenant-a", "--release=pool"} {
		if err := run(append(base, extra)); err == nil || !strings.Contains(err.Error(), "--all takes no --namespace or --release") {
			t.Errorf("with %s: %v", extra, err)
		}
	}
	if err := run([]string{"--kubeconfig=/nonexistent/kubeconfig", "--context=c", "--current-chart=/current", "--all", "--repair"}); err == nil || !strings.Contains(err.Error(), "--repair proves one pool") {
		t.Errorf("--all --repair: %v", err)
	}
	if err := run(base[1:]); err == nil || !strings.Contains(err.Error(), "are required") {
		t.Errorf("--all without a kubeconfig: %v", err)
	}
}
