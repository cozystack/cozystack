// SPDX-License-Identifier: Apache-2.0

package restore

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/yaml"
)

const chart = "../../../packages/apps/kubernetes-nodes"

// render renders a pool without a cluster and returns its documents by kind.
func render(t *testing.T, values map[string]any) map[string]*unstructured.Unstructured {
	t.Helper()
	if _, err := exec.LookPath("helm"); err != nil {
		if os.Getenv("GITHUB_ACTIONS") != "" {
			t.Fatalf("helm is required: %v", err)
		}
		t.Skip("helm is not installed")
	}
	raw, err := json.Marshal(values)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "values.json")
	if err = os.WriteFile(file, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("helm", "template", "kubernetes-nodes-k-md0", chart, "--namespace", "tenant-test", "--values", file)
	out, err := cmd.Output()
	if exit := (*exec.ExitError)(nil); errors.As(err, &exit) {
		t.Fatalf("helm template: %v\n%s", err, exit.Stderr)
	}
	if err != nil {
		t.Fatal(err)
	}
	docs := map[string]*unstructured.Unstructured{}
	decoder := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(out), 4096)
	for {
		obj := &unstructured.Unstructured{}
		if err := decoder.Decode(&obj.Object); errors.Is(err, io.EOF) {
			return docs
		} else if err != nil {
			t.Fatal(err)
		}
		// A hook's objects, the migration's ConfigMap among them, are not what
		// the pool runs.
		if len(obj.Object) > 0 && obj.GetAnnotations()["helm.sh/hook"] == "" && (obj.GetKind() != "Job" || strings.Contains(obj.GetName(), "-talos-reconcile-")) {
			docs[obj.GetKind()] = obj
		}
	}
}

// liveBootstrap is the TalosConfigTemplate the reconcile Job of a render
// applies, with the run-time values the Job's shell substitutes.
func liveBootstrap(t *testing.T, job *unstructured.Unstructured) *unstructured.Unstructured {
	t.Helper()
	containers, _, _ := unstructured.NestedSlice(job.Object, "spec", "template", "spec", "containers")
	script := containers[0].(map[string]any)["command"].([]any)[2].(string)
	start := strings.Index(script, "TCT_MANIFEST=\"$(cat <<EOF\n")
	end := strings.Index(script[start:], "\nEOF\n")
	if start < 0 || end < 0 {
		t.Fatal("the reconcile Job applies no TalosConfigTemplate")
	}
	body := script[start+len("TCT_MANIFEST=\"$(cat <<EOF\n") : start+end]
	var out strings.Builder
	for i := 0; i < len(body); i++ {
		switch {
		case body[i] == '\\' && i+1 < len(body) && strings.ContainsRune("$`\\", rune(body[i+1])):
			out.WriteByte(body[i+1])
			i++
		case strings.HasPrefix(body[i:], "${"):
			close := strings.IndexByte(body[i:], '}')
			out.WriteString("runtime-")
			out.WriteString(strings.ToLower(body[i+2 : i+close]))
			i += close
		default:
			out.WriteByte(body[i])
		}
	}
	obj := &unstructured.Unstructured{}
	if err := yaml.Unmarshal([]byte(out.String()), &obj.Object); err != nil {
		t.Fatal(err)
	}
	return obj
}

func references(t *testing.T, docs map[string]*unstructured.Unstructured) [2]string {
	t.Helper()
	bootstrap, _, _ := unstructured.NestedString(docs["MachineDeployment"].Object, "spec", "template", "spec", "bootstrap", "configRef", "name")
	machine, _, _ := unstructured.NestedString(docs["MachineDeployment"].Object, "spec", "template", "spec", "infrastructureRef", "name")
	return [2]string{bootstrap, machine}
}

