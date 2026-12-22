// SPDX-License-Identifier: Apache-2.0

package encryptionkey

import (
	"os"
	"testing"

	"sigs.k8s.io/yaml"
)

// contractSuite is the tenant chart's helm-unittest suite that pins what the
// chart renders into the volume-encryption ConfigMap.
const contractSuite = "../../packages/apps/tenant/tests/volume_encryption_contract_test.yaml"

// Every case the tenant chart pins is read back as the values it was
// rendered from, so the chart and the key controller agree on the
// ConfigMap's keys and values.
func TestTheTenantChartContract(t *testing.T) {
	raw, err := os.ReadFile(contractSuite)
	if err != nil {
		t.Fatal(err)
	}
	var suite struct {
		Tests []struct {
			It  string `json:"it"`
			Set struct {
				Encryption struct {
					Mode          Mode  `json:"mode"`
					State         State `json:"state"`
					KeyGeneration int   `json:"keyGeneration"`
				} `json:"encryption"`
			} `json:"set"`
			Asserts []struct {
				Equal *struct {
					Path  string `json:"path"`
					Value any    `json:"value"`
				} `json:"equal"`
			} `json:"asserts"`
		} `json:"tests"`
	}
	if err := yaml.Unmarshal(raw, &suite); err != nil {
		t.Fatal(err)
	}
	cases := 0
	for _, tc := range suite.Tests {
		for _, a := range tc.Asserts {
			if a.Equal == nil || a.Equal.Path != "data" {
				continue
			}
			cases++
			data := map[string]string{}
			values, ok := a.Equal.Value.(map[string]any)
			if !ok {
				t.Fatalf("%s: data is %T", tc.It, a.Equal.Value)
			}
			for k, v := range values {
				s, ok := v.(string)
				if !ok {
					t.Fatalf("%s: %s is %T, and ConfigMap data are strings", tc.It, k, v)
				}
				data[k] = s
			}
			want := Settings{Mode: ModePlatform, State: Active, KeyGeneration: 1}
			e := tc.Set.Encryption
			if e.Mode != "" {
				want.Mode = e.Mode
			}
			if e.State != "" {
				want.State = e.State
			}
			if e.KeyGeneration != 0 {
				want.KeyGeneration = e.KeyGeneration
			}
			got, err := SettingsFromConfigMap(data)
			if err != nil || got != want {
				t.Errorf("%s: read %+v, %v; rendered from %+v", tc.It, got, err, want)
			}
		}
	}
	if cases == 0 {
		t.Fatal("the tenant chart pins no ConfigMap data")
	}
}
