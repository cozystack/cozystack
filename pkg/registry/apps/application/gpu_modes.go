package application

import (
	"context"
	"fmt"

	cozyv1alpha1 "github.com/cozystack/cozystack/api/v1alpha1"
	"github.com/cozystack/cozystack/internal/gpu/model"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func (r *REST) validateGPUClassModes(ctx context.Context, demand map[string]resource.Quantity) (field.ErrorList, error) {
	if r.kindName != kubernetesNodesKind {
		return nil, nil
	}
	var errs field.ErrorList
	path := field.NewPath("spec", "gpus")
	for key := range demand {
		parsed, ok := model.ParseQuotaKey(corev1.ResourceName(key))
		if !ok || parsed.Total {
			continue
		}
		class := &cozyv1alpha1.GPUClass{}
		if r.w == nil {
			return nil, apierrors.NewInternalError(fmt.Errorf("GPU class mode unavailable"))
		}
		err := r.w.Get(ctx, client.ObjectKey{Name: parsed.Class}, class)
		if apierrors.IsNotFound(err) {
			errs = append(errs, field.Invalid(path, parsed.Class, fmt.Sprintf("GPUClass %s does not exist; a worker pool can name only an existing class, whose mode decides what the pool may take", parsed.Class)))
			continue
		}
		if err != nil {
			return nil, apierrors.NewInternalError(fmt.Errorf("GPU class mode unavailable"))
		}
		if class.Spec.Mode == cozyv1alpha1.GPUModeVGPU {
			errs = append(errs, field.Forbidden(path, fmt.Sprintf("GPUClass %s is vGPU, and Talos workers carry no vGPU guest driver; a worker pool takes passthrough classes only", parsed.Class)))
		}
	}
	return errs, nil
}