// The settings read back from what a pool without a class renders render the
// same templates again, for every shape of the legacy render corpus that
// renders without a cluster. The tool proves the same against the earlier
// chart before it writes; this holds the reading itself.
func TestSettingsFromLiveTemplatesRenderTheSameTemplates(t *testing.T) {
	raw, err := os.ReadFile("../rendertest/testdata/legacy-render/cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Name   string         `json:"name"`
		Values map[string]any `json:"values"`
		Omit   []string       `json:"omit"`
	}
	if err = json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	ran := 0
	for _, tc := range cases {
		if strings.Contains(tc.Name, "builtin") || strings.Contains(tc.Name, "VPC") {
			continue // these look the cluster up
		}
		ran++
		t.Run(tc.Name, func(t *testing.T) {
			values := map[string]any{"cluster": "k", "version": "v1.35", "instanceType": "", "resources": map[string]any{"cpu": "2", "memory": "4Gi"}, "_cluster": map[string]any{"cluster-domain": "cozy.local"}}
			maps.Copy(values, tc.Values)
			for _, k := range tc.Omit {
				delete(values, k)
			}
			docs := render(t, values)
			live := Live{Bootstrap: liveBootstrap(t, docs["Job"])}
			for _, kind := range []string{"KubevirtMachineTemplate", "ProxmoxMachineTemplate"} {
				if docs[kind] != nil {
					live.MachineTemplate = docs[kind]
				}
			}
			if ca := docs["ConfigMap"]; ca != nil {
				live.FactoryCA, _, _ = unstructured.NestedString(ca.Object, "data", "ca.pem")
			}
			settings, err := FromLive(live, "https://factory.talos.dev")
			if err != nil {
				t.Fatal(err)
			}
			inline := map[string]any{}
			for k, v := range values {
				if k != "talos" && k != "osImage" && k != "kernelModules" {
					inline[k] = v
				}
			}
			if proxmox, ok := inline["proxmox"].(map[string]any); ok {
				inline["proxmox"] = MergeValues(proxmox, nil)
				delete(inline["proxmox"].(map[string]any), "templateTags")
			}
			want := references(t, docs)
			for _, modules := range []bool{false, true} {
				if got := references(t, render(t, Values(inline, settings, modules))); got == want {
					return
				}
			}
			t.Fatalf("the settings read back render other templates than %v", want)
		})
	}
	if ran == 0 {
		t.Fatal("no case ran")
	}
}

func TestSettingsComeFromTheBuiltinDiskAndTheTemplateTags(t *testing.T) {
	bootstrap := &unstructured.Unstructured{Object: map[string]any{"kind": "TalosConfigTemplate", "spec": map[string]any{"template": map[string]any{"spec": map[string]any{
		"data": "machine:\n  install:\n    image: \"[2001:db8::1]:5000/installer/abc:v1.13.12\"\n",
	}}}}}
	builtin := &unstructured.Unstructured{Object: map[string]any{"kind": "KubevirtMachineTemplate", "spec": map[string]any{"template": map[string]any{"spec": map[string]any{
		"virtualMachineTemplate": map[string]any{"spec": map[string]any{"dataVolumeTemplates": []any{
			map[string]any{"spec": map[string]any{"source": map[string]any{"pvc": map[string]any{"namespace": "cozy-public", "name": "talos-worker-golden1-v1.13.6"}}}},
		}}},
	}}}}}
	settings, err := FromLive(Live{Bootstrap: bootstrap, MachineTemplate: builtin}, "https://factory.talos.dev")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"builtin": map[string]any{"schematicID": "golden1", "version": "v1.13.6"}}
	if !reflect.DeepEqual(settings.OSImage, want) || settings.Talos["installerRepository"] != "[2001:db8::1]:5000/installer" || settings.Talos["imageFactoryURL"] != "https://factory.talos.dev" {
		t.Fatalf("settings: %+v", settings)
	}
	proxmox := &unstructured.Unstructured{Object: map[string]any{"kind": "ProxmoxMachineTemplate", "spec": map[string]any{"template": map[string]any{"spec": map[string]any{
		"templateSelector": map[string]any{"matchTags": []any{"cozystack", "talos-v1.13.12"}},
	}}}}}
	settings, err = FromLive(Live{Bootstrap: bootstrap, MachineTemplate: proxmox}, "https://factory.talos.dev")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(settings.TemplateTags, []any{"cozystack", "talos-v1.13.12"}) {
		t.Fatalf("template tags: %v", settings.TemplateTags)
	}
}
