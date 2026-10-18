package restore

import (
	"encoding/json"
	workers "github.com/cozystack/cozystack/api/workers/v1alpha1"
	"github.com/cozystack/cozystack/internal/kubernetesworker/config"
	"reflect"
	"strings"
	"testing"
)

func talosClass() *workers.WorkerClassSpec {
	return &workers.WorkerClassSpec{Bootstrap: workers.BootstrapTalos, Talos: &workers.TalosSettings{
		Version: "v1.13.7", SchematicID: "ce4c980550dd2ab1b17bbf2b08801c7eb59418eafe8f279833297925d67c7515",
		ImageFactoryURL: "https://factory.example.com", InstallerRepository: "registry.example.com/installer",
	}}
}

func TestMaterializesTheClassAndRemovesOnlyClassification(t *testing.T) {
	version := "v1.13.7"
	class := talosClass()
	class.KernelModules = &[]workers.KernelModule{}
	old := map[string]any{"cluster": "k", "workerClassName": "custom", "maxReplicas": 3, "labels": map[string]any{"example.com/team": "storage"}}
	got, err := Prepare(class, old)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got["workerClassName"]; ok {
		t.Fatal("classification survived restoration")
	}
	if old["workerClassName"] != "custom" {
		t.Fatal("input mutated")
	}
	talos := got["talos"].(map[string]any)
	if talos["version"] != version || talos["installerRepository"] != "registry.example.com/installer" || got["maxReplicas"] != float64(3) {
		t.Fatalf("restored=%v", got)
	}
	raw, _ := json.Marshal(got["kernelModules"])
	if string(raw) != "[]" {
		t.Fatalf("module opt-out lost: %s", raw)
	}
}

func TestRefusesAPoolThatIsAlreadyLegacy(t *testing.T) {
	for _, tc := range []struct {
		class  *workers.WorkerClassSpec
		values map[string]any
	}{
		{nil, map[string]any{"cluster": "k"}},
		{talosClass(), map[string]any{"cluster": "k"}},
	} {
		if _, err := Prepare(tc.class, tc.values); err == nil {
			t.Fatal("unsafe restoration accepted")
		}
	}
}

// A release without WorkerClass renders Talos only, so a Kairos pool has no
// classless form to go back to.
func TestRefusesAKairosPool(t *testing.T) {
	class := &workers.WorkerClassSpec{Bootstrap: workers.BootstrapKairos, Image: &workers.WorkerImage{KubernetesVersion: "v1.35.2", Reference: "registry.example.com/kairos/worker@sha256:1111111111111111111111111111111111111111111111111111111111111111"}}
	if _, err := Prepare(class, map[string]any{"cluster": "k", "workerClassName": "acme-kairos", "version": "v1.35"}); err == nil || !strings.Contains(err.Error(), "Kairos") {
		t.Fatalf("err = %v", err)
	}
}

func TestRenderProofIsNotVacuousAndDetectsRollout(t *testing.T) {
	rendered := []byte("apiVersion: cluster.x-k8s.io/v1beta1\nkind: MachineDeployment\nmetadata:\n  name: pool\nspec:\n  template:\n    spec:\n      bootstrap:\n        configRef: {name: config-a}\n---\napiVersion: infrastructure.cluster.x-k8s.io/v1alpha1\nkind: KubevirtMachineTemplate\nmetadata:\n  name: vm-a\nspec:\n  template: {memory: 4Gi}\n")
	if err := VerifyRendered(rendered, rendered); err != nil {
		t.Fatal(err)
	}
	changed := []byte(strings.ReplaceAll(string(rendered), "config-a", "config-b"))
	if err := VerifyRendered(rendered, changed); err == nil {
		t.Fatal("changed bootstrap passed proof")
	}
	if err := VerifyRendered(nil, nil); err == nil {
		t.Fatal("empty render passed proof")
	}
}

