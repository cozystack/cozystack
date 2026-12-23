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
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	"github.com/fluxcd/pkg/apis/kustomize"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
	// AlwaysOn modules have no switch: every tenant gets one.
	AlwaysOn bool
	// RetryOnFailure is set on releases whose install remediation would
	// destroy something that does not come back. Install remediation is an
	// uninstall in every case Flux offers, and the uninstall runs the module
	// chart's cleanup Job: etcd and SeaweedFS lose their data, Monitoring its
	// storage, the gateway its ACME account. RetryOnFailure keeps the
	// manifests applied and retries instead; both actions carry it because
	// the retry of a failed install is performed as an upgrade.
	RetryOnFailure bool
	// Timeout is the release timeout.
	Timeout time.Duration
	// Package is the cozystack.io Package that ships the module chart. A
	// module enabled without it is reported instead of rendered: its release
	// would point at an ExternalArtifact that never appears and retry forever.
	Package string
	// WaitStrategy and HealthCheckExprs replace kstatus for kinds whose
	// readiness depends on things outside the release.
	WaitStrategy     *helmv2.WaitStrategy
	HealthCheckExprs []kustomize.CustomHealthCheck
	// derived returns values the module release gets from Tenant fields
	// outside modules.<Key>; they override the same keys there.
	derived func(tenantValues) (map[string]any, error)
}

// vmOperator is what releases creating VMPodScrape or other VM* resources
// wait for: the victoria-metrics-operator admission webhook (failurePolicy:
// Fail) is briefly unavailable on a cold install, so gating on its release
// avoids an install failure.
var vmOperator = []helmv2.DependencyReference{{Name: "victoria-metrics-operator", Namespace: "cozy-victoria-metrics-operator"}}

