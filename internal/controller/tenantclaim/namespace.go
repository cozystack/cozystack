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
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	internalv1alpha1 "github.com/cozystack/cozystack/api/internalapi/v1alpha1"
)

const (
	schedulingClassLabel       = "scheduler.cozystack.io/scheduling-class"
	allowedSchedulingClassAnno = "namespace.cozystack.io/allowed-scheduling-classes"
	ancestorLabelPrefix        = "tenant.cozystack.io/"
	valuesKey                  = "values.yaml"
)

// ancestorLabels are the tenant.cozystack.io/<ancestor> labels of a tenant
// namespace: tenant-root, then every dash-prefix of the name down to the
// namespace itself. A namespace is "<parent>-<suffix>" with no dash in the
// suffix, so the prefixes are exactly its ancestors; the egress policies of
// each ancestor select its descendants by these labels.
func ancestorLabels(namespace string) map[string]string {
	out := map[string]string{ancestorLabelPrefix + RootNamespace: ""}
	parts := strings.Split(namespace, "-")
	for i := 1; i < len(parts); i++ {
		out[ancestorLabelPrefix+strings.Join(parts[:i+1], "-")] = ""
	}
	return out
}

// namespaceLabels are the labels of a tenant namespace that its context
// decides: the namespaces serving it, its host, vGPU entitlement and
// scheduling class. Network policies and admission read them.
func namespaceLabels(namespace string, tc internalv1alpha1.TenantContext) map[string]string {
	labels := ancestorLabels(namespace)
	labels["namespace.cozystack.io/etcd"] = tc.Etcd
	labels["namespace.cozystack.io/ingress"] = tc.Ingress
	labels["namespace.cozystack.io/gateway"] = tc.Gateway
	labels["namespace.cozystack.io/monitoring"] = tc.Monitoring
	labels["namespace.cozystack.io/seaweedfs"] = tc.SeaweedFS
	labels["namespace.cozystack.io/host"] = tc.Host
	labels["namespace.cozystack.io/vgpu"] = fmt.Sprint(tc.VGPU)
	labels["alpha.kubevirt.io/auto-memory-limits-ratio"] = "1.0"
	if tc.SchedulingClass != "" {
		labels[schedulingClassLabel] = tc.SchedulingClass
	}
	return labels
}

// reconcileNamespace creates the tenant namespace, or brings one that exists
// (rendered by the tenant chart before this controller owned it) in line
// with the context. Only the labels and the annotation the context decides,
// and the labels naming the claim, are written; everything else on the namespace is left alone. ready is
// false while the parent namespace is not there.
func (r *Reconciler) reconcileNamespace(ctx context.Context, claim *internalv1alpha1.TenantClaim, namespace string, tc internalv1alpha1.TenantContext) (*corev1.Namespace, bool, error) {
	parent := claim.Namespace
	parentNS := &corev1.Namespace{}
	if err := r.Get(ctx, client.ObjectKey{Name: parent}, parentNS); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	labels := namespaceLabels(namespace, tc)
	labels[internalv1alpha1.TenantClaimNamespaceLabel] = claim.Namespace
	labels[internalv1alpha1.TenantClaimNameLabel] = claim.Name
	allowed := strings.Join(tc.AllowedSchedulingClasses, ",")
	// A child namespace goes with its parent's, as it did when the chart
	// rendered it.
	owner := metav1.OwnerReference{APIVersion: "v1", Kind: "Namespace", Name: parent, UID: parentNS.UID, Controller: ptrTo(true), BlockOwnerDeletion: ptrTo(true)}

	ns := &corev1.Namespace{}
	err := r.Get(ctx, client.ObjectKey{Name: namespace}, ns)
	if apierrors.IsNotFound(err) {
		ns = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace, Labels: labels, OwnerReferences: []metav1.OwnerReference{owner}}}
		if allowed != "" {
			ns.Annotations = map[string]string{allowedSchedulingClassAnno: allowed}
		}
		if err := r.Create(ctx, ns); err != nil {
			return nil, false, fmt.Errorf("create namespace %s: %w", namespace, err)
		}
		return ns, true, nil
	}
	if err != nil {
		return nil, false, err
	}
	if !ns.DeletionTimestamp.IsZero() {
		return ns, false, nil
	}

	before := ns.DeepCopy()
	if ns.Labels == nil {
		ns.Labels = map[string]string{}
	}
	for k, v := range labels {
		ns.Labels[k] = v
	}
	if _, set := labels[schedulingClassLabel]; !set {
		delete(ns.Labels, schedulingClassLabel)
	}
	if allowed != "" {
		if ns.Annotations == nil {
			ns.Annotations = map[string]string{}
		}
		ns.Annotations[allowedSchedulingClassAnno] = allowed
	} else {
		delete(ns.Annotations, allowedSchedulingClassAnno)
	}
	if !hasNamespaceOwner(ns, parent) {
		ns.OwnerReferences = append(ns.OwnerReferences, owner)
	}
	if equality.Semantic.DeepEqual(before.ObjectMeta, ns.ObjectMeta) {
		return ns, true, nil
	}
	if err := r.Patch(ctx, ns, client.MergeFrom(before)); err != nil {
		return nil, false, fmt.Errorf("update namespace %s: %w", namespace, err)
	}
	return ns, true, nil
}

