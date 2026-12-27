// SPDX-License-Identifier: Apache-2.0

package option

import (
	"context"
	"errors"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"

	cozyv1alpha1 "github.com/cozystack/cozystack/api/v1alpha1"
	"github.com/cozystack/cozystack/internal/gpu/model"
	corev1alpha1 "github.com/cozystack/cozystack/pkg/apis/core/v1alpha1"
)

var (
	gvrGPUClasses = cozyv1alpha1.GroupVersion.WithResource("gpuclasses")
	gvrNamespaces = schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}
)

// GPUBudgetFunc returns additional class units and whether a finite budget applies.
type GPUBudgetFunc = func(class string) (int64, bool, error)

// GPUBudgetSession captures one server-side budget view for the eligible class list.
type GPUBudgetSession func(ctx context.Context, namespace string, classes []string) (GPUBudgetFunc, error)

type gpuClassComputationError struct{ cause error }

func (*gpuClassComputationError) Error() string   { return "GPU budget computation failed" }
func (e *gpuClassComputationError) Unwrap() error { return e.cause }

func gpuClassFailure(err error) bool {
	var failure *gpuClassComputationError
	return errors.As(err, &failure)
}

// GPUClassProvider offers usable classes without exposing node inventory.
// A nil session omits budget figures; production supplies a trusted reader.
func GPUClassProvider(dyn dynamic.Interface, session GPUBudgetSession) providerFunc {
	return func(ctx context.Context, namespace string) ([]corev1alpha1.OptionItem, error) {
		list, err := dyn.Resource(gvrGPUClasses).List(ctx, listOpts())
		if err != nil {
			return nil, &gpuClassComputationError{cause: err}
		}
		classes := make([]*cozyv1alpha1.GPUClass, len(list.Items))
		for i := range list.Items {
			classes[i] = &cozyv1alpha1.GPUClass{}
			if err := runtime.DefaultUnstructuredConverter.FromUnstructured(list.Items[i].Object, classes[i]); err != nil {
				return nil, &gpuClassComputationError{cause: err}
			}
		}
		entitled, err := namespaceEntitled(ctx, dyn, namespace)
		if err != nil {
			return nil, &gpuClassComputationError{cause: err}
		}
		var items []corev1alpha1.OptionItem
		var budgetItems []int
		for _, c := range classes {
			if c.DeletionTimestamp != nil || model.ClassFrom(c).ResourceName == "" ||
				meta.IsStatusConditionTrue(c.Status.Conditions, cozyv1alpha1.GPUClassResourceNameNotPermitted) {
				continue
			}
			item := corev1alpha1.OptionItem{
				Value: c.Name, Label: c.Spec.DisplayName, Description: classDescription(&c.Spec),
				Free: widen(c.Status.Free), MaxFreePerNode: widen(c.Status.MaxFreePerNode),
			}
			if n, ok := model.EffectiveMaxCount(&c.Spec); ok {
				item.MaxCount = widen(&n)
			}
			if c.Spec.Mode == cozyv1alpha1.GPUModeVGPU && !entitled {
				item.RemainingBudget = new(int64)
			} else {
				budgetItems = append(budgetItems, len(items))
			}
			items = append(items, item)
		}
		if session != nil && len(budgetItems) > 0 {
			names := make([]string, len(budgetItems))
			for i, index := range budgetItems {
				names[i] = items[index].Value
			}
			budget, err := session(ctx, namespace, names)
			if err != nil {
				return nil, &gpuClassComputationError{cause: err}
			}
			if budget == nil {
				return nil, &gpuClassComputationError{}
			}
			for _, index := range budgetItems {
				left, limited, err := budget(items[index].Value)
				if err != nil {
					return nil, &gpuClassComputationError{cause: err}
				}
				if limited {
					items[index].RemainingBudget = &left
				}
			}
		}
		sortItems(items)
		return items, nil
	}
}

func namespaceEntitled(ctx context.Context, dyn dynamic.Interface, namespace string) (bool, error) {
	if namespace == "" {
		return false, nil
	}
	ns, err := dyn.Resource(gvrNamespaces).Get(ctx, namespace, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return model.Entitled(ns.GetLabels()), nil
}

func classDescription(spec *cozyv1alpha1.GPUClassSpec) string {
	parts := []string{strings.TrimSpace(spec.Vendor + " " + spec.Model), string(spec.Mode)}
	if spec.Profile != "" {
		parts = append(parts, spec.Profile)
	}
	if spec.Memory != nil {
		parts = append(parts, spec.Memory.String())
	}
	return strings.Join(parts, ", ")
}

func widen(v *int32) *int64 {
	if v == nil {
		return nil
	}
	w := int64(*v)
	return &w
}
