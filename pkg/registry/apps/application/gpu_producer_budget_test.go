package application

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	cozyv1alpha1 "github.com/cozystack/cozystack/api/v1alpha1"
	helmmodel "github.com/cozystack/cozystack/internal/gpu/model"
	appsv1alpha1 "github.com/cozystack/cozystack/pkg/apis/apps/v1alpha1"
	apiextv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/endpoints/request"
	"sigs.k8s.io/yaml"
)

func renderCurrentGPUEntries(t *testing.T, raw string) ([]helmmodel.ClassEntry, error) {
	t.Helper()
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm is required for the render integration test")
	}
	_, file, _, _ := runtime.Caller(0)
	root := filepath.Clean(filepath.Join(filepath.Dir(file), "../../../.."))
	helper, err := os.ReadFile(filepath.Join(root, "packages/library/cozy-lib/templates/_gpu.tpl"))
	if err != nil {
		t.Fatal(err)
	}
	defaults, err := os.ReadFile(filepath.Join(root, "packages/apps/vm-instance/values.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	schema, err := os.ReadFile(filepath.Join(root, "packages/apps/vm-instance/values.schema.json"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "templates"), 0o700); err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{
		"Chart.yaml":            []byte("apiVersion: v2\nname: gpu-producer\nversion: 0.1.0\n"),
		"values.yaml":           defaults,
		"values.schema.json":    schema,
		"templates/_gpu.tpl":    helper,
		"templates/result.yaml": []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: gpu-producer\ndata:\n  entries: {{ include \"cozy-lib.gpu.entries\" (list .Values.gpus (dict \"gpu-vm-enabled\" \"true\")) | quote }}\n"),
		"input.json":            []byte(raw),
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	output, err := exec.Command("helm", "template", "gpu-producer", dir, "--values", filepath.Join(dir, "input.json")).CombinedOutput()
	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) {
		t.Fatalf("run helm: %v", err)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %s", err, output)
	}
	var result struct {
		Data map[string]string `json:"data"`
	}
	if err := yaml.Unmarshal(output, &result); err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Classes []helmmodel.ClassEntry `json:"classes"`
	}
	if err := json.Unmarshal([]byte(result.Data["entries"]), &decoded); err != nil {
		t.Fatal(err)
	}
	return decoded.Classes, nil
}

func TestCurrentGPUProducerCountContract(t *testing.T) {
	for _, tc := range []struct {
		name, raw string
		count     int32
		invalid   bool
	}{
		{"omitted", `{"gpus":[{"className":"h100"}]}`, 1, false},
		{"null rejected by current schema", `{"gpus":[{"className":"h100","count":null}]}`, 0, true},
		{"explicit zero", `{"gpus":[{"className":"h100","count":0}]}`, 0, true},
		{"integer valued decimal", `{"gpus":[{"className":"h100","count":2.0}]}`, 2, false},
		{"max VMI", `{"gpus":[{"className":"h100","count":1024}]}`, 1024, false},
		{"above VMI", `{"gpus":[{"className":"h100","count":1025}]}`, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entries, err := renderCurrentGPUEntries(t, tc.raw)
			if tc.invalid {
				if err == nil {
					t.Fatal("producer accepted invalid count")
				}
				return
			}
			if err != nil || len(entries) != 1 || entries[0].Count != tc.count {
				t.Fatalf("entries=%v err=%v", entries, err)
			}
		})
	}
}

