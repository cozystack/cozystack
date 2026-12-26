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

package observabilityproxy

import (
	"errors"
	"fmt"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/validation"
	corev1listers "k8s.io/client-go/listers/core/v1"
)

// monitoringLabel is the label the tenant chart sets on every tenant
// namespace and the collectors route by
// (packages/system/monitoring-agents/templates/_tenant-log-routes.tpl). It
// names the tenant itself when it runs Monitoring, otherwise the nearest
// ancestor below the root tenant that does, otherwise the root tenant.
const monitoringLabel = "namespace.cozystack.io/monitoring"

// ErrNoStore is the answer for a tenant namespace whose logs and metrics no
// store of its tenant holds. The root tenant's stores keep only the copies
// the platform reads, so they are not read in its stead, except for the
// series of the namespace's VMs (vmScope).
var ErrNoStore = errors.New("project has no telemetry store")

// StoreResolver maps a namespace to the tenant namespace whose stores hold
// its logs, and its metrics where those are routed by the same label, by
// the same rule the collectors write with.
type StoreResolver struct {
	namespaces corev1listers.NamespaceLister
	synced     func() bool
	root       string
}

// NewStoreResolver reads namespaces from a cache that synced reports as
// filled.
func NewStoreResolver(namespaces corev1listers.NamespaceLister, synced func() bool, rootTenant string) *StoreResolver {
	return &StoreResolver{namespaces: namespaces, synced: synced, root: rootTenant}
}

// Resolve answers ErrNoStore for a tenant namespace with no store of its
// own and no ancestor below the root tenant that has one; what of it may
// still be read from the root tenant's stores is up to the caller. It
// answers the root tenant for the root tenant's own namespace, for a
// namespace without the label (the platform's), and for a namespace that
// no longer exists, because its label went with it. Lines it wrote while
// routed to another tenant's store are not found there; reading them needs
// routing history the proxy does not keep.
func (r *StoreResolver) Resolve(namespace string) (string, error) {
	// Before the first list every namespace looks gone, which would send
	// a labeled one to the root store; readiness alone does not stop a
	// client that addresses the pod directly.
	if !r.synced() {
		return "", errors.New("namespace cache not synced")
	}
	ns, err := r.namespaces.Get(namespace)
	if apierrors.IsNotFound(err) {
		return r.root, nil
	}
	if err != nil {
		return "", err
	}
	target, tenant := ns.Labels[monitoringLabel]
	if !tenant || namespace == r.root {
		return r.root, nil
	}
	if target != namespace && (target == "" || target == r.root) {
		return "", ErrNoStore
	}
	// The value becomes a DNS name; a dot in it would address a host in
	// some other namespace.
	if errs := validation.IsDNS1123Label(target); len(errs) > 0 {
		return "", fmt.Errorf("namespace %s: invalid %s label %q: %s", namespace, monitoringLabel, target, strings.Join(errs, "; "))
	}
	return target, nil
}
