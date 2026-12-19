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
	"k8s.io/apimachinery/pkg/runtime"
)

// WorkerClassSpec names the providers of a tenant worker pool and carries
// each provider's configuration in that provider's own format. The CRD
// checks no configuration: every provider ships an admission policy for
// its own.
type WorkerClassSpec struct {
	// BootstrapProvider joins a worker to its tenant control plane, such as
	// talos.
	// +required
	// +kubebuilder:validation:MinLength=1
	BootstrapProvider string `json:"bootstrapProvider"`

	// +optional
	// +kubebuilder:pruning:PreserveUnknownFields
	BootstrapConfig *runtime.RawExtension `json:"bootstrapConfig,omitempty"`

	// InfrastructureProvider is the substrate the class serves, with the
	// values a pool's substrate takes, such as kubevirt or proxmox.
	// +required
	// +kubebuilder:validation:MinLength=1
	InfrastructureProvider string `json:"infrastructureProvider"`

	// +optional
	// +kubebuilder:pruning:PreserveUnknownFields
	InfrastructureConfig *runtime.RawExtension `json:"infrastructureConfig,omitempty"`
}

// WorkerClass is the OS profile of the tenant worker pools that name it.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:metadata:annotations="helm.sh/resource-policy=keep"
// +kubebuilder:printcolumn:name="Bootstrap",type="string",JSONPath=".spec.bootstrapProvider"
// +kubebuilder:printcolumn:name="Infrastructure",type="string",JSONPath=".spec.infrastructureProvider"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"
type WorkerClass struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +required
	Spec WorkerClassSpec `json:"spec"`
}

// +kubebuilder:object:root=true
type WorkerClassList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []WorkerClass `json:"items"`
}

func init() {
	SchemeBuilder.Register(&WorkerClass{}, &WorkerClassList{})
}