func hasNamespaceOwner(ns *corev1.Namespace, parent string) bool {
	for _, o := range ns.OwnerReferences {
		if o.Kind == "Namespace" && o.Name == parent {
			return true
		}
	}
	return false
}

func ptrTo[T any](v T) *T { return &v }

// namespaceValues is the _namespace a tenant's releases read from its
// cozystack-values Secret.
func namespaceValues(tc internalv1alpha1.TenantContext, values tenantValues, root bool) map[string]any {
	out := map[string]any{
		"etcd":       tc.Etcd,
		"ingress":    tc.Ingress,
		"gateway":    tc.Gateway,
		"monitoring": tc.Monitoring,
		"seaweedfs":  tc.SeaweedFS,
		"host":       tc.Host,
	}
	// The shared-central tracing: an opted-in tenant with its own
	// Monitoring, never tenant-root, which hosts the shared store. The
	// tenant chart's egress policies read the same condition.
	if !root && truthy(values["tracingCentral"]) && truthy(values["monitoring"]) {
		out["tracingCentral"] = true
	}
	if tc.SchedulingClass != "" {
		out["schedulingClass"] = tc.SchedulingClass
	}
	if len(tc.AllowedSchedulingClasses) > 0 {
		classes := make([]any, 0, len(tc.AllowedSchedulingClasses))
		for _, c := range tc.AllowedSchedulingClasses {
			classes = append(classes, c)
		}
		out["allowedSchedulingClasses"] = classes
	}
	if tc.VGPU {
		out["vgpu"] = true
	}
	return out
}

// readValues decodes the values.yaml of a cozystack-values Secret.
func readValues(secret *corev1.Secret) (map[string]any, error) {
	out := map[string]any{}
	if err := yaml.Unmarshal(secret.Data[valuesKey], &out); err != nil {
		return nil, fmt.Errorf("read %s/%s: %w", secret.Namespace, secret.Name, err)
	}
	return out, nil
}

// reconcileValuesSecret writes the cozystack-values Secret of the tenant
// namespace, which every release there reads: _cluster as the parent's, and
// _namespace from the tenant's context. A Secret whose content already says
// the same is left as it is, byte for byte, so taking over one the tenant
// chart wrote does not touch the releases watching it. ready is false while
// the parent's Secret is not there.
func (r *Reconciler) reconcileValuesSecret(ctx context.Context, parent, namespace string, tc internalv1alpha1.TenantContext, values tenantValues) (bool, error) {
	parentSecret := &corev1.Secret{}
	if err := r.reader().Get(ctx, client.ObjectKey{Namespace: parent, Name: valuesSecret}, parentSecret); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	parentValues, err := readValues(parentSecret)
	if err != nil {
		return false, err
	}
	cluster, _ := parentValues["_cluster"].(map[string]any)
	if cluster == nil {
		cluster = map[string]any{}
	}
	desired := map[string]any{
		"_cluster":   cluster,
		"_namespace": namespaceValues(tc, values, false),
	}

	secret := &corev1.Secret{}
	err = r.reader().Get(ctx, client.ObjectKey{Namespace: namespace, Name: valuesSecret}, secret)
	if err != nil && !apierrors.IsNotFound(err) {
		return false, err
	}
	exists := err == nil
	if exists {
		current, err := readValues(secret)
		if err == nil && sameJSON(current, desired) && secret.Labels[fluxWatchLabel] == "Enabled" {
			return true, nil
		}
	}
	data, err := yaml.Marshal(desired)
	if err != nil {
		return false, err
	}
	if !exists {
		secret = &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: valuesSecret, Labels: map[string]string{fluxWatchLabel: "Enabled"}},
			Type:       corev1.SecretTypeOpaque,
			Data:       map[string][]byte{valuesKey: data},
		}
		if err := r.Create(ctx, secret); err != nil {
			return false, fmt.Errorf("create %s/%s: %w", namespace, valuesSecret, err)
		}
		return true, nil
	}
	before := secret.DeepCopy()
	if secret.Labels == nil {
		secret.Labels = map[string]string{}
	}
	secret.Labels[fluxWatchLabel] = "Enabled"
	if secret.Data == nil {
		secret.Data = map[string][]byte{}
	}
	secret.Data[valuesKey] = data
	if err := r.Patch(ctx, secret, client.MergeFrom(before)); err != nil {
		return false, fmt.Errorf("update %s/%s: %w", namespace, valuesSecret, err)
	}
	return true, nil
}

// fluxWatchLabel makes helm-controller reconcile the releases reading a
// Secret when it changes.
const fluxWatchLabel = "reconcile.fluxcd.io/watch"

// sameJSON compares two decoded documents as JSON, so a YAML integer and a
// JSON number of the same value are equal.
func sameJSON(a, b any) bool {
	ra, errA := json.Marshal(a)
	rb, errB := json.Marshal(b)
	if errA != nil || errB != nil {
		return false
	}
	var na, nb any
	if json.Unmarshal(ra, &na) != nil || json.Unmarshal(rb, &nb) != nil {
		return false
	}
	return equality.Semantic.DeepEqual(na, nb)
}
