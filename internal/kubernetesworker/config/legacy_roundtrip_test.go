package config

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// The pre-class chart renders mirrors verbatim, including nested nulls and
// key spelling. A typed class must carry the same tree, not a normalized one.
func TestLegacyClassRequiresLosslessTalosSettings(t *testing.T) {
	mirror := func(v any) map[string]any { return map[string]any{"registryMirrors": map[string]any{"docker.io": v}} }
	for _, tc := range []struct {
		name  string
		talos map[string]any
		path  string
	}{
		{"absent", nil, ""},
		{"null mirrors", map[string]any{"registryMirrors": nil}, ""},
		{"empty mirrors", map[string]any{"registryMirrors": map[string]any{}}, ""},
		{"empty sysctls", map[string]any{"sysctls": map[string]any{}}, ""},
		{"null sysctls", map[string]any{"sysctls": nil}, ""},
		{"empty mirror", mirror(map[string]any{}), ""},
		{"ordinary mirror", mirror(map[string]any{"endpoints": []any{"https://mirror.example.com"}}), ""},
		{"empty endpoints", mirror(map[string]any{"endpoints": []any{}}), ""},
		{"false flags", mirror(map[string]any{"skipFallback": false, "overridePath": false}), ""},
		{"true flags", mirror(map[string]any{"skipFallback": true, "overridePath": true}), ""},
		{"null mirror", mirror(nil), "talos.registryMirrors.docker.io"},
		{"null endpoints", mirror(map[string]any{"endpoints": nil}), "talos.registryMirrors.docker.io.endpoints"},
		{"null endpoint element", mirror(map[string]any{"endpoints": []any{nil}}), "talos.registryMirrors.docker.io.endpoints[0]"},
		{"null skipFallback", mirror(map[string]any{"skipFallback": nil}), "talos.registryMirrors.docker.io.skipFallback"},
		{"null overridePath", mirror(map[string]any{"overridePath": nil}), "talos.registryMirrors.docker.io.overridePath"},
		{"case endpoints", mirror(map[string]any{"Endpoints": []any{"https://mirror.example.com"}}), "talos.registryMirrors.docker.io.Endpoints"},
		{"case flag", mirror(map[string]any{"SkipFallback": true}), "talos.registryMirrors.docker.io.SkipFallback"},
		{"case sysctls", map[string]any{"Sysctls": map[string]any{"a.b": "private-value"}}, "talos.Sysctls"},
		{"both spellings", mirror(map[string]any{"Endpoints": []any{"https://other.example.com"}, "endpoints": []any{"https://mirror.example.com"}}), "talos.registryMirrors.docker.io.Endpoints"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, _, err := LegacyClass(map[string]any{"talos": tc.talos})
			if tc.path == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.path) {
				t.Fatalf("err %v, want path %s", err, tc.path)
			}
			if strings.Contains(err.Error(), "private-value") || strings.Contains(err.Error(), "https://") {
				t.Fatalf("error contains a setting value: %s", err)
			}
		})
	}
}

func TestLegacyRoundTripCorpus(t *testing.T) {
	raw, err := os.ReadFile("testdata/legacy-roundtrip.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Name   string         `json:"name"`
		Values map[string]any `json:"values"`
		Accept bool           `json:"accept"`
	}
	if err = json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	for _, tc := range cases {
		t.Run(tc.Name, func(t *testing.T) {
			_, _, _, err := LegacyClass(tc.Values)
			if (err == nil) != tc.Accept {
				t.Fatalf("accept %v, err %v", tc.Accept, err)
			}
		})
	}
}
