/*
Copyright 2024 The Cozystack Authors.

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

package validation

import (
	k8svalidation "k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

// TenantKind is the Application.Kind string that gates the tenant-specific
// name rules below. It must stay in sync with the `kind` field of the tenant
// ApplicationDefinition (packages/system/tenant-rd/cozyrds/tenant.yaml) which
// is the upstream source the aggregated API reads at startup via
// config.Application.Kind.
const TenantKind = "Tenant"

// ValidateApplicationName validates that an Application name is acceptable for
// the given kind. All applications must conform to DNS-1035 because their
// names are used to create Kubernetes resources (Services, Namespaces, etc.)
// that require DNS-1035 compliance. Tenant names follow the same rule: the
// tenant namespace is allocated by cozystack-controller rather than derived
// from the name, so a tenant name may carry dashes.
// Note: length validation is handled separately by validateNameLength in the
// REST handler, which computes dynamic limits based on Helm release prefix.
func ValidateApplicationName(name, kindName string, fldPath *field.Path) field.ErrorList {
	allErrs := field.ErrorList{}

	if len(name) == 0 {
		allErrs = append(allErrs, field.Required(fldPath, "name is required"))
		return allErrs
	}

	for _, msg := range k8svalidation.IsDNS1035Label(name) {
		allErrs = append(allErrs, field.Invalid(fldPath, name, msg))
	}

	return allErrs
}
