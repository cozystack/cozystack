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

package encryptionkey

import (
	"context"
	"strings"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	appsv1alpha1 "github.com/cozystack/cozystack/pkg/apis/apps/v1alpha1"
	"github.com/cozystack/cozystack/pkg/encryptionkey"
)

const (
	tenantKind          = "Tenant"
	tenantReleasePrefix = "tenant-"
	rootNamespace       = "tenant-root"
)

// tenantNamespace is the namespace a Tenant's HelmRelease named release in
// namespace parent gives the tenant, as cozystack-api computes it.
func tenantNamespace(parent, release string) string {
	name := strings.TrimPrefix(release, tenantReleasePrefix)
	switch {
	case parent == rootNamespace && release == rootNamespace:
		return rootNamespace
	case parent == rootNamespace:
		return tenantReleasePrefix + name
	default:
		return parent + "-" + name
	}
}

func isTenantRelease(hr *helmv2.HelmRelease) bool {
	return hr.Labels[appsv1alpha1.ApplicationKindLabel] == tenantKind && strings.HasPrefix(hr.Name, tenantReleasePrefix)
}

// tenantOf finds the HelmRelease of the Tenant whose namespace is namespace,
// nil when it belongs to no Tenant.
func (r *Reconciler) tenantOf(ctx context.Context, namespace string) (*helmv2.HelmRelease, error) {
	list := &helmv2.HelmReleaseList{}
	if err := r.List(ctx, list, client.MatchingLabels{appsv1alpha1.ApplicationKindLabel: tenantKind}); err != nil {
		return nil, err
	}
	for i := range list.Items {
		hr := &list.Items[i]
		if isTenantRelease(hr) && hr.DeletionTimestamp.IsZero() && tenantNamespace(hr.Namespace, hr.Name) == namespace {
			return hr, nil
		}
	}
	return nil, nil
}

// settingsOf reads the encryption section of a Tenant's values.
func settingsOf(hr *helmv2.HelmRelease) (encryptionkey.Settings, error) {
	var raw []byte
	if hr.Spec.Values != nil {
		raw = hr.Spec.Values.Raw
	}
	return encryptionkey.SettingsFromValues(raw)
}

// keyOfRelease maps a Tenant's HelmRelease to the key of its namespace, so
// a change of its encryption values is applied at once.
func keyOfRelease(_ context.Context, o client.Object) []reconcile.Request {
	hr, ok := o.(*helmv2.HelmRelease)
	if !ok || !isTenantRelease(hr) {
		return nil
	}
	return requestFor(tenantNamespace(hr.Namespace, hr.Name))
}
