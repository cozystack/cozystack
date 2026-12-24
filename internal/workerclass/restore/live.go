// SPDX-License-Identifier: Apache-2.0

package restore

import (
	"fmt"
	"regexp"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

// Live is what a pool runs: its TalosConfigTemplate, its machine template and
// the factory CA of the ConfigMap that template names, if any.
type Live struct {
	Bootstrap       *unstructured.Unstructured
	MachineTemplate *unstructured.Unstructured
	FactoryCA       string
}

// Settings are the OS fields the chart before WorkerClass renders a pool's
// live templates from. Modules is what the live machine config loads; whether
// the pool has to store it depends on that chart's automatic NVIDIA rule.
type Settings struct {
	Talos        map[string]any
	OSImage      map[string]any
	TemplateTags []any
	Modules      []any
}

var (
	factoryImage = regexp.MustCompile(`^(.+)/image/([^/]+)/([^/]+)/openstack-amd64\.raw\.xz$`)
	goldenName   = regexp.MustCompile(`^talos-worker-([a-z0-9]([-a-z0-9]*[a-z0-9])?)-(v[0-9]+\.[0-9]+\.[0-9]+(-[0-9a-z.]+)?)$`)
)

// FromLive reads the settings from what the pool runs rather than from its
// class, which may have been edited since. factoryURL fills imageFactoryURL
// where the live templates import nothing over HTTP, as the earlier chart's
// default does.
func FromLive(live Live, factoryURL string) (*Settings, error) {
	data, _, err := unstructured.NestedString(live.Bootstrap.Object, "spec", "template", "spec", "data")
	if err != nil || data == "" {
		return nil, fmt.Errorf("TalosConfigTemplate %s carries no machine config", live.Bootstrap.GetName())
	}
	var config map[string]any
	if err = yaml.Unmarshal([]byte(data), &config); err != nil {
		return nil, fmt.Errorf("TalosConfigTemplate %s: %w", live.Bootstrap.GetName(), err)
	}
	image, _, _ := unstructured.NestedString(config, "machine", "install", "image")
	tag := strings.LastIndex(image, ":")
	path := strings.LastIndex(image[:max(tag, 0)], "/")
	if tag < 0 || path < 0 {
		return nil, fmt.Errorf("TalosConfigTemplate %s: installer image %q is not <repository>/<schematic>:<version>", live.Bootstrap.GetName(), image)
	}
	talos := map[string]any{
		"installerRepository": image[:path],
		"schematicID":         image[path+1 : tag],
		"version":             image[tag+1:],
		"imageFactoryURL":     factoryURL,
		"imageFactoryCA":      live.FactoryCA,
		"registryMirrors":     map[string]any{},
		"sysctls":             map[string]any{},
	}
	if mirrors, ok, _ := unstructured.NestedMap(config, "machine", "registries", "mirrors"); ok {
		talos["registryMirrors"] = mirrors
	}
	if sysctls, ok, _ := unstructured.NestedMap(config, "machine", "sysctls"); ok {
		talos["sysctls"] = sysctls
	}
	settings := &Settings{Talos: talos}
	if modules, ok, _ := unstructured.NestedSlice(config, "machine", "kernel", "modules"); ok {
		settings.Modules = modules
	}
	switch kind := live.MachineTemplate.GetKind(); kind {
	case "ProxmoxMachineTemplate":
		tags, ok, _ := unstructured.NestedSlice(live.MachineTemplate.Object, "spec", "template", "spec", "templateSelector", "matchTags")
		if !ok || len(tags) == 0 {
			return nil, fmt.Errorf("ProxmoxMachineTemplate %s selects no template tags", live.MachineTemplate.GetName())
		}
		settings.TemplateTags = tags
	case "KubevirtMachineTemplate":
		volumes, _, _ := unstructured.NestedSlice(live.MachineTemplate.Object, "spec", "template", "spec", "virtualMachineTemplate", "spec", "dataVolumeTemplates")
		for _, volume := range volumes {
			volume, _ := volume.(map[string]any)
			if url, ok, _ := unstructured.NestedString(volume, "spec", "source", "http", "url"); ok {
				match := factoryImage.FindStringSubmatch(url)
				if match == nil {
					return nil, fmt.Errorf("KubevirtMachineTemplate %s imports %q, not a Talos factory image", live.MachineTemplate.GetName(), url)
				}
				talos["imageFactoryURL"] = match[1]
				return settings, nil
			}
			if name, ok, _ := unstructured.NestedString(volume, "spec", "source", "pvc", "name"); ok {
				match := goldenName.FindStringSubmatch(name)
				if match == nil {
					return nil, fmt.Errorf("KubevirtMachineTemplate %s clones %q, not a golden of the worker image catalog", live.MachineTemplate.GetName(), name)
				}
				settings.OSImage = map[string]any{"builtin": map[string]any{"schematicID": match[1], "version": match[3]}}
				return settings, nil
			}
		}
		return nil, fmt.Errorf("KubevirtMachineTemplate %s has no worker disk to read an image from", live.MachineTemplate.GetName())
	default:
		return nil, fmt.Errorf("machine template kind %q", kind)
	}
	return settings, nil
}

// Values are a pool's inline values with its class replaced by settings; with
// modules, the live module list is stored too.
func Values(inline map[string]any, settings *Settings, modules bool) map[string]any {
	out := MergeValues(inline, nil)
	delete(out, "workerClassName")
	out["talos"] = settings.Talos
	if settings.OSImage != nil {
		out["osImage"] = settings.OSImage
	}
	if settings.TemplateTags != nil {
		proxmox, _ := out["proxmox"].(map[string]any)
		if proxmox == nil {
			proxmox = map[string]any{}
		}
		proxmox["templateTags"] = settings.TemplateTags
		out["proxmox"] = proxmox
	}
	if modules {
		list := settings.Modules
		if list == nil {
			list = []any{}
		}
		out["kernelModules"] = list
	}
	return out
}
