package application

import (
	"context"
	"fmt"
	"maps"
	"slices"

	cozyv1alpha1 "github.com/cozystack/cozystack/api/v1alpha1"
	"github.com/cozystack/cozystack/internal/gpu/model"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// validateGPUClasses refuses a class that does not exist or is being deleted
// where the write adds or raises it, so a VM or a pool whose class was
// deleted can still be stopped, scaled down or edited. A worker pool takes
// passthrough classes only: every class a pool keeps GPUs of is read, and a
// vGPU one is refused. A pool with no demand left under a vGPU class passes,
// so a pool on a class name reused for a vGPU class can still be paused.
func (r *REST) validateGPUClasses(ctx context.Context, demand, previous map[string]int64) (field.ErrorList, error) {
	if r.kindName != kubernetesNodesKind && r.kindName != vmInstanceKind {
		return nil, nil
	}
	pool := r.kindName == kubernetesNodesKind
	var errs field.ErrorList
	path := field.NewPath("spec", "gpus")
	for _, key := range slices.Sorted(maps.Keys(demand)) {
		units := demand[key]
		parsed, ok := model.ParseQuotaKey(corev1.ResourceName(key))
		if !ok || parsed.Total {
			continue
		}
		held, wasHeld := previous[key]
		added := !wasHeld || units > held
		if !added && (!pool || units == 0) {
			continue
		}
		class := &cozyv1alpha1.GPUClass{}
		if r.w == nil {
			return nil, apierrors.NewInternalError(fmt.Errorf("GPU class unavailable"))
		}
		err := r.w.Get(ctx, client.ObjectKey{Name: parsed.Class}, class)
		switch {
		case apierrors.IsNotFound(err) && !added:
		case apierrors.IsNotFound(err) && !pool:
			errs = append(errs, field.Invalid(path, parsed.Class, fmt.Sprintf("GPUClass %s does not exist; a VM can name only an existing class", parsed.Class)))
		case apierrors.IsNotFound(err):
			errs = append(errs, field.Invalid(path, parsed.Class, fmt.Sprintf("GPUClass %s does not exist; a worker pool can name only an existing class, whose mode decides what the pool may take", parsed.Class)))
		case err != nil:
			klog.ErrorS(err, "Unable to read a GPUClass", "class", parsed.Class)
			return nil, apierrors.NewInternalError(fmt.Errorf("GPU class unavailable"))
		case class.DeletionTimestamp != nil && added && !pool:
			errs = append(errs, field.Invalid(path, parsed.Class, fmt.Sprintf("GPUClass %s is being deleted; a VM can name only an existing class", parsed.Class)))
		case class.DeletionTimestamp != nil && added:
			errs = append(errs, field.Invalid(path, parsed.Class, fmt.Sprintf("GPUClass %s is being deleted; a worker pool can name only an existing class, whose mode decides what the pool may take", parsed.Class)))
		case pool && class.Spec.Mode == cozyv1alpha1.GPUModeVGPU && units != 0:
			errs = append(errs, field.Forbidden(path, fmt.Sprintf("GPUClass %s is vGPU, and Talos workers carry no vGPU guest driver; a worker pool takes passthrough classes only", parsed.Class)))
		}
	}
	return errs, nil
}