func TestGPUDecodedProducerAndAdmissionShareEntryDomain(t *testing.T) {
	for _, tc := range []struct {
		name, entries string
		count         int64
	}{
		{name: "omitted", entries: `[{"className":"h100"}]`, count: 1},
		{name: "empty name beside the class", entries: `[{"className":"h100","name":""}]`, count: 1},
		{name: "null", entries: `[{"className":"h100","count":null}]`},
		{name: "zero", entries: `[{"className":"h100","count":0}]`},
		{name: "negative", entries: `[{"className":"h100","count":-1}]`},
		{name: "fraction", entries: `[{"className":"h100","count":1.5}]`},
		{name: "whole decimal", entries: `[{"className":"h100","count":2.0}]`, count: 2},
		{name: "whole exponent", entries: `[{"className":"h100","count":2e0}]`, count: 2},
		{name: "overflow", entries: `[{"className":"h100","count":2147483648}]`},
		{name: "last count valid", entries: `[{"className":"h100","count":null,"count":1}]`, count: 1},
		{name: "last count null", entries: `[{"className":"h100","count":1,"count":null}]`},
		{name: "last class valid", entries: `[{"className":null,"className":"h100"}]`, count: 1},
		{name: "last class null", entries: `[{"className":"h100","className":null}]`},
		{name: "alias cannot mask null", entries: `[{"className":"h100","count":null,"Count":1}]`},
		{name: "alias before null cannot supply count", entries: `[{"className":"h100","Count":1,"count":null}]`},
		{name: "unknown app count alias defaults then canonicalizes", entries: `[{"className":"h100","COUNT":2}]`, count: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := []byte(`{"maxReplicas":1,"gpus":` + tc.entries + `}`)
			var decoded any
			if err := json.Unmarshal(raw, &decoded); err != nil {
				t.Fatal(err)
			}
			producerRaw, err := json.Marshal(decoded)
			if err != nil {
				t.Fatal(err)
			}
			entries, producerErr := renderCurrentGPUEntries(t, string(producerRaw))
			if (producerErr != nil) != (tc.count == 0) {
				t.Fatalf("producer entries=%v err=%v, want count %d", entries, producerErr, tc.count)
			}
			for _, kind := range []string{vmInstanceKind, kubernetesNodesKind} {
				demand, demandErr := gpuDemand(kind, raw)
				if (demandErr != nil) != (tc.count == 0) {
					t.Fatalf("%s demand=%v err=%v, want count %d", kind, demand, demandErr, tc.count)
				}
				if demandErr == nil {
					q := demand["gpuclass.cozystack.io/devices"]
					if q != tc.count {
						t.Fatalf("%s demand=%d, want %d", kind, q, tc.count)
					}
				}
			}
			if tc.count == 0 {
				return
			}
			annotation, err := json.Marshal(entries)
			if err != nil {
				t.Fatal(err)
			}
			parsed, err := helmmodel.ParseClassEntries(string(annotation))
			if err != nil || len(parsed) != 1 || int64(parsed[0].Count) != tc.count || parsed[0].ClassName != "h100" {
				t.Fatalf("canonical annotation=%s parsed=%v err=%v", annotation, parsed, err)
			}
		})
	}
}

func TestCurrentProducerToGPUAdmissionRefusesExcess(t *testing.T) {
	raw := `{"gpus":[{"className":"h100","count":2}],"maxReplicas":1}`
	if _, err := renderCurrentGPUEntries(t, raw); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"VMInstance", "KubernetesNodes"} {
		t.Run(kind, func(t *testing.T) {
			root := tenantHelmRelease(t, "root", "tenant-root", map[string]string{"gpuclass.cozystack.io/devices": "1"})
			writes := 0
			r := gpuProducerREST(t, kind, &writes, root)
			class := &cozyv1alpha1.GPUClass{ObjectMeta: metav1.ObjectMeta{Name: "h100"}, Spec: cozyv1alpha1.GPUClassSpec{Mode: cozyv1alpha1.GPUModePassthrough}}
			if err := r.w.Create(context.Background(), class); err != nil {
				t.Fatal(err)
			}
			writes = 0
			app := &appsv1alpha1.Application{TypeMeta: metav1.TypeMeta{APIVersion: "apps.cozystack.io/v1alpha1", Kind: kind}, ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "tenant-root"}, Spec: &apiextv1.JSON{Raw: []byte(raw)}}
			_, err := r.Create(request.WithNamespace(context.Background(), "tenant-root"), app, nil, &metav1.CreateOptions{})
			if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "requested 2 exceeds the remaining 1 of GPU budget \"gpuclass.cozystack.io/devices\" of the tenant owning namespace tenant-root (it allows 1, 0 allocated to other sub-tenants, 0 in use by its VMs and worker pools)") || writes != 0 {
				t.Fatalf("err=%v writes=%d; wanted proven GPU denial before backend write", err, writes)
			}
		})
	}
}

func TestGPUDemandUsesActualPresenceAndExactMultiplication(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want string
	}{
		{`{"gpus":[{"className":"h100"}]}`, "10"},
		{`{"gpus":[{"className":"h100"}],"maxReplicas":0}`, "0"},
		{`{"gpus":[{"className":"h100","count":2.0}],"maxReplicas":3}`, "6"},
	} {
		got, err := gpuDemand("KubernetesNodes", []byte(tc.raw))
		q := got["gpuclass.cozystack.io/devices"]
		if err != nil || fmt.Sprint(q) != tc.want {
			t.Fatalf("%s: %d %v", tc.raw, q, err)
		}
	}
	raw := fmt.Sprintf(`{"gpus":[{"className":"h100","count":1024}],"maxReplicas":%d}`, int64(math.MaxInt64))
	got, err := gpuDemand("KubernetesNodes", []byte(raw))
	q := got["gpuclass.cozystack.io/devices"]
	if err != nil || q != maxGPUCounted {
		t.Fatalf("product of replicas and counts past the cap=%d want=%d err=%v", q, maxGPUCounted, err)
	}
	for _, raw := range []string{`{"gpus":[{"className":"h100","count":0}]}`, `{"gpus":[{"className":"h100","count":1025}]}`, `{"gpus":[{"className":"h100","count":1024},{"className":"h100"}]}`} {
		if _, err := gpuDemand("VMInstance", []byte(raw)); err == nil {
			t.Fatalf("accepted invalid producer count %s", raw)
		}
	}
}
