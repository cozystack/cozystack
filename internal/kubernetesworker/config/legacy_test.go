package config

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
)

// legacyPools are the pools without a class that the platform migration must
// move: the accepted classless cases of the resolution corpus and the shapes
// in testdata/legacy-pools.json. dir is this package's directory.
func legacyPools(t *testing.T, dir string) map[string]map[string]any {
	t.Helper()
	pools := map[string]map[string]any{}
	raw, err := os.ReadFile(dir + "/testdata/legacy-pools.json")
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(raw, &pools); err != nil {
		t.Fatal(err)
	}
	if raw, err = os.ReadFile(dir + "/testdata/resolution.json"); err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Name  string         `json:"name"`
		Class any            `json:"class"`
		Pool  map[string]any `json:"pool"`
		Error string         `json:"error"`
	}
	if err = json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	for _, tc := range cases {
		if tc.Class == nil && tc.Error == "" {
			pools["corpus: "+tc.Name] = tc.Pool
		}
	}
	return pools
}

// Moving a pool onto its legacy class resolves to exactly what the pool
// resolved to before, which is what keeps its rendered templates.
func TestALegacyClassResolvesLikeThePool(t *testing.T) {
	for name, pool := range legacyPools(t, ".") {
		t.Run(name, func(t *testing.T) {
			want, err := Resolve(nil, pool)
			if err != nil {
				t.Fatal(err)
			}
			className, spec, remove, err := LegacyClass(pool)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(className, LegacyClassPrefix) || len(className) != len(LegacyClassPrefix)+40 {
				t.Fatalf("class name %q", className)
			}
			moved := map[string]any{ClassField: className}
			for key, value := range pool {
				moved[key] = value
			}
			for _, field := range remove {
				object, member, nested := strings.Cut(field, ".")
				if !nested {
					delete(moved, object)
					continue
				}
				rest := map[string]any{}
				for k, v := range asMap(moved[object]) {
					if k != member {
						rest[k] = v
					}
				}
				moved[object] = rest
			}
			if left := OSSettings(moved); len(left) > 0 {
				t.Fatalf("OS settings left on the pool: %v", left)
			}
			got, err := Resolve(spec, moved)
			if err != nil {
				t.Fatalf("the pool on its class: %v", err)
			}
			// A golden image selected by the Talos settings is named by them
			// in the class, which the CRD requires; the effective version and
			// schematic below are what the chart renders.
			want.OSImage, got.OSImage = nil, nil
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("on the class %+v\nbefore %+v", got, want)
			}
		})
	}
}

func TestEqualConfigurationsShareALegacyClass(t *testing.T) {
	a, _, _, err := LegacyClass(map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	b, _, _, err := LegacyClass(map[string]any{"talos": map[string]any{"version": "v1.13.12"}, "maxReplicas": 4})
	if err != nil {
		t.Fatal(err)
	}
	if a != b {
		t.Fatalf("%s != %s", a, b)
	}
	if c, _, _, _ := LegacyClass(map[string]any{"kernelModules": []any{}}); c == a {
		t.Fatalf("an empty module list shares the class of an absent one: %s", c)
	}
}

func TestAPoolWithAClassHasNoLegacyClass(t *testing.T) {
	if name, spec, remove, err := LegacyClass(map[string]any{ClassField: "custom"}); name != "" || spec != nil || remove != nil || err != nil {
		t.Fatalf("got %q %v %v %v", name, spec, remove, err)
	}
}
