/*
Copyright 2026 The Cozystack Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package tenantclaim

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func decodeJSON(t *testing.T, s string) map[string]any {
	t.Helper()
	m := map[string]any{}
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// The cases are the ones packages/extra/monitoring tested on its templates
// before the derivation moved here.
func TestMonitoringSystemValues(t *testing.T) {
	cases := []struct {
		name     string
		settings string
		want     string
		err      string
	}{{
		name:     "oidc settings reach the system chart",
		settings: `{"oidc":{"mode":"System","users":[{"email":"alice@example.com","role":"Admin"}]}}`,
		want:     `{"oidc":{"mode":"System","users":[{"email":"alice@example.com","role":"Admin"}]}}`,
	}, {
		// The collector a central tenant writes through enforces the rate the
		// platform sets for it, so its image is the platform's.
		name:     "a collector image is cut off, its replicas pass",
		settings: `{"tracingCollector":{"enabled":true,"replicas":12,"samplingPercentage":10,"image":"docker.io/example/collector:1"}}`,
		want:     `{"tracingCollector":{"enabled":true,"replicas":12,"samplingPercentage":10}}`,
	}, {
		name:     "a Grafana image is cut off",
		settings: `{"grafana":{"image":"docker.io/example/grafana:1","resources":{"requests":{"cpu":"100m"}}}}`,
		want:     `{"grafana":{"resources":{"requests":{"cpu":"100m"}}}}`,
	}, {
		name:     "a key the system chart does not take is cut off",
		settings: `{"host":"m.example.org","somethingInternal":{"a":1},"metricsStorages":[{"name":"shortterm","storage":"13Gi","extra":"x"}]}`,
		want:     `{"host":"m.example.org","metricsStorages":[{"name":"shortterm","storage":"13Gi"}]}`,
	}, {
		name:     "a logs store disk cap passes",
		settings: `{"logsStorages":[{"name":"generic","retentionPeriod":"1","storage":"10Gi","storageClassName":"replicated","retentionDiskUsage":"8Gi"}]}`,
		want:     `{"logsStorages":[{"name":"generic","retentionPeriod":"1","storage":"10Gi","storageClassName":"replicated","retentionDiskUsage":"8Gi"}]}`,
	}, {
		name:     "label and OIDC config keys of the right shape pass, label values of any characters",
		settings: `{"vmagent":{"externalLabels":{"cluster":"prod: eu/west #1","_region":"eu"}},"oidc":{"mode":"CustomConfig","customConfig":{"config":{"client_id":"grafana","role_attribute_path":"role"}}}}`,
		want:     `{"vmagent":{"externalLabels":{"cluster":"prod: eu/west #1","_region":"eu"}},"oidc":{"mode":"CustomConfig","customConfig":{"config":{"client_id":"grafana","role_attribute_path":"role"}}}}`,
	}, {
		name:     "an external label key that is not a label name is refused",
		settings: `{"vmagent":{"externalLabels":{"$tplYaml":"x"}}}`,
		err:      `vmagent.externalLabels key "$tplYaml" must be a label name`,
	}, {
		name:     "an OIDC config key that is not a grafana.ini key is refused",
		settings: `{"oidc":{"mode":"CustomConfig","customConfig":{"config":{"client_id\n[server]\nroot_url":"x"}}}}`,
		err:      `must be a grafana.ini key`,
	}, {
		name:     "a scrape config is normalised to YAML without a final newline",
		settings: `{"vmagent":{"inlineScrapeConfig":"- job_name: a\n  static_configs: [{targets: [\"x:1\"]}]\n"}}`,
		want:     `{"vmagent":{"inlineScrapeConfig":"- job_name: a\n  static_configs:\n  - targets:\n    - x:1"}}`,
	}, {
		name:     "a scrape config that is not a list is refused",
		settings: `{"vmagent":{"inlineScrapeConfig":"job_name: a"}}`,
		err:      `vmagent.inlineScrapeConfig must be a YAML list of scrape configs`,
	}, {
		name:     "no settings derive no values",
		settings: `{}`,
		want:     `{}`,
	}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := monitoringSystemValues(decodeJSON(t, tc.settings))
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("want error %q, got %v", tc.err, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if want := decodeJSON(t, tc.want); !reflect.DeepEqual(got, want) {
				gotJSON, _ := json.Marshal(got)
				t.Fatalf("got %s, want %s", gotJSON, tc.want)
			}
		})
	}
}

// The module release keeps the settings for the wrapper chart's own
// templates and carries the derived system values beside them.
func TestMonitoringModuleValues(t *testing.T) {
	m := ModuleKinds()["Monitoring"]
	raw, err := tenantValues{"monitoring": true, "modules": map[string]any{"monitoring": map[string]any{
		"grafana": map[string]any{"image": "x"}, "host": "m.example.org",
	}}}.moduleValues(m)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"_systemValues":{"grafana":{},"host":"m.example.org"},"grafana":{"image":"x"},"host":"m.example.org"}`
	if string(raw.Raw) != want {
		t.Fatalf("got %s, want %s", raw.Raw, want)
	}

	raw, err = tenantValues{"monitoring": true}.moduleValues(m)
	if err != nil || string(raw.Raw) != `{"_systemValues":{}}` {
		t.Fatalf("unset settings: got %s, %v", raw.Raw, err)
	}

	if _, err := (tenantValues{"modules": map[string]any{"monitoring": map[string]any{
		"vmagent": map[string]any{"externalLabels": map[string]any{"1x": "y"}},
	}}}).moduleValues(m); err == nil || !strings.HasPrefix(err.Error(), "modules.monitoring: ") {
		t.Fatalf("want an error naming the module, got %v", err)
	}
}
