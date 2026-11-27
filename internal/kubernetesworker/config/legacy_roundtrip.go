package config

import (
	"encoding/json"

	"fmt"
	workers "github.com/cozystack/cozystack/api/workers/v1alpha1"
	"reflect"
	"slices"
)

// changedResolvedPath names the first value the templates read that differs
// between the two resolutions. The raw image selection is left out: its
// effective source, release, schematic and URL are compared instead, which is
// what a selection that omits a member falls back to.
func changedResolvedPath(before, after *Resolved) (string, error) {
	if path, err := changedTalosPath(before.Talos, after.Talos); err != nil || path != "" {
		return path, err
	}
	view := func(r *Resolved) (map[string]any, error) {
		modules, tags := r.KernelModules, r.TemplateTags
		if modules == nil {
			modules = []workers.KernelModule{}
		}
		if tags == nil {
			tags = []string{}
		}
		raw, err := json.Marshal(map[string]any{"bootstrap": r.Bootstrap, "kernelModules": modules, "templateTags": tags, "source": r.Source, "talosVersion": r.TalosVersion, "schematicID": r.SchematicID, "imageFactoryURL": r.FactoryURL, "kubernetesVersion": r.KubernetesVersion})
		if err != nil {
			return nil, err
		}
		var out map[string]any
		return out, json.Unmarshal(raw, &out)
	}
	left, err := view(before)
	if err != nil {
		return "", err
	}
	right, err := view(after)
	if err != nil {
		return "", err
	}
	return changedPath(left, right, "resolved"), nil
}

func changedTalosPath(before, after map[string]any) (string, error) {
	// JSON gives both trees the same map/list/scalar types. classTalos supplies
	// omitted optional fields as the classed chart does, not as JSON omitempty.
	trees := make([]map[string]any, 2)
	for i, tree := range []map[string]any{before, after} {
		raw, err := json.Marshal(tree)
		if err != nil {
			return "", err
		}
		if err = json.Unmarshal(raw, &trees[i]); err != nil {
			return "", err
		}
		// The template's top-level `with` emits neither a nil nor an empty map;
		// inside either subtree null and empty remain distinct.
		for _, key := range []string{"registryMirrors", "sysctls"} {
			if trees[i][key] == nil {
				trees[i][key] = map[string]any{}
			}
		}
	}
	return changedPath(trees[0], trees[1], "talos"), nil
}

func changedPath(before, after any, path string) string {
	if reflect.DeepEqual(before, after) {
		return ""
	}
	switch left := before.(type) {
	case map[string]any:
		right, ok := after.(map[string]any)
		if !ok {
			return path
		}
		keys := make([]string, 0, len(left)+len(right))
		for key := range left {
			keys = append(keys, key)
		}
		for key := range right {
			if _, ok := left[key]; !ok {
				keys = append(keys, key)
			}
		}
		slices.Sort(keys)
		for _, key := range keys {
			a, aOK := left[key]
			b, bOK := right[key]
			child := path + "." + key
			if aOK != bOK {
				return child
			}
			if diff := changedPath(a, b, child); diff != "" {
				return diff
			}
		}
	case []any:
		right, ok := after.([]any)
		if !ok || len(left) != len(right) {
			return path
		}
		for i := range left {
			if diff := changedPath(left[i], right[i], fmt.Sprintf("%s[%d]", path, i)); diff != "" {
				return diff
			}
		}
	}
	return path
}
