// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// Tenant is a Cozystack tenant: a namespace of its own under its parent, the
// tenant's RBAC, quotas and network policies, and its modules (etcd, ingress,
// monitoring, ...). It is stored as a TenantClaim in the parent namespace and
// served here and, for compatibility, as tenants.apps.cozystack.io; both are
// views of the same claim, so a write through either is read through both.
type Tenant struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// Spec holds the tenant's settings, under the schema of the Tenant
	// application: the module switches (etcd, ingress, monitoring, ...),
	// their settings under modules.<module>, host, quotas and the rest.
	// +optional
	Spec *apiextensionsv1.JSON `json:"spec,omitempty"`

	// Status is the observed state of the tenant.
	// +optional
	Status TenantStatus `json:"status,omitempty"`
}

// TenantStatus is the observed state of a Tenant.
type TenantStatus struct {
	// Namespace is the tenant's namespace, allocated by cozystack-controller.
	// +optional
	Namespace string `json:"namespace,omitempty"`

	// Version is the version of the tenant chart last applied.
	// +optional
	Version string `json:"version,omitempty"`

	// Conditions are Bound (the namespace is allocated), Ready, Released,
	// ModulesReady and, while the tenant is being deleted, Deleting.
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// TenantList is a list of Tenants.
type TenantList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Tenant `json:"items"`
}
