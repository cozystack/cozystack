package config

import (
	"fmt"
	"os"
	"regexp"
	"strconv"
	"testing"

	"sigs.k8s.io/yaml"
)

// The CRD limits on the platform Talos settings live in the generated CRD;
// the controller and the worker-classes chart each refuse past them, so a
// value the API server would refuse never reaches the class create.
func TestThePlatformLimitsAreTheCRDLimits(t *testing.T) {
	raw, err := os.ReadFile("../../../packages/system/kubernetes-worker-classes-crds/definitions/cozystack.io_workerclasses.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var crd struct {
		Spec struct {
			Versions []struct {
				Schema struct {
					OpenAPIV3Schema struct {
						Properties map[string]struct {
							Properties map[string]struct {
								Properties map[string]struct {
									MaxProperties        *int `json:"maxProperties"`
									AdditionalProperties struct {
										Properties map[string]struct {
											MaxItems *int `json:"maxItems"`
										} `json:"properties"`
									} `json:"additionalProperties"`
								} `json:"properties"`
							} `json:"properties"`
						} `json:"properties"`
					} `json:"openAPIV3Schema"`
				} `json:"schema"`
			} `json:"versions"`
		} `json:"spec"`
	}
	if err = yaml.Unmarshal(raw, &crd); err != nil || len(crd.Spec.Versions) != 1 {
		t.Fatalf("reading the CRD: %v", err)
	}
	talos := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"].Properties["talos"].Properties
	mirrors, sysctls := talos["registryMirrors"], talos["sysctls"]
	endpoints := mirrors.AdditionalProperties.Properties["endpoints"].MaxItems
	if mirrors.MaxProperties == nil || sysctls.MaxProperties == nil || endpoints == nil {
		t.Fatal("the CRD no longer limits registryMirrors, sysctls or endpoints; update this test and the checks it holds")
	}
	helper, err := os.ReadFile("../../../packages/system/kubernetes-worker-classes/templates/_helpers.tpl")
	if err != nil {
		t.Fatal(err)
	}
	for _, limit := range []struct {
		name            string
		crd, controller int
		chart           string
	}{
		{"registryMirrors", *mirrors.MaxProperties, maxRegistryMirrors, `gt \(len \$mirrors\) ([0-9]+)`},
		{"endpoints", *endpoints, maxMirrorEndpoints, `gt \(len \$value\) ([0-9]+)`},
		{"sysctls", *sysctls.MaxProperties, maxSysctls, `gt \(len \$sysctls\) ([0-9]+)`},
	} {
		found := regexp.MustCompile(limit.chart).FindSubmatch(helper)
		if found == nil {
			t.Errorf("%s: the chart has no limit", limit.name)
			continue
		}
		chart, _ := strconv.Atoi(string(found[1]))
		if limit.controller != limit.crd || chart != limit.crd {
			t.Errorf("%s: CRD %d, controller %d, chart %d", limit.name, limit.crd, limit.controller, chart)
		}
	}
}

func TestThePlatformClassRefusesSettingsPastTheCRDLimits(t *testing.T) {
	entries := func(n int, value func(int) any) map[string]any {
		out := map[string]any{}
		for i := range n {
			out[fmt.Sprintf("r%d.example.com", i)] = value(i)
		}
		return out
	}
	mirror := func(int) any { return map[string]any{"endpoints": []any{"https://mirror.example.com"}} }
	urls := func(n int) []any {
		out := make([]any, n)
		for i := range out {
			out[i] = fmt.Sprintf("https://m%d.example.com", i)
		}
		return out
	}
	sysctl := func(int) any { return "1" }
	for _, tc := range []struct {
		name     string
		settings map[string]any
		refused  bool
	}{
		{"registries at the limit", map[string]any{"registryMirrors": entries(maxRegistryMirrors, mirror)}, false},
		{"registries past the limit", map[string]any{"registryMirrors": entries(maxRegistryMirrors+1, mirror)}, true},
		{"endpoints at the limit", map[string]any{"registryMirrors": map[string]any{"docker.io": map[string]any{"endpoints": urls(maxMirrorEndpoints)}}}, false},
		{"endpoints past the limit", map[string]any{"registryMirrors": map[string]any{"docker.io": map[string]any{"endpoints": urls(maxMirrorEndpoints + 1)}}}, true},
		{"sysctls at the limit", map[string]any{"sysctls": entries(maxSysctls, sysctl)}, false},
		{"sysctls past the limit", map[string]any{"sysctls": entries(maxSysctls+1, sysctl)}, true},
	} {
		_, _, err := PlatformClass(tc.settings)
		if (err != nil) != tc.refused {
			t.Errorf("%s: err %v, want refused %v", tc.name, err, tc.refused)
		}
	}
}