// Modules are the modules this controller reconciles, rendered as the tenant
// chart rendered them before they moved here.
var Modules = []Module{
	{
		Key: "etcd", Kind: "Etcd", Release: "etcd",
		Chart:          "cozystack-etcd-application-default-etcd",
		DependsOn:      vmOperator,
		RetryOnFailure: true,
		// The datastore of the tenant's control planes converges slowly.
		Timeout: 30 * time.Minute,
	},
	{
		Key: "ingress", Kind: "Ingress", Release: "ingress",
		Chart:     "cozystack-ingress-application-default-ingress",
		DependsOn: vmOperator,
		Timeout:   10 * time.Minute,
	},
	{
		Key: "info", Kind: "Info", Release: "info",
		Chart:    "cozystack-info-application-default-info",
		AlwaysOn: true,
		Timeout:  10 * time.Minute,
	},
	{
		Key: "monitoring", Kind: "Monitoring", Release: "monitoring",
		Chart:          "cozystack-monitoring-application-default-monitoring",
		DependsOn:      vmOperator,
		RetryOnFailure: true,
		Timeout:        10 * time.Minute,
	},
	{
		Key: "seaweedfs", Kind: "SeaweedFS", Release: "seaweedfs",
		Chart:          "cozystack-seaweedfs-application-default-seaweedfs",
		RetryOnFailure: true,
		Timeout:        10 * time.Minute,
	},
	{
		Key: "gateway", Kind: "Gateway", Release: "gateway",
		Chart:          "cozystack-gateway-application-default-gateway",
		RetryOnFailure: true,
		Timeout:        10 * time.Minute,
		// Listener certificates depend on ACME or DNS and, under HTTP-01, on
		// routes other releases own, so the TenantGateway sits at
		// Ready=False while any of them is pending. The expression replaces
		// kstatus for this kind only; Flux still waits for the controller to
		// observe the current spec. The strategy is pinned because
		// expressions are read only under poller.
		WaitStrategy:     &helmv2.WaitStrategy{Name: helmv2.WaitStrategyPoller},
		HealthCheckExprs: []kustomize.CustomHealthCheck{{APIVersion: "gateway.cozystack.io/v1alpha1", Kind: "TenantGateway", HealthCheckExpressions: kustomize.HealthCheckExpressions{Current: "true"}}},
		derived:          gatewayValues,
	},
	{
		Key: "computeplane", Kind: "ComputePlane", Release: "computeplane",
		// No spec.releaseName: the release name must equal the object name,
		// as in every other module.
		Chart:   "cozystack-computeplane-application-kubevirt-computeplane",
		Timeout: 10 * time.Minute,
		// The package ships in the iaas bundle while the switch arrives with
		// the tenant in the system bundle, and bundles are independent.
		Package: "cozystack.computeplane-application",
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

// enabled reports whether the module is on: its boolean is true, or it has
// no switch.
func (v tenantValues) enabled(m Module) bool {
	return ModuleEnabled(v, m)
}

// ModuleEnabled reports whether a Tenant with these values has the module on.
func ModuleEnabled(values map[string]any, m Module) bool {
	if m.AlwaysOn {
		return true
	}
	on, _ := values[m.Key].(bool)
	return on
}

// moduleValues returns the values of the module release, nil when there are
// none: modules.<key>, with what the module derives from other Tenant fields
// on top. Settings holding a reserved key are refused.
func (v tenantValues) moduleValues(m Module) (*apiextensionsv1.JSON, error) {
	values := map[string]any{}
	modules, _ := v[modulesKey].(map[string]any)
	if own, ok := modules[m.Key]; ok && own != nil {
		obj, isMap := own.(map[string]any)
		if !isMap {
			return nil, fmt.Errorf("modules.%s must be an object", m.Key)
		}
		for k, val := range obj {
			if IsReservedKey(k) {
				return nil, fmt.Errorf("modules.%s.%s is reserved (keys starting with '_' are not allowed)", m.Key, k)
			}
			values[k] = val
		}
	}
	if m.derived != nil {
		extra, err := m.derived(v)
		if err != nil {
			return nil, err
		}
		for k, val := range extra {
			values[k] = val
		}
	}
	if len(values) == 0 {
		return nil, nil
	}
	raw, err := json.Marshal(values)
	if err != nil {
		return nil, err
	}
	return &apiextensionsv1.JSON{Raw: raw}, nil
}

// IsReservedKey reports whether a top-level values key belongs to the
// platform, which sets such keys through the cozystack-values Secret.
func IsReservedKey(key string) bool { return strings.HasPrefix(key, "_") }

// annotationKey is the Gateway API AnnotationKey form a tlsOptions key must
// take: it lands in the gateway release's values and from there on listeners.
var annotationKey = regexp.MustCompile(`^(([A-Za-z0-9][-A-Za-z0-9_.]*)?[A-Za-z0-9]/)?([A-Za-z0-9][-A-Za-z0-9_.]{0,61})?[A-Za-z0-9]$`)

// ValidateTLSOptionKey reports whether k is a valid tlsOptions key.
func ValidateTLSOptionKey(k string) error {
	if len(k) > 253 || !annotationKey.MatchString(k) {
		return fmt.Errorf("tlsOptions key %q is not a Gateway API annotation key (domain/name)", k)
	}
	return nil
}

// gatewayValues are the gateway release values a tenant chooses through its
// own fields: a GatewayClass and TLS options. Set only when chosen, so a
// tenant that does not choose one leaves the gateway chart reading the
// platform default.
func gatewayValues(v tenantValues) (map[string]any, error) {
	out := map[string]any{}
	if truthy(v["gatewayClass"]) {
		out["gatewayClassName"] = fmt.Sprint(v["gatewayClass"])
	}
	if opts, ok := v["tlsOptions"].(map[string]any); ok && len(opts) > 0 {
		keys := make([]string, 0, len(opts))
		for k := range opts {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		tls := make(map[string]any, len(opts))
		for _, k := range keys {
			if err := ValidateTLSOptionKey(k); err != nil {
				return nil, err
			}
			tls[k] = fmt.Sprint(opts[k])
		}
		out["tlsOptions"] = tls
	}
	return out, nil
}

// releaseValues are the values of the tenant release: the claim's values
// without modules, which this controller hands to the module releases, plus
// the namespace the claim is bound to.
func (v tenantValues) releaseValues(namespace string) (*apiextensionsv1.JSON, error) {
	out := make(map[string]any, len(v)+1)
	for k, val := range v {
		if k == modulesKey {
			continue
		}
		out[k] = val
	}
	out[NamespaceValue] = namespace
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

	retries := -1
	hr.Spec.ChartRef = &helmv2.CrossNamespaceSourceReference{Kind: "ExternalArtifact", Name: m.Chart, Namespace: "cozy-system"}
	hr.Spec.Chart = nil
	hr.Spec.DependsOn = m.DependsOn
	hr.Spec.Interval = metav1.Duration{Duration: 5 * time.Minute}
	hr.Spec.Timeout = &metav1.Duration{Duration: m.Timeout}
	hr.Spec.Install = &helmv2.Install{Remediation: &helmv2.InstallRemediation{Retries: retries}}
	hr.Spec.Upgrade = &helmv2.Upgrade{Remediation: &helmv2.UpgradeRemediation{Retries: retries}}
	if m.RetryOnFailure {
		retry := metav1.Duration{Duration: 30 * time.Second}
		hr.Spec.Install.Strategy = &helmv2.InstallStrategy{Name: string(helmv2.ActionStrategyRetryOnFailure), RetryInterval: &retry}
		hr.Spec.Upgrade.Strategy = &helmv2.UpgradeStrategy{Name: string(helmv2.ActionStrategyRetryOnFailure), RetryInterval: &retry}
	}
	hr.Spec.WaitStrategy = m.WaitStrategy
	hr.Spec.HealthCheckExprs = m.HealthCheckExprs
	hr.Spec.ValuesFrom = []helmv2.ValuesReference{{Kind: "Secret", Name: valuesSecret}}
	hr.Spec.Values = values
}
