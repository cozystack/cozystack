// SPDX-License-Identifier: Apache-2.0

package rendertest

import (
	"encoding/json"
	"os"
	"testing"
)

const legacyRenderDir = "testdata/legacy-render/"

// A pool created before WorkerClass renders what the chart before WorkerClass
// rendered for it, and so does the same pool once it is moved onto the class
// it records. legacy-digests.json holds the earlier chart's digest of each
// case, taken once from that chart. A chart change meant to change these
// renders retakes them from the changed chart without a class, which the
// classed render must still match:
//
//	python3 -I testdata/legacy-render/render.py ../../../packages/apps/kubernetes-nodes testdata/legacy-render "$(mktemp -d)" legacy |
//		jq --sort-keys 'map_values(.legacy)' > testdata/legacy-render/legacy-digests.json
func TestPoolsRenderAsBeforeWorkerClass(t *testing.T) {
	raw := Corpus(t, legacyRenderDir+"render.py", "../../../packages/apps/kubernetes-nodes", legacyRenderDir, t.TempDir(), "legacy,classed")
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
}
