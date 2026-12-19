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

package gpu

import "strings"

// MaxVMIUnits bounds the GPUs that the className entries of one VM or worker
// pool hold together. It is an implementation safety limit, not a class
// capacity or tenant budget.
const MaxVMIUnits = 1024

const (
	// LabelNamespaceVGPU is the effective vGPU entitlement of a tenant
	// namespace: the tenant chart writes it on child tenants and
	// cozystack-basics on tenant-root. Only LabelValueTrue entitles.
	LabelNamespaceVGPU = "namespace.cozystack.io/vgpu"
	LabelValueTrue     = "true"

	// QuotaKeyDomain is the domain of every GPU budget key in a tenant's
	// resourceQuotas, after DRA's <class>.deviceclass.resource.k8s.io/devices.
	QuotaKeyDomain = "gpuclass.cozystack.io"
	// QuotaKeyTotal is the budget over every class; a class's own key is
	// model.ClassQuotaKey.
	QuotaKeyTotal = QuotaKeyDomain + "/devices"

	// LicenseSecretNamespace holds the hoster's license Secrets that
	// GPUClass.spec.license.secretName names.
	LicenseSecretNamespace = "cozy-system"
	// LabelGPUClass names the class of a license copy. The controller
	// touches only Secrets carrying it.
	LabelGPUClass = "cozystack.io/gpuclass"
	// LicenseTokenKey is the token key of the hoster's Secret and of each
	// copy; LicenseGriddConfKey is the copy's gridd.conf with the class's
	// FeatureType.
	LicenseTokenKey     = "client_configuration_token.tok"
	LicenseGriddConfKey = "gridd.conf"
)

// LicenseSecretName is the name of a class's license copy in an entitled
// namespace.
func LicenseSecretName(class string) string {
	return "gpuclass-" + class + "-license"
}

// LicenseSecretClass returns the class whose copy is named name.
func LicenseSecretClass(name string) (string, bool) {
	class, ok := strings.CutPrefix(name, "gpuclass-")
	if !ok {
		return "", false
	}
	class, ok = strings.CutSuffix(class, "-license")
	return class, ok && class != ""
}
