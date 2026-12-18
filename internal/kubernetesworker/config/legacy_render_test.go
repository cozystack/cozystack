package config

import (
	"encoding/json"
	"os"
	"testing"

	workers "github.com/cozystack/cozystack/api/workers/v1alpha1"
	"github.com/cozystack/cozystack/internal/kubernetesworker/rendertest"
	"k8s.io/apimachinery/pkg/api/equality"
)

const legacyRenderDir = "testdata/legacy-render/"

// TestPoolsRenderAsBeforeWorkerClass renders each legacy case on its class in
// classes.json; this test pins those classes to what LegacyClass computes, so
// the render proof covers the migration and not a hand-written class.
// UPDATE_LEGACY_CLASSES=1 rewrites the file.
func TestLegacyRenderCasesCarryTheirMigrationClasses(t *testing.T) {
	raw, err := os.ReadFile(legacyRenderDir + "cases.json")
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
	type class struct {
		Name   string                  `json:"name"`
		Spec   workers.WorkerClassSpec `json:"spec"`
		Remove []string                `json:"remove"`
	}
	got := map[string]class{}
	for _, tc := range cases {
		pool := map[string]any{"cluster": "k", "version": "v1.35"}
		for k, v := range tc.Values {
			pool[k] = v
		}
		for _, k := range tc.Omit {
			delete(pool, k)
		}
		name, spec, remove, err := LegacyClass(pool)
		if err != nil {
			t.Fatalf("%s: %v", tc.Name, err)
		}
		got[tc.Name] = class{name, *spec, remove}
	}
	if os.Getenv("UPDATE_LEGACY_CLASSES") == "1" {
		out, _ := json.MarshalIndent(got, "", "  ")
		if err = os.WriteFile(legacyRenderDir+"classes.json", append(out, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	raw, err = os.ReadFile(legacyRenderDir + "classes.json")
	if err != nil {
		t.Fatal(err)
	}
	pinned := map[string]class{}
	if err = json.Unmarshal(raw, &pinned); err != nil {
		t.Fatal(err)
	}
	if !equality.Semantic.DeepEqual(got, pinned) {
		t.Fatalf("classes.json is not what LegacyClass computes; rerun with UPDATE_LEGACY_CLASSES=1")
	}
}

// A pool created before WorkerClass renders what the chart before WorkerClass
// rendered for it, and so does the same pool once the migration has moved it
// onto its class. legacy-digests.json holds the earlier chart's digest of each
// case, taken once from that chart. A chart change meant to change these
// renders retakes them from the changed chart without a class, which the
// classed render must still match:
//
//	python3 -I testdata/legacy-render/render.py ../../../packages/apps/kubernetes-nodes testdata/legacy-render "$(mktemp -d)" legacy |
//		jq --sort-keys 'map_values(.legacy)' > testdata/legacy-render/legacy-digests.json
func TestPoolsRenderAsBeforeWorkerClass(t *testing.T) {
	raw := rendertest.Corpus(t, legacyRenderDir+"render.py", "../../../packages/apps/kubernetes-nodes", legacyRenderDir, t.TempDir())
	var got map[string]map[string]string
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(legacyRenderDir + "legacy-digests.json")
	if err != nil {
		t.Fatal(err)
	}
	var want map[string]string
	if err = json.Unmarshal(data, &want); err != nil {
		t.Fatal(err)
	}
	if len(got) != len(want) {
		t.Fatalf("rendered %d cases, have digests for %d", len(got), len(want))
	}
	for name, digest := range want {
		for _, mode := range []string{"legacy", "classed"} {
			if got[name][mode] != digest {
				t.Errorf("%s (%s) renders differently from the chart before WorkerClass", name, mode)
			}
		}
	}
	if !t.Failed() {
		t.Logf("%d cases render as before WorkerClass, without a class and on their class", len(want))
	}
}