func TestRenderProofComparesMachineDeploymentAnnotationsButTheClass(t *testing.T) {
	md := func(annotations string) []byte {
		return []byte("apiVersion: cluster.x-k8s.io/v1beta1\nkind: MachineDeployment\nmetadata:\n  name: pool\n  annotations:\n" + annotations + "spec: {replicas: 1}\n---\napiVersion: infrastructure.cluster.x-k8s.io/v1alpha1\nkind: KubevirtMachineTemplate\nmetadata:\n  name: vm-a\nspec: {}\n")
	}
	current := md("    cluster.x-k8s.io/cluster-api-autoscaler-node-group-max-size: \"3\"\n    workerclasses.cozystack.io/class: talos\n    workerclasses.cozystack.io/renderer: class-aware\n")
	if err := VerifyRendered(current, md("    cluster.x-k8s.io/cluster-api-autoscaler-node-group-max-size: \"3\"\n")); err != nil {
		t.Fatalf("the class annotation alone failed the proof: %v", err)
	}
	if err := VerifyRendered(md("    workerclasses.cozystack.io/class: talos\n"), []byte(strings.Replace(string(md("")), "  annotations:\n", "", 1))); err != nil {
		t.Fatalf("a legacy render without annotations failed the proof: %v", err)
	}
	if err := VerifyRendered(current, md("    cluster.x-k8s.io/cluster-api-autoscaler-node-group-max-size: \"5\"\n")); err == nil {
		t.Fatal("a changed autoscaler bound passed the proof")
	}
}

func TestKeepsAutomaticModulesWhenTheClassListsNone(t *testing.T) {
	class := talosClass()
	for _, pool := range []map[string]any{
		{"cluster": "k", "workerClassName": "custom"},
		{"cluster": "k", "workerClassName": "custom", "gpus": []any{map[string]any{"name": "nvidia.com/GH200"}}},
	} {
		got, err := Prepare(class, pool)
		if err != nil {
			t.Fatal(err)
		}
		if modules, ok := got["kernelModules"]; ok {
			t.Fatalf("automatic module selection frozen as %v", modules)
		}
	}
	class.KernelModules = &[]workers.KernelModule{}
	got, err := Prepare(class, map[string]any{"cluster": "k", "workerClassName": "custom", "gpus": []any{map[string]any{"name": "nvidia.com/GH200"}}})
	if err != nil {
		t.Fatal(err)
	}
	if raw, _ := json.Marshal(got["kernelModules"]); string(raw) != "[]" {
		t.Fatalf("class opt-out lost: %s", raw)
	}
}

