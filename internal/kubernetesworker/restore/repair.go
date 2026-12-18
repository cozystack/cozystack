package restore

import (
	"bytes"
	"fmt"
	"io"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
)

// RenderedDeployment is the one MachineDeployment of a pool render.
func RenderedDeployment(raw []byte) (*unstructured.Unstructured, error) {
	var found *unstructured.Unstructured
	decoder := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(raw), 4096)
	for {
		obj := &unstructured.Unstructured{}
		err := decoder.Decode(obj)
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if obj.GetKind() != "MachineDeployment" {
			continue
		}
		if found != nil {
			return nil, fmt.Errorf("the render has more than one MachineDeployment")
		}
		found = obj
	}
	if found == nil {
		return nil, fmt.Errorf("the render has no MachineDeployment")
	}
	return found, nil
}

// VerifyRepair accepts writing classless settings back to a pool whose first
// classed render failed at the chart's template guard, only when they render
// the bootstrap and infrastructure templates the live MachineDeployment
// already names. The proof holds for the chart revision that rendered
// desired; a newer revision Flux serves rolls the pool as any chart upgrade
// of a classless pool would.
func VerifyRepair(desired, live *unstructured.Unstructured) error {
	annotations := live.GetAnnotations()
	if _, marked := annotations[rendererAnnotation]; !marked {
		return fmt.Errorf("MachineDeployment %s/%s is not stopped at the template guard: the class-aware chart has not rendered it", live.GetNamespace(), live.GetName())
	}
	if class, rendered := annotations[classAnnotation]; rendered {
		return fmt.Errorf("MachineDeployment %s/%s is not stopped at the template guard: it was rendered with class %s", live.GetNamespace(), live.GetName(), class)
	}
	for _, path := range [][]string{{"bootstrap", "configRef", "name"}, {"infrastructureRef", "name"}} {
		field := append([]string{"spec", "template", "spec"}, path...)
		want, _, _ := unstructured.NestedString(desired.Object, field...)
		got, _, _ := unstructured.NestedString(live.Object, field...)
		if want == "" || want != got {
			return fmt.Errorf("the restored settings render other templates than the live MachineDeployment (%s %q, live %q); revert pool edits made after the migration, then repair again", path[0], want, got)
		}
	}
	return nil
}
