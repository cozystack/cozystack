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

package observabilityproxy

import (
	"os"
	"testing"

	"sigs.k8s.io/yaml"
)

// The proxy finds the alerts by the name of their group only, so a group
// renamed in the chart would leave the alerts root empty without an error.
func TestManagedServicesGroupIsTheOneInTheChart(t *testing.T) {
	const path = "../../packages/system/monitoring-agents/alerts/managed-services.yaml"
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var rule struct {
		Spec struct {
			Groups []struct {
				Name  string `json:"name"`
				Rules []struct {
					Alert string `json:"alert"`
				} `json:"rules"`
			} `json:"groups"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(raw, &rule); err != nil {
		t.Fatal(err)
	}
	if len(rule.Spec.Groups) != 1 || rule.Spec.Groups[0].Name != managedServicesGroup || len(rule.Spec.Groups[0].Rules) == 0 {
		t.Fatalf("%s must hold the one group %q with its rules, got %+v", path, managedServicesGroup, rule.Spec.Groups)
	}
}
