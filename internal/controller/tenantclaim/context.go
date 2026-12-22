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
	"context"
	"encoding/json"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	internalv1alpha1 "github.com/cozystack/cozystack/api/internalapi/v1alpha1"
)

// ContextValue is the reserved value carrying a tenant's context to the
// tenant chart, which renders the namespace labels and the cozystack-values
// Secret from it.
const ContextValue = "_tenantContext"

// rootNamespace has no parent allocation to inherit from: its context is the
// _namespace cozystack-basics writes into its cozystack-values Secret.
const rootNamespace = "tenant-root"

// truthy is how the tenant chart read a value as a condition.
func truthy(v any) bool {
	switch t := v.(type) {
	case nil:
		return false
	case bool:
		return t
	case string:
		return t != ""
	case float64:
		return t != 0
	case map[string]any:
		return len(t) > 0
	case []any:
		return len(t) > 0
	default:
		return true
	}
}

func stringValue(v any) string {
	s, _ := v.(string)
	return s
}

func stringList(v any) []string {
	items, _ := v.([]any)
	out := make([]string, 0, len(items))
	for _, item := range items {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// childContext computes the context of a tenant from its parent's and its
// own values. It is what packages/apps/tenant/templates/namespace.yaml
// computed from _namespace before the inheritance moved here: each service
// a tenant turns on is served from its own namespace, the rest from the
// nearest ancestor that serves it.
func childContext(parent internalv1alpha1.TenantContext, values tenantValues, tenantName, namespace string) internalv1alpha1.TenantContext {
	own := func(key, inherited string) string {
		if truthy(values[key]) {
			return namespace
		}
		return inherited
	}
	ctx := internalv1alpha1.TenantContext{
		Etcd:       own("etcd", parent.Etcd),
		Ingress:    own("ingress", parent.Ingress),
		Gateway:    own("gateway", parent.Gateway),
		Monitoring: own("monitoring", parent.Monitoring),
		SeaweedFS:  own("seaweedfs", parent.SeaweedFS),
	}

	// The tenant's own name, not the last segment of its namespace: a
	// namespace is "<parent>-<random>" since allocations, and a tenant name
	// may carry dashes.
	if host := stringValue(values["host"]); host != "" {
		ctx.Host = host
	} else if parent.Host != "" {
		ctx.Host = tenantName + "." + parent.Host
	}

	// A parent that constrains placement passes its class and its list
	// down unchanged, so a child cannot allow what its parent does not.
	ctx.SchedulingClass = parent.SchedulingClass
	if ctx.SchedulingClass == "" {
		ctx.SchedulingClass = stringValue(values["schedulingClass"])
	}
	if parent.SchedulingClass != "" || len(parent.AllowedSchedulingClasses) > 0 {
		ctx.AllowedSchedulingClasses = parent.AllowedSchedulingClasses
	} else {
		ctx.AllowedSchedulingClasses = stringList(values["allowedSchedulingClasses"])
	}

	gpu, _ := values["gpu"].(map[string]any)
	ctx.VGPU = parent.VGPU && fmt.Sprint(gpu["vgpu"]) == "true"
	return ctx
}

// rootContext reads the context of tenant-root from the _namespace of its
// cozystack-values Secret, which cozystack-basics renders.
func rootContext(ctx context.Context, reader client.Reader) (*internalv1alpha1.TenantContext, error) {
	secret := &corev1.Secret{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: rootNamespace, Name: valuesSecret}, secret); err != nil {
		return nil, err
	}
	var values struct {
		Namespace map[string]any `json:"_namespace"`
	}
	if err := yaml.Unmarshal(secret.Data["values.yaml"], &values); err != nil {
		return nil, fmt.Errorf("read %s/%s: %w", rootNamespace, valuesSecret, err)
	}
	ns := values.Namespace
	return &internalv1alpha1.TenantContext{
		Host:                     stringValue(ns["host"]),
		Etcd:                     stringValue(ns["etcd"]),
		Ingress:                  stringValue(ns["ingress"]),
		Gateway:                  stringValue(ns["gateway"]),
		Monitoring:               stringValue(ns["monitoring"]),
		SeaweedFS:                stringValue(ns["seaweedfs"]),
		SchedulingClass:          stringValue(ns["schedulingClass"]),
		AllowedSchedulingClasses: stringList(ns["allowedSchedulingClasses"]),
		// Only the text "true" entitles, as in the chart.
		VGPU: fmt.Sprint(ns["vgpu"]) == "true",
	}, nil
}

// tenantContext returns the context of the claim's tenant, and records it on
// its allocation for the tenant's children. ready is false while the parent
// has no context yet; the parent's allocation getting one brings the claim
// back.
func (r *Reconciler) tenantContext(ctx context.Context, claim *internalv1alpha1.TenantClaim, allocation *internalv1alpha1.TenantAllocation, values tenantValues) (*internalv1alpha1.TenantContext, bool, error) {
	var tc *internalv1alpha1.TenantContext
	if allocation.Name == rootNamespace {
		root, err := rootContext(ctx, r.reader())
		if err != nil {
			if apierrors.IsNotFound(err) {
				return nil, false, nil
			}
			return nil, false, err
		}
		tc = root
	} else {
		parent := &internalv1alpha1.TenantAllocation{}
		if err := r.Get(ctx, client.ObjectKey{Name: allocation.Spec.Parent}, parent); err != nil {
			if apierrors.IsNotFound(err) {
				return nil, false, nil
			}
			return nil, false, err
		}
		if parent.Status.Context == nil {
			return nil, false, nil
		}
		child := childContext(*parent.Status.Context, values, claim.Name, allocation.Name)
		tc = &child
	}
	if !equality.Semantic.DeepEqual(allocation.Status.Context, tc) {
		patch := client.MergeFrom(allocation.DeepCopy())
		allocation.Status.Context = tc
		if err := r.Status().Patch(ctx, allocation, patch); err != nil {
			return nil, false, fmt.Errorf("record the context of %s: %w", allocation.Name, err)
		}
	}
	return tc, true, nil
}

func (r *Reconciler) reader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

// contextValue encodes a context for the tenant chart.
func contextValue(c internalv1alpha1.TenantContext) (map[string]any, error) {
	raw, err := json.Marshal(c)
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}
