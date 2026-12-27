package application

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	cozyv1alpha1 "github.com/cozystack/cozystack/api/v1alpha1"
	"github.com/cozystack/cozystack/internal/gpu/model"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// poolClasses are the WorkerClass a pool write names and the one the pool
// stored, and under each the GPUs of one worker, by quota key, and the
// worker count.
type poolClasses struct {
	next, previous               string
	perWorker, previousPerWorker map[string]int64
	replicas, previousReplicas   int64
}

// workerClassName reads the exact key, since encoding/json would also match
// a key that differs from it only in case.
func workerClassName(raw []byte) string {
	var spec map[string]json.RawMessage
	if json.Unmarshal(raw, &spec) != nil {
		return ""
	}
	var name string
	if json.Unmarshal(spec["workerClassName"], &name) != nil {
		return ""
	}
	return name
}

// poolSize returns the GPU units of one worker of a pool spec and its worker
// count. A spec it cannot read gives nil and 0, which count every entry of
// the other spec as raised.
func poolSize(kind string, raw []byte, mode gpuReadMode) (map[string]int64, int64) {
	var values map[string]json.RawMessage
	if kind != kubernetesNodesKind || json.Unmarshal(raw, &values) != nil || values == nil {
		return nil, 0
	}
	replicas, err := poolMaxReplicas(values)
	if err != nil {
		return nil, 0
	}
	values["maxReplicas"] = json.RawMessage("1")
	one, err := json.Marshal(values)
	if err != nil {
		return nil, 0
	}
	units, err := gpuUnits(kind, one, mode)
	if err != nil {
		return nil, 0
	}
	return units, replicas
}

// validateGPUClasses refuses a class that does not exist or is being deleted
// where the write adds it or raises its total, so a VM or a pool whose class
// was deleted can still be stopped, scaled down or edited. A pool on a Kairos
// WorkerClass takes the GPU modes the class lists in gpu.modes, checked where
// an entry grows, in its GPUs for one worker or in the worker count, which
// every growth of its total needs, or where the pool moves to another class,
// so a pool whose class later drops one of its modes can still be scaled down;
// a paused pool, maxReplicas 0, is checked when it resumes, since that raises
// its worker count; a class that drops every mode is left to the pool chart,
// which refuses gpus on it at render. Any other pool takes passthrough classes
// only: every class it keeps GPUs of is read, and a vGPU one is refused. The
// WorkerClass is read only where its answer decides the write. A pool with no
// demand left under a vGPU class passes, so a pool on a class name reused for
// a vGPU class can still be paused.
func (r *REST) validateGPUClasses(ctx context.Context, demand, previous map[string]int64, classes poolClasses) (field.ErrorList, error) {
	if r.kindName != kubernetesNodesKind && r.kindName != vmInstanceKind {
		return nil, nil
	}
	pool := r.kindName == kubernetesNodesKind
	moved := classes.next != classes.previous
	var kairos *cozyv1alpha1.WorkerClass
	resolved := false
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
		raised := classes.perWorker[key] > classes.previousPerWorker[key] || classes.replicas > classes.previousReplicas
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
		case pool && units != 0 && (raised || moved || class.Spec.Mode == cozyv1alpha1.GPUModeVGPU):
			if !resolved {
				if kairos, err = r.kairosWorkerClass(ctx, classes.next); err != nil {
					return nil, err
				}
				resolved = true
			}
			switch {
			case kairos != nil && (raised || moved) && (kairos.Spec.GPU == nil || !slices.Contains(kairos.Spec.GPU.Modes, class.Spec.Mode)):
				errs = append(errs, field.Forbidden(path, fmt.Sprintf("GPUClass %s is %s, and the WorkerClass %s lists no %s in gpu.modes: a Kairos pool takes the GPU modes the disk of its class serves", parsed.Class, class.Spec.Mode, kairos.Name, class.Spec.Mode)))
			case kairos == nil && class.Spec.Mode == cozyv1alpha1.GPUModeVGPU:
				errs = append(errs, field.Forbidden(path, fmt.Sprintf("GPUClass %s is vGPU, and Talos workers carry no vGPU guest driver; a pool takes a vGPU class only on a Kairos WorkerClass that lists vgpu in gpu.modes", parsed.Class)))
			}
		}
	}
	return errs, nil
}

// kairosWorkerClass returns the WorkerClass name names when it bootstraps
// with kairos, and nil for any other pool. A class that is missing, or a
// WorkerClass API that is not served, leaves the pool on the Talos rule: the
// pool chart refuses a class it cannot read.
func (r *REST) kairosWorkerClass(ctx context.Context, name string) (*cozyv1alpha1.WorkerClass, error) {
	if name == "" {
		return nil, nil
	}
	class := &cozyv1alpha1.WorkerClass{}
	err := r.w.Get(ctx, client.ObjectKey{Name: name}, class)
	switch {
	case apierrors.IsNotFound(err), meta.IsNoMatchError(err):
		return nil, nil
	case err != nil:
		klog.ErrorS(err, "Unable to read a WorkerClass", "class", name)
		return nil, apierrors.NewInternalError(fmt.Errorf("worker class unavailable"))
	case class.Spec.BootstrapProvider != "kairos":
		return nil, nil
	}
	return class, nil
}
