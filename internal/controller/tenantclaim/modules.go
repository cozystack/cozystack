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
	"time"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	internalv1alpha1 "github.com/cozystack/cozystack/api/internalapi/v1alpha1"
)

const (
	// TenantModuleLabel marks a module release; the TenantModule API and the
	// apps API recognise module releases by it.
	TenantModuleLabel = "internal.cozystack.io/tenantmodule"
	// ModuleOwnerLabel names the allocation (the tenant namespace) whose
	// claim a module release is reconciled from.
	ModuleOwnerLabel = "internal.cozystack.io/tenantmodule-owner"

	appKindLabel  = "apps.cozystack.io/application.kind"
	appGroupLabel = "apps.cozystack.io/application.group"
	appNameLabel  = "apps.cozystack.io/application.name"
	shardLabel    = "sharding.fluxcd.io/key"
	appsGroup     = "apps.cozystack.io"
	valuesSecret  = "cozystack-values"
	modulesKey    = "modules"
)

// Module is a tenant module reconciled from a TenantClaim. The claim's
// boolean Key turns it on, and modules.<Key> carries the values of its
// release, so a module is enabled and configured in the same write.
type Module struct {
	// Key is the Tenant field that enables the module and the key under
	// modules that configures it.
	Key string
	// Kind is the apps.cozystack.io kind the module release is visible as.
	Kind string
	// Release is the name of the module release in the tenant namespace.
	Release string
	// Chart is the ExternalArtifact in cozy-system holding the module chart.
	Chart string
	// DependsOn are the releases the module release waits for.
	DependsOn []helmv2.DependencyReference
	// Values derives the values of the module release from the module
	// settings of the tenant, and refuses settings the module cannot take.
	// The logic a module chart used to carry in its templates lives here,
	// so the chart is left with rendering. Nil passes the settings through.
	Values func(settings map[string]any) (map[string]any, error)
	// Cleanup deletes what the uninstalled module release leaves behind in
	// the tenant namespace. A module with one holds its release with
	// CleanupFinalizer until it has run.
	Cleanup func(ctx context.Context, reader client.Reader, c client.Writer, namespace string) error
	// Children are the releases the module release renders in the tenant
	// namespace. Flux uninstalls them after the module release is gone, and
	// what they own (a Certificate, a StatefulSet) would recreate or still
	// hold what the cleanup deletes, so the cleanup waits for them.
	Children []string
}

// Modules are the modules this controller reconciles. The tenant chart keeps
// rendering the rest until they move here the same way.
var Modules = []Module{
	{
		Key:     "monitoring",
		Kind:    "Monitoring",
		Release: "monitoring",
		Chart:   "cozystack-monitoring-application-default-monitoring",
		// The monitoring-system child creates VM* resources guarded by the
		// victoria-metrics-operator webhook (failurePolicy: Fail); gating on
		// the operator avoids an install failure on a cold start.
		DependsOn: []helmv2.DependencyReference{{Name: "victoria-metrics-operator", Namespace: "cozy-victoria-metrics-operator"}},
		Values:    monitoringReleaseValues,
		Cleanup:   monitoringCleanup,
		Children:  []string{"monitoring-system"},
	},
}

// ModuleKinds are the apps.cozystack.io kinds configured through the Tenant.
func ModuleKinds() map[string]Module {
	kinds := make(map[string]Module, len(Modules))
	for _, m := range Modules {
		kinds[m.Kind] = m
	}
	return kinds
}

// tenantValues is a claim's values decoded into a map.
type tenantValues map[string]any

func decodeValues(raw *apiextensionsv1.JSON) (tenantValues, error) {
	values := tenantValues{}
	if raw == nil || len(raw.Raw) == 0 {
		return values, nil
	}
	if err := json.Unmarshal(raw.Raw, &values); err != nil {
		return nil, fmt.Errorf("decode tenant values: %w", err)
	}
	if values == nil {
		values = tenantValues{}
	}
	return values, nil
}

// enabled reports whether the module's boolean is true.
func (v tenantValues) enabled(m Module) bool {
	on, _ := v[m.Key].(bool)
	return on
}

