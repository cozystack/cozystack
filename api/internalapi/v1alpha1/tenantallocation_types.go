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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

const (
	// TenantClaimNamespaceLabel and TenantClaimNameLabel on a TenantAllocation
	// name its claim, so the binding controller finds an allocation it created
	// before it could record the binding on the claim.
	TenantClaimNamespaceLabel = "internal.cozystack.io/tenantclaim-namespace"
	TenantClaimNameLabel      = "internal.cozystack.io/tenantclaim-name"

	// TenantNamespaceLabel on a tenant HelmRelease names the namespace of the
	// tenant it renders. Readers that need a tenant's namespace from its
	// release read it here instead of deriving it from the release name.
	TenantNamespaceLabel = "internal.cozystack.io/tenant-namespace"
)

// TenantAllocationPhase is the phase of a TenantAllocation.
// +kubebuilder:validation:Enum=Available;Bound;Released
type TenantAllocationPhase string

const (
	// TenantAllocationAvailable means the allocation is not bound yet.
	TenantAllocationAvailable TenantAllocationPhase = "Available"
	// TenantAllocationBound means the claim in spec.claimRef is bound to it.
	TenantAllocationBound TenantAllocationPhase = "Bound"
	// TenantAllocationReleased means its claim is gone; the allocation is
	// deleted next.
	TenantAllocationReleased TenantAllocationPhase = "Released"
)

// TenantClaimReference points at the TenantClaim an allocation is bound to.
type TenantClaimReference struct {
	// Namespace of the claim, which is the parent tenant's namespace.
	// +required
	Namespace string `json:"namespace"`
	// Name of the claim, which is the tenant name.
	// +required
	Name string `json:"name"`
	// UID of the claim, so a claim recreated under the same name is not bound
	// to its predecessor's allocation.
	// +optional
	UID types.UID `json:"uid,omitempty"`
}

// TenantAllocationSpec describes the binding of a tenant namespace.
type TenantAllocationSpec struct {
	// Parent is the namespace of the parent tenant; empty for tenant-root.
	// +optional
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="parent is immutable"
	Parent string `json:"parent,omitempty"`

	// ClaimRef is the TenantClaim this allocation is bound to.
	// +required
	ClaimRef TenantClaimReference `json:"claimRef"`
}

// TenantAllocationStatus reports the phase of the allocation.
type TenantAllocationStatus struct {
	// Phase of the allocation.
	// +optional
	Phase TenantAllocationPhase `json:"phase,omitempty"`

	// Conditions of the allocation.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=talloc
// +kubebuilder:printcolumn:name="Phase",type="string",JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="Parent",type="string",JSONPath=".spec.parent"
// +kubebuilder:printcolumn:name="Claim",type="string",JSONPath=".spec.claimRef.name"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// TenantAllocation is the cluster-wide record that a tenant namespace is taken.
// Its name is the namespace. New allocations take a random name derived from
// the parent namespace (generateName "<parent>-"), so the hierarchy can still
// be read from namespace names while tenant names are free to carry dashes.
type TenantAllocation struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   TenantAllocationSpec   `json:"spec,omitempty"`
	Status TenantAllocationStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// TenantAllocationList contains a list of TenantAllocation.
type TenantAllocationList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []TenantAllocation `json:"items"`
}

func init() {
	SchemeBuilder.Register(&TenantAllocation{}, &TenantAllocationList{})
}
