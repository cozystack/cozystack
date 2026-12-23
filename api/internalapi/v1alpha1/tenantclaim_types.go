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

package v1alpha1

import (
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TenantClaimPhase is the binding phase of a TenantClaim.
// +kubebuilder:validation:Enum=Pending;Bound;Lost
type TenantClaimPhase string

const (
	// TenantClaimPending means no TenantAllocation is bound to the claim yet.
	TenantClaimPending TenantClaimPhase = "Pending"
	// TenantClaimBound means the claim is bound to the TenantAllocation named
	// in spec.allocationName.
	TenantClaimBound TenantClaimPhase = "Bound"
	// TenantClaimLost means spec.allocationName names an allocation that no
	// longer exists or is bound to another claim.
	TenantClaimLost TenantClaimPhase = "Lost"
)

// TenantClaimSpec is the request for a tenant, the way a PersistentVolumeClaim
// is the request for a volume. The apps.cozystack.io Tenant is a projection of
// this object: its spec is stored verbatim in values.
type TenantClaimSpec struct {
	// AllocationName is the TenantAllocation bound to this claim, which is also
	// the name of the tenant's namespace. The binding controller sets it once
	// and it never changes afterwards; a migration sets it up front for a
	// tenant that existed before allocations did.
	// +optional
	// +kubebuilder:validation:XValidation:rule="oldSelf == '' || self == oldSelf",message="allocationName is immutable once set"
	AllocationName string `json:"allocationName,omitempty"`

	// Values is the Tenant spec, as accepted and validated by the
	// apps.cozystack.io Tenant API.
	// +optional
	// +kubebuilder:pruning:PreserveUnknownFields
	// +kubebuilder:validation:Schemaless
	Values *apiextensionsv1.JSON `json:"values,omitempty"`
}

// TenantClaimStatus reports the binding and the state of the tenant.
type TenantClaimStatus struct {
	// Phase is the binding phase.
	// +optional
	Phase TenantClaimPhase `json:"phase,omitempty"`

	// Namespace is the namespace of the tenant, once bound.
	// +optional
	Namespace string `json:"namespace,omitempty"`

	// Version is the chart version the tenant release last attempted.
	// +optional
	Version string `json:"version,omitempty"`

	// ObservedGeneration is the claim generation the status describes.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Conditions mirror the state of the tenant: Bound, and Ready/Released
	// copied from the tenant release.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=tclaim
// +kubebuilder:printcolumn:name="Phase",type="string",JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="TenantAllocation",type="string",JSONPath=".spec.allocationName"
// +kubebuilder:printcolumn:name="Ready",type="string",JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// TenantClaim is the platform-internal record of a tenant request. It lives in
// the parent tenant's namespace, so etcd keeps tenant names unique per parent.
// The cozystack-controller binds it to a cluster-scoped TenantAllocation and
// reconciles the tenant from it.
type TenantClaim struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   TenantClaimSpec   `json:"spec,omitempty"`
	Status TenantClaimStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// TenantClaimList contains a list of TenantClaim.
type TenantClaimList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []TenantClaim `json:"items"`
}

func init() {
	SchemeBuilder.Register(&TenantClaim{}, &TenantClaimList{})
}