// moduleValues returns the values of the module release, derived from
// modules.<key> by the module.
func (v tenantValues) moduleValues(m Module) (*apiextensionsv1.JSON, error) {
	modules, _ := v[modulesKey].(map[string]any)
	settings := map[string]any{}
	if raw, ok := modules[m.Key]; ok && raw != nil {
		object, isMap := raw.(map[string]any)
		if !isMap {
			return nil, fmt.Errorf("modules.%s must be an object", m.Key)
		}
		settings = object
	}
	values, err := m.DeriveValues(settings)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(values)
	if err != nil {
		return nil, err
	}
	return &apiextensionsv1.JSON{Raw: raw}, nil
}

// DeriveValues returns the values of the module release for the settings.
func (m Module) DeriveValues(settings map[string]any) (map[string]any, error) {
	if m.Values == nil {
		return settings, nil
	}
	values, err := m.Values(settings)
	if err != nil {
		return nil, fmt.Errorf("modules.%s: %w", m.Key, err)
	}
	return values, nil
}

// releaseValues are the values of the tenant release: the claim's values
// without modules, which this controller hands to the module releases, plus
// the namespace the claim is bound to and the context of that namespace.
func (v tenantValues) releaseValues(namespace string, tc internalv1alpha1.TenantContext) (*apiextensionsv1.JSON, error) {
	out := make(map[string]any, len(v)+2)
	for k, val := range v {
		if k == modulesKey {
			continue
		}
		out[k] = val
	}
	out[NamespaceValue] = namespace
	ctx, err := contextValue(tc)
	if err != nil {
		return nil, err
	}
	out[ContextValue] = ctx
	raw, err := json.Marshal(out)
	if err != nil {
		return nil, err
	}
	return &apiextensionsv1.JSON{Raw: raw}, nil
}

// applyModuleRelease sets on hr everything this controller owns of a module
// release, leaving the rest (status, foreign labels and annotations) alone,
// so an existing release rendered by the tenant chart is taken over in place.
func applyModuleRelease(hr *helmv2.HelmRelease, m Module, allocation string, values *apiextensionsv1.JSON) {
	if hr.Labels == nil {
		hr.Labels = map[string]string{}
	}
	// The shard operator places a release on a shard by rewriting this
	// label; only a new release is seeded with the pool.
	hr.Labels[shardLabel] = valueOr(hr.Labels[shardLabel], "tenants")
	hr.Labels[TenantModuleLabel] = "true"
	hr.Labels[ModuleOwnerLabel] = allocation
	hr.Labels[appKindLabel] = m.Kind
	hr.Labels[appGroupLabel] = appsGroup
	hr.Labels[appNameLabel] = m.Release
	if m.Cleanup != nil {
		controllerutil.AddFinalizer(hr, CleanupFinalizer)
	}

	retry := metav1.Duration{Duration: 30 * time.Second}
	retries := -1
	hr.Spec.ChartRef = &helmv2.CrossNamespaceSourceReference{Kind: "ExternalArtifact", Name: m.Chart, Namespace: "cozy-system"}
	hr.Spec.Chart = nil
	hr.Spec.DependsOn = m.DependsOn
	hr.Spec.Interval = metav1.Duration{Duration: 5 * time.Minute}
	hr.Spec.Timeout = &metav1.Duration{Duration: 10 * time.Minute}
	// Install remediation is an uninstall, which the module cleanup used to
	// follow with deleting its storage; RetryOnFailure retries instead.
	// See packages/apps/tenant/templates/monitoring.yaml before this moved.
	hr.Spec.Install = &helmv2.Install{
		Strategy:    &helmv2.InstallStrategy{Name: string(helmv2.ActionStrategyRetryOnFailure), RetryInterval: &retry},
		Remediation: &helmv2.InstallRemediation{Retries: retries},
	}
	hr.Spec.Upgrade = &helmv2.Upgrade{
		Strategy:    &helmv2.UpgradeStrategy{Name: string(helmv2.ActionStrategyRetryOnFailure), RetryInterval: &retry},
		Remediation: &helmv2.UpgradeRemediation{Retries: retries},
	}
	hr.Spec.ValuesFrom = []helmv2.ValuesReference{{Kind: "Secret", Name: valuesSecret}}
	hr.Spec.Values = values
}
