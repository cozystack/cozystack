package restore

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"regexp"

	workers "github.com/cozystack/cozystack/api/workers/v1alpha1"
	"github.com/cozystack/cozystack/internal/kubernetesworker/config"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
)

var preClassFactoryURL = regexp.MustCompile(`^https?://[A-Za-z0-9._~:/?#\[\]@!&'()*+,;=%-]+$`)

// Prepare materializes the effective Talos settings for an older classless
// chart. It does not write to the cluster or assume the old render is equal.
func Prepare(class *workers.WorkerClassSpec, values map[string]any) (map[string]any, error) {
	if class == nil {
		return nil, fmt.Errorf("pool is already legacy")
	}
	name, err := config.ClassName(values)
	if err != nil {
		return nil, err
	}
	if name == "" {
		return nil, fmt.Errorf("pool is already legacy")
	}
	if class.Bootstrap == workers.BootstrapKairos {
		return nil, fmt.Errorf("WorkerClass %q is Kairos, and the chart without WorkerClass renders Talos workers only", name)
	}
	resolved, err := config.Resolve(class, values)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(values)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err = json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	out["talos"] = resolved.Talos
	out["osImage"] = resolved.OSImage
	// An absent list means the chart picks modules itself (GPU drivers);
	// materializing it would freeze that choice.
	if class.KernelModules != nil {
		out["kernelModules"] = resolved.KernelModules
	}
	if resolved.Source == "proxmox" {
		// The old chart applies its HTTP URL syntax guard even to Proxmox,
		// which has no HTTP disk import. Only that unused value is normalized;
		// the server-backed render proof still decides whether writing is safe.
		factory, _ := resolved.Talos["imageFactoryURL"].(string)
		if !preClassFactoryURL.MatchString(factory) {
			defaults, err := config.Resolve(nil, map[string]any{})
			if err != nil {
				return nil, err
			}
			resolved.Talos["imageFactoryURL"] = defaults.FactoryURL
		}
		proxmox, _ := out["proxmox"].(map[string]any)
		if proxmox == nil {
			proxmox = map[string]any{}
		}
		proxmox["templateTags"] = resolved.TemplateTags
		out["proxmox"] = proxmox
	}
	delete(out, config.ClassField)
	return out, nil
}

// Legacy builds the inline values for the classless chart from the pool's own
// inline values and Prepare's result. Of proxmox only the template tags come
// from the class; the rest may be inherited through valuesFrom and stays so.
func Legacy(inline, prepared map[string]any) map[string]any {
	out := MergeValues(inline, nil)
	for _, field := range []string{"talos", "osImage", "kernelModules"} {
		if value, exists := prepared[field]; exists {
			out[field] = value
		}
	}
	if source, ok := prepared["proxmox"].(map[string]any); ok {
		if tags, exists := source["templateTags"]; exists {
			proxmox, _ := out["proxmox"].(map[string]any)
			if proxmox == nil {
				proxmox = map[string]any{}
			}
			proxmox["templateTags"] = tags
			out["proxmox"] = proxmox
		}
	}
	delete(out, config.ClassField)
	return out
}

const (
	classAnnotation    = config.ClassAnnotation
	rendererAnnotation = config.RendererAnnotation
)

// VerifyRendered checks the desired worker specs and reference names, ignoring
// chart-version labels, Job execution images and the class's MD annotation.
// The bootstrap template is applied by a Job, not rendered, but the
// MachineDeployment's configRef names it by a hash of its content.
func VerifyRendered(current, legacy []byte) error {
	left, err := workerSpecs(current)
	if err != nil {
		return err
	}
	right, err := workerSpecs(legacy)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(left, right) {
		return fmt.Errorf("old-chart restoration changes worker specs or reference identities; refusing to write")
	}
	return nil
}

func workerSpecs(raw []byte) (map[string]any, error) {
	result := map[string]any{}
	decoder := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(raw), 4096)
	deployments, machines := 0, 0
	for {
		var obj unstructured.Unstructured
		err := decoder.Decode(&obj)
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		var field string
		switch obj.GetKind() {
		case "MachineDeployment":
			deployments++
			field = "spec"
		case "KubevirtMachineTemplate", "ProxmoxMachineTemplate":
			machines++
			field = "spec"
		case "MachineHealthCheck", "WorkloadMonitor":
			field = "spec"
		case "ConfigMap":
			field = "data"
		default:
			continue
		}
		key := obj.GetKind() + "/" + obj.GetNamespace() + "/" + obj.GetName()
		if _, exists := result[key]; exists {
			return nil, fmt.Errorf("duplicate rendered identity %s", key)
		}
		result[key] = obj.Object[field]
		if obj.GetKind() == "MachineDeployment" {
			// Autoscaler bounds and capacity live in MD annotations; the class,
			// renderer and defaults markers and the label, taint and GPU hints,
			// which the pre-class chart never renders, are expected to differ.
			// The labels, taints and GPUs themselves are in the compared spec,
			// bootstrap template and machine template.
			annotations := obj.GetAnnotations()
			delete(annotations, classAnnotation)
			delete(annotations, rendererAnnotation)
			delete(annotations, config.DefaultsAnnotation)
			for _, hint := range []string{"labels", "taints", "gpu-type", "gpu-count"} {
				delete(annotations, "capacity.cluster-autoscaler.kubernetes.io/"+hint)
			}
			if len(annotations) == 0 {
				annotations = nil
			}
			result[key] = map[string]any{"spec": obj.Object["spec"], "annotations": annotations}
		}
	}
	if deployments != 1 || machines == 0 {
		return nil, fmt.Errorf("render proof requires one MachineDeployment and infrastructure templates, got %d and %d", deployments, machines)
	}
	return result, nil
}