// Of proxmox only the class's template tags become inline: the rest may come
// from valuesFrom and must stay inherited after the rollback.
func TestLegacyValuesFreezeOnlyClassInputs(t *testing.T) {
	inline := map[string]any{"workerClassName": "custom", "substrate": "proxmox", "proxmox": map[string]any{"dnsServers": []any{"192.0.2.53"}}}
	prepared := map[string]any{
		"talos":   map[string]any{"version": "v1.13.6"},
		"osImage": map[string]any{},
		"proxmox": map[string]any{"network": map[string]any{"bridge": "vmbr0"}, "dnsServers": []any{"192.0.2.53"}, "templateTags": []string{"template"}},
	}
	got := Legacy(inline, prepared)
	want := map[string]any{
		"substrate": "proxmox",
		"talos":     map[string]any{"version": "v1.13.6"},
		"osImage":   map[string]any{},
		"proxmox":   map[string]any{"dnsServers": []any{"192.0.2.53"}, "templateTags": []string{"template"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("legacy values = %v, want %v", got, want)
	}
	if _, tagged := inline["proxmox"].(map[string]any)["templateTags"]; tagged || inline["workerClassName"] != "custom" {
		t.Fatalf("inline values were modified: %v", inline)
	}
	if got := Legacy(map[string]any{"workerClassName": "custom"}, prepared); !reflect.DeepEqual(got["proxmox"], map[string]any{"templateTags": []string{"template"}}) {
		t.Fatalf("proxmox without inline values = %v", got["proxmox"])
	}
}

// Proxmox does not consume the CA, but both chart generations render its
// ConfigMap. Restoration must preserve it for the resource proof to agree.
func TestProxmoxRestorationKeepsTheImportCA(t *testing.T) {
	ca := "-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----"
	class := talosClass()
	class.Talos.ImageFactoryCA = ca
	class.Substrates = &workers.Substrates{Proxmox: &workers.ProxmoxSource{TemplateTags: []string{"talos-worker"}}}
	pool := map[string]any{"workerClassName": "custom", "substrate": "proxmox"}
	got, err := Prepare(class, pool)
	if err != nil {
		t.Fatal(err)
	}
	if got["talos"].(map[string]any)["imageFactoryCA"] != ca {
		t.Fatalf("a Proxmox restoration lost the import CA: %v", got["talos"])
	}
}

func TestProxmoxRestorationNormalizesOnlyURLsTheOldChartRejects(t *testing.T) {
	defaults, err := config.Resolve(nil, map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	for _, url := range []string{"", "ftp://unused.example.com", "https://unused.example.com"} {
		for _, ca := range []string{"", "-----BEGIN CERTIFICATE-----\nTUlJQg==\n-----END CERTIFICATE-----"} {
			class := talosClass()
			class.Talos.ImageFactoryURL, class.Talos.ImageFactoryCA = url, ca
			class.Substrates = &workers.Substrates{Proxmox: &workers.ProxmoxSource{TemplateTags: []string{"talos-worker"}}}
			got, err := Prepare(class, map[string]any{"workerClassName": "custom", "substrate": "proxmox"})
			if err != nil {
				t.Fatal(err)
			}
			want := url
			if url == "" || strings.HasPrefix(url, "ftp:") {
				want = defaults.FactoryURL
			}
			talos := got["talos"].(map[string]any)
			if talos["imageFactoryURL"] != want || talos["imageFactoryCA"] != ca {
				t.Fatalf("url=%q, ca=%q: got %+v", url, ca, talos)
			}
			if class.Talos.ImageFactoryURL != url {
				t.Fatal("restoration modified the class")
			}
		}
	}
}

// The pre-class chart renders no label or taint hints for the autoscaler; the
// labels and taints themselves are part of the compared MachineDeployment spec
// and bootstrap template.
func TestRenderProofSkipsAutoscalerLabelAndTaintHints(t *testing.T) {
	md := func(annotations string) []byte {
		return []byte("apiVersion: cluster.x-k8s.io/v1beta1\nkind: MachineDeployment\nmetadata:\n  name: pool\n  annotations:\n    capacity.cluster-autoscaler.kubernetes.io/memory: 3Gi\n" + annotations + "spec: {replicas: 1}\n---\napiVersion: infrastructure.cluster.x-k8s.io/v1alpha1\nkind: KubevirtMachineTemplate\nmetadata:\n  name: vm-a\nspec: {}\n")
	}
	current := md("    capacity.cluster-autoscaler.kubernetes.io/labels: node-role.kubernetes.io/ingress-nginx=\n    capacity.cluster-autoscaler.kubernetes.io/taints: dedicated=gpu:NoSchedule\n")
	if err := VerifyRendered(current, md("")); err != nil {
		t.Fatalf("label and taint hints failed the proof: %v", err)
	}
	if err := VerifyRendered(current, []byte(strings.Replace(string(md("")), "3Gi", "4Gi", 1))); err == nil {
		t.Fatal("a changed memory capacity passed the proof")
	}
}

// The GPU hints for scale from zero are new with the class-era chart as well;
// the GPUs themselves are part of the compared machine template.
func TestRenderProofSkipsAutoscalerGPUHints(t *testing.T) {
	md := func(annotations string) []byte {
		return []byte("apiVersion: cluster.x-k8s.io/v1beta1\nkind: MachineDeployment\nmetadata:\n  name: pool\n  annotations:\n    capacity.cluster-autoscaler.kubernetes.io/memory: 3Gi\n" + annotations + "spec: {replicas: 1}\n---\napiVersion: infrastructure.cluster.x-k8s.io/v1alpha1\nkind: KubevirtMachineTemplate\nmetadata:\n  name: vm-a\nspec: {}\n")
	}
	current := md("    capacity.cluster-autoscaler.kubernetes.io/gpu-type: nvidia.com/gpu\n    capacity.cluster-autoscaler.kubernetes.io/gpu-count: \"1\"\n")
	if err := VerifyRendered(current, md("")); err != nil {
		t.Fatalf("GPU hints failed the proof: %v", err)
	}
}
