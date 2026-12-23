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

// Package tenantclaim binds TenantClaims to TenantAllocations and reconciles
// the tenant each bound claim describes: the tenant release in the parent
// namespace and the module releases (Monitoring first) in the tenant's own.
package tenantclaim

import (
	"fmt"

	"k8s.io/apimachinery/pkg/util/validation"
)

const (
	// RootNamespace is the namespace of the root tenant. Its children are
	// named "tenant-<suffix>", every other tenant's "<parent>-<suffix>".
	RootNamespace = "tenant-root"

	// ReleasePrefix is the prefix of a tenant release's name: the release of
	// claim <name> is "tenant-<name>" in the claim's namespace.
	ReleasePrefix = "tenant-"

	// NamespaceValue is the reserved value through which the tenant chart
	// learns the namespace it renders. Reserved ("_") keys are refused in
	// Application specs and filtered out of them, so a tenant cannot set it.
	NamespaceValue = "_tenantNamespace"

	// randomSuffixLength is the length of the suffix the API server appends
	// to a generateName (k8s.io/apiserver/pkg/storage/names).
	randomSuffixLength = 5

	// maxGenerateNamePrefix is the longest prefix the API server keeps
	// intact: a longer one is truncated so that prefix plus suffix fits in
	// a DNS label, which would cut the parent's name and break every reader
	// that recovers the parent from a namespace name.
	maxGenerateNamePrefix = validation.DNS1123LabelMaxLength - randomSuffixLength
)

// GenerateNamePrefix is the generateName of a new allocation for a claim in
// parentNamespace. The random suffix the API server appends carries no
// dashes, so the parent stays recoverable by cutting the last segment, as for
// the namespaces tenants were given before allocations existed.
func GenerateNamePrefix(parentNamespace string) (string, error) {
	prefix := parentNamespace + "-"
	if parentNamespace == RootNamespace {
		prefix = ReleasePrefix
	}
	if len(prefix) > maxGenerateNamePrefix {
		return "", fmt.Errorf("parent namespace %q is too long to name a child tenant namespace: %d characters, at most %d", parentNamespace, len(parentNamespace), maxGenerateNamePrefix-1)
	}
	return prefix, nil
}

// ReleaseName is the name of the tenant release for the claim named name.
func ReleaseName(claimName string) string {
	return ReleasePrefix + claimName
}

// ParentOf is the parent namespace recorded on the allocation of a claim in
// claimNamespace bound to allocationName: the claim's namespace, except for
// the root tenant, whose claim lives in its own namespace and has no parent.
func ParentOf(claimNamespace, allocationName string) string {
	if claimNamespace == allocationName {
		return ""
	}
	return claimNamespace
}
