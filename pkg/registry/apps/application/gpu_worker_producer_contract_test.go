package application

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/yaml"
)

func currentWorkerGroup(t *testing.T, raw string) map[string]json.RawMessage {
	t.Helper()
	_, source, _, _ := runtime.Caller(0)
	root := filepath.Clean(filepath.Join(filepath.Dir(source), "../../../.."))
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "templates"), 0o700); err != nil {
		t.Fatal(err)
	}
	helper, err := os.ReadFile(filepath.Join(root, "packages/apps/kubernetes-nodes/templates/_helpers.tpl"))
	if err != nil {
		t.Fatal(err)
	}
	defaults, err := os.ReadFile(filepath.Join(root, "packages/apps/kubernetes-nodes/values.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{
		"Chart.yaml":             []byte("apiVersion: v2\nname: worker-producer\nversion: 0.1.0\n"),
		"values.yaml":            defaults,
		"templates/_helpers.tpl": helper,
		"templates/result.yaml":  []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: worker-producer\ndata:\n  group: {{ include \"kubernetes-nodes.group\" . | quote }}\n"),
		"input.json":             []byte(raw),
	} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	output, err := exec.Command("helm", "template", "worker-producer", dir, "--values", filepath.Join(dir, "input.json")).CombinedOutput()
	if err != nil {
		t.Fatalf("render current worker group: %v: %s", err, output)
	}
	var rendered struct {
		Data map[string]string `json:"data"`
	}
	if err := yaml.Unmarshal(output, &rendered); err != nil {
		t.Fatal(err)
	}
	var group map[string]json.RawMessage
	if err := yaml.Unmarshal([]byte(rendered.Data["group"]), &group); err != nil {
		t.Fatal(err)
	}
	return group
}

func TestGPUWorkerReplicaPresenceMatchesCurrentProducer(t *testing.T) {
	for _, tc := range []struct {
		name, raw, producer, demand string
		invalid                     bool
	}{
		{name: "omitted default", raw: `{"gpus":[{"className":"a"}]}`, producer: "10", demand: "10"},
		{name: "explicit zero", raw: `{"gpus":[{"className":"a"}],"maxReplicas":0}`, producer: "0", demand: "0"},
		{name: "null suppresses the replica default", raw: `{"gpus":[{"className":"a"}],"maxReplicas":null}`, producer: "null", invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			group := currentWorkerGroup(t, tc.raw)
			if got := string(group["maxReplicas"]); got != tc.producer {
				t.Fatalf("current producer maxReplicas=%s want=%s", got, tc.producer)
			}
			demand, err := gpuDemand(kubernetesNodesKind, []byte(tc.raw))
			if tc.invalid {
				if err == nil {
					t.Fatal("invented a valid reservation from a null replica coordinate")
				}
				return
			}
			q := demand["gpuclass.cozystack.io/devices"]
			if err != nil || q.Cmp(resource.MustParse(tc.demand)) != 0 {
				t.Fatalf("demand=%s want=%s err=%v", q.String(), tc.demand, err)
			}
		})
	}
}
