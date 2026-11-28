package main

import (
	"bytes"
	"context"
	"encoding/json"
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
	"github.com/cozystack/cozystack/internal/kubernetesworker/restore"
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
	if err == nil || err.Error() != "pool is already legacy" {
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
