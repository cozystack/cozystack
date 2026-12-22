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
	"fmt"
	"regexp"
	"sort"
	"strings"

	"sigs.k8s.io/yaml"
)

// SystemValuesKey is the reserved value carrying, to a module chart, the
// values of the system release it renders. The controller derives them; the
// chart passes them through as they are.
const SystemValuesKey = "_systemValues"

var (
	promLabelName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	grafanaIniKey = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
)

// shapeLeaf marks a key whose value is passed through whole.
const shapeLeaf = "*"

// monitoringSystemShape is every value of the Monitoring application that
// reaches the monitoring-system release. Anything else (images, internal
// knobs of the system chart) is cut off, so a tenant cannot set it through
// its Monitoring settings.
func monitoringSystemShape() map[string]any {
	resources := map[string]any{"requests": map[string]any{"cpu": shapeLeaf, "memory": shapeLeaf}, "limits": map[string]any{"cpu": shapeLeaf, "memory": shapeLeaf}}
	bounds := map[string]any{"minAllowed": map[string]any{"cpu": shapeLeaf, "memory": shapeLeaf}, "maxAllowed": map[string]any{"cpu": shapeLeaf, "memory": shapeLeaf}}
	leaves := func(keys ...string) map[string]any {
		m := make(map[string]any, len(keys))
		for _, k := range keys {
			m[k] = shapeLeaf
		}
		return m
	}
	metrics := leaves("name", "retentionPeriod", "deduplicationInterval", "storage", "storageClassName")
	metrics["vminsert"], metrics["vmselect"], metrics["vmstorage"] = bounds, bounds, bounds
	collector := leaves("enabled", "replicas", "samplingPercentage", "redactAttributes")
	collector["resources"] = resources
	alerta := leaves("storage", "storageClassName")
	alerta["resources"] = resources
	alerta["alerts"] = map[string]any{
		"telegram": leaves("token", "chatID", "disabledSeverity"),
		"slack":    leaves("url", "disabledSeverity", "dashboardUrl", "summaryFmt"),
		"email":    leaves("to", "from", "smarthost", "authUsername", "repeatInterval", "alertnames", "severities", "template"),
	}
	return map[string]any{
		"host":               shapeLeaf,
		"metricsStorages":    []any{metrics},
		"logsStorages":       []any{leaves("name", "retentionPeriod", "storage", "storageClassName", "retentionDiskUsage")},
		"tracingStorages":    []any{leaves("name", "mode", "retentionPeriod", "storage", "storageClassName", "retentionDiskUsageBytes")},
		"tracingCentralHost": shapeLeaf,
		"tracingCollector":   collector,
		"alerta":             alerta,
		"grafana":            map[string]any{"db": leaves("size"), "resources": resources},
		"vmagent":            map[string]any{"externalLabels": shapeLeaf, "remoteWrite": leaves("urls"), "inlineScrapeConfig": shapeLeaf},
		"oidc": map[string]any{
			"mode":         shapeLeaf,
			"customConfig": map[string]any{"config": shapeLeaf, "secretRef": leaves("name")},
			"users":        []any{leaves("email", "role")},
		},
		"schedulingClass": shapeLeaf,
	}
}

// cutToShape keeps of value only what shape names: a map keeps the keys the
// shape has, a list is cut item by item to the shape's first item, and a
// leaf, or a value whose kind does not match the shape, is kept whole.
func cutToShape(value, shape any) any {
	switch s := shape.(type) {
	case map[string]any:
		v, ok := value.(map[string]any)
		if !ok {
			return value
		}
		out := map[string]any{}
		for key, child := range v {
			if childShape, ok := s[key]; ok {
				out[key] = cutToShape(child, childShape)
			}
		}
		return out
	case []any:
		v, ok := value.([]any)
		if !ok || len(s) == 0 {
			return value
		}
		out := make([]any, 0, len(v))
		for _, item := range v {
			out = append(out, cutToShape(item, s[0]))
		}
		return out
	default:
		return value
	}
}

// monitoringSystemValues derives the values of the monitoring-system release
// from the Monitoring settings of a tenant, and refuses settings the system
// chart could not take. It is what packages/extra/monitoring computed in its
// templates (monitoring.childValues) before the derivation moved here.
func monitoringSystemValues(settings map[string]any) (map[string]any, error) {
	out, _ := cutToShape(settings, monitoringSystemShape()).(map[string]any)
	vmagent, _ := out["vmagent"].(map[string]any)
	if raw, ok := vmagent["inlineScrapeConfig"]; ok && raw != nil && raw != "" {
		text, isString := raw.(string)
		if !isString {
			return nil, fmt.Errorf("vmagent.inlineScrapeConfig must be a YAML list of scrape configs, got %T", raw)
		}
		var scrape []any
		if err := yaml.Unmarshal([]byte(text), &scrape); err != nil {
			return nil, fmt.Errorf("vmagent.inlineScrapeConfig must be a YAML list of scrape configs: %w", err)
		}
		normalised, err := yaml.Marshal(scrape)
		if err != nil {
			return nil, err
		}
		// Helm's toYaml, which the chart used, drops the final newline.
		vmagent["inlineScrapeConfig"] = strings.TrimSuffix(string(normalised), "\n")
	}
	if labels, ok := vmagent["externalLabels"].(map[string]any); ok {
		for _, label := range sortedKeys(labels) {
			if !promLabelName.MatchString(label) {
				return nil, fmt.Errorf("vmagent.externalLabels key %q must be a label name: letters, digits and '_', not starting with a digit", label)
			}
		}
	}
	oidc, _ := out["oidc"].(map[string]any)
	custom, _ := oidc["customConfig"].(map[string]any)
	if config, ok := custom["config"].(map[string]any); ok {
		for _, key := range sortedKeys(config) {
			if !grafanaIniKey.MatchString(key) {
				return nil, fmt.Errorf("oidc.customConfig.config key %q must be a grafana.ini key: lowercase letters, digits and '_', starting with a letter", key)
			}
		}
	}
	return out, nil
}

// monitoringReleaseValues are the values of the Monitoring module release:
// the tenant's settings, read by the wrapper chart's own templates, and the
// derived values of the system release under SystemValuesKey.
func monitoringReleaseValues(settings map[string]any) (map[string]any, error) {
	system, err := monitoringSystemValues(settings)
	if err != nil {
		return nil, err
	}
	out := make(map[string]any, len(settings)+1)
	for k, v := range settings {
		out[k] = v
	}
	out[SystemValuesKey] = system
	return out, nil
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
