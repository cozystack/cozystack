package application

import (
	"context"
	"encoding/json"
	"fmt"

	cozyv1alpha1 "github.com/cozystack/cozystack/api/v1alpha1"
	"github.com/cozystack/cozystack/internal/gpu/model"
	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	corev1 "k8s.io/api/core/v1"
	apiextv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// gpuClassesValuesKey holds, in a worker pool's release values, the vendor of
// each class the pool names. The kubernetes-nodes chart reads it instead of
// the live class, so a pool keeps rendering after its class is deleted. The
// leading underscore keeps it out of what a user can write or read.
const gpuClassesValuesKey = "_gpuClasses"

type storedGPUClass struct {
	Vendor string `json:"vendor"`
}

// storedGPUClasses reads the vendors a release was last written with; values
// that do not parse count as none stored.
func storedGPUClasses(values []byte) map[string]storedGPUClass {
	var parsed struct {
		Classes map[string]storedGPUClass `json:"_gpuClasses"`
	}
	if json.Unmarshal(values, &parsed) != nil {
		return nil
	}
	return parsed.Classes
}

// validateGPUClasses refuses a class that does not exist or is being deleted
// and, on a worker pool, a vGPU class. Only a class the write adds or raises
// is checked, so a VM or a pool whose class was deleted can still be stopped,
// scaled down or edited; a pool also needs the vendor its release already
// carries. For a pool it returns the vendor of each class, to be stored with
// the release.
func (r *REST) validateGPUClasses(ctx context.Context, demand, previous map[string]resource.Quantity, oldValues []byte) (field.ErrorList, map[string]storedGPUClass, error) {
	if r.kindName != kubernetesNodesKind && r.kindName != vmInstanceKind {
		return nil, nil, nil
	}
	pool := r.kindName == kubernetesNodesKind
	stored := storedGPUClasses(oldValues)
	vendors := map[string]storedGPUClass{}
	var errs field.ErrorList
	path := field.NewPath("spec", "gpus")
	for key, units := range demand {
		parsed, ok := model.ParseQuotaKey(corev1.ResourceName(key))
		if !ok || parsed.Total {
			continue
		}
		held, wasHeld := previous[key]
		kept := wasHeld && units.Cmp(held) <= 0
		if kept && !pool {
			continue
		}
		class := &cozyv1alpha1.GPUClass{}
		if r.w == nil {
			return nil, nil, apierrors.NewInternalError(fmt.Errorf("GPU class unavailable"))
		}
		err := r.w.Get(ctx, client.ObjectKey{Name: parsed.Class}, class)
		switch {
		case apierrors.IsNotFound(err) && !pool:
			errs = append(errs, field.Invalid(path, parsed.Class, fmt.Sprintf("GPUClass %s does not exist; a VM can name only an existing class", parsed.Class)))
		case apierrors.IsNotFound(err) && kept && stored[parsed.Class].Vendor != "":
			vendors[parsed.Class] = stored[parsed.Class]
		case apierrors.IsNotFound(err):
			errs = append(errs, field.Invalid(path, parsed.Class, fmt.Sprintf("GPUClass %s does not exist; a worker pool can name only an existing class, whose mode decides what the pool may take", parsed.Class)))
		case err != nil:
			return nil, nil, apierrors.NewInternalError(fmt.Errorf("GPU class unavailable"))
		case class.DeletionTimestamp != nil && !kept && !pool:
			errs = append(errs, field.Invalid(path, parsed.Class, fmt.Sprintf("GPUClass %s is being deleted; a VM can name only an existing class", parsed.Class)))
		case class.DeletionTimestamp != nil && !kept:
			errs = append(errs, field.Invalid(path, parsed.Class, fmt.Sprintf("GPUClass %s is being deleted; a worker pool can name only an existing class, whose mode decides what the pool may take", parsed.Class)))
		case pool && class.Spec.Mode == cozyv1alpha1.GPUModeVGPU:
			errs = append(errs, field.Forbidden(path, fmt.Sprintf("GPUClass %s is vGPU, and Talos workers carry no vGPU guest driver; a worker pool takes passthrough classes only", parsed.Class)))
		case pool:
			vendors[parsed.Class] = storedGPUClass{Vendor: class.Spec.Vendor}
		}
	}
	if !pool || len(errs) > 0 {
		return errs, nil, nil
	}
	return nil, vendors, nil
}

// stampGPUClasses writes the class vendors into a release built from an
// Application, whose values never carry the key themselves.
func stampGPUClasses(hr *helmv2.HelmRelease, vendors map[string]storedGPUClass) error {
	if len(vendors) == 0 {
		return nil
	}
	values := map[string]any{}
	if hr.Spec.Values != nil && len(hr.Spec.Values.Raw) > 0 {
		if err := json.Unmarshal(hr.Spec.Values.Raw, &values); err != nil {
			return err
		}
	}
	values[gpuClassesValuesKey] = vendors
	raw, err := json.Marshal(values)
	if err != nil {
		return err
	}
	hr.Spec.Values = &apiextv1.JSON{Raw: raw}
	return nil
}
