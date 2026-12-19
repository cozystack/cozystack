/*
Copyright 2025 The Cozystack Authors.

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

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// Bootstrap is the family that joins the worker to its tenant control plane.
// +kubebuilder:validation:Enum=talos;kairos
type Bootstrap string

const (
	BootstrapTalos  Bootstrap = "talos"
	BootstrapKairos Bootstrap = "kairos"
)

// WorkerImage identifies a Kairos container disk and the exact Kubernetes
// release its kubelet and kubeadm carry.
type WorkerImage struct {
	// +required
	// +kubebuilder:validation:Pattern=`^v[0-9]+\.[0-9]+\.[0-9]+$`
	KubernetesVersion string `json:"kubernetesVersion"`
	// Reference carries no scheme or pull credential.
	// +required
	// +kubebuilder:validation:MaxLength=512
	// +kubebuilder:validation:Pattern=`^((?:[a-zA-Z0-9]|[a-zA-Z0-9][a-zA-Z0-9-]*[a-zA-Z0-9])(?:\.(?:[a-zA-Z0-9]|[a-zA-Z0-9][a-zA-Z0-9-]*[a-zA-Z0-9]))*(?::[0-9]+)?|[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*)/[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*(?:/[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*)*(?::[\w][\w.-]{0,127})?@sha256:[0-9a-f]+$`
	// +kubebuilder:validation:XValidation:rule="self.matches('@sha256:[0-9a-f]{64}$')",message="reference must be pinned by sha256 digest"
	Reference string `json:"reference"`
}

// TalosSettings are the complete Talos configuration of a class's workers. A
// pool sets none of them, and no chart default fills one in, so the Talos
// settings a pool renders are what its class declares and a chart upgrade
// cannot change them. A chart upgrade that changes the templates the settings
// are rendered into still rolls the pool's workers.
//
// Admission checks the values a pool's image actually uses, not every field:
// a class generated for a pool may keep a value its image source supersedes.
type TalosSettings struct {
	// +required
	Version string `json:"version"`
	// +required
	SchematicID string `json:"schematicID"`
	// +required
	ImageFactoryURL string `json:"imageFactoryURL"`
	// An empty CA trusts only the system roots.
	// +optional
	ImageFactoryCA string `json:"imageFactoryCA,omitempty"`
	// The prefix of the installer image of every worker on the class,
	// whatever its image source.
	// +required
	// +kubebuilder:validation:Pattern=`^([A-Za-z0-9]|\[[0-9A-Fa-f:.]+\])[-A-Za-z0-9._:/@]*$`
	InstallerRepository string `json:"installerRepository"`
	// +optional
	// +kubebuilder:validation:MaxProperties=64
	RegistryMirrors map[string]RegistryMirror `json:"registryMirrors,omitempty"`
	// Kernel parameters written into the worker's machine configuration.
	// +optional
	// +kubebuilder:validation:MaxProperties=128
	Sysctls map[string]string `json:"sysctls,omitempty"`
}

type RegistryMirror struct {
	// +optional
	// +kubebuilder:validation:MaxItems=32
	Endpoints *[]string `json:"endpoints,omitempty"`
	// +optional
	SkipFallback *bool `json:"skipFallback,omitempty"`
	// +optional
	OverridePath *bool `json:"overridePath,omitempty"`
}

type KernelModule struct {
	// +required
	// +kubebuilder:validation:Pattern=`^[a-z0-9_-]+$`
	Name string `json:"name"`
	// Printable ASCII without spaces, quotes, backticks, backslashes or $,
	// as admission requires before the parameter reaches a shell.
	// +optional
	// +kubebuilder:validation:items:Pattern=`^[!#%&(-\[\]-_a-~]+$`
	Parameters []string `json:"parameters,omitempty"`
}

// FactorySource resolves its image from the effective Talos settings. It is
// not a declaration of fixed image bytes.
type FactorySource struct {
	// +optional
	Version string `json:"version,omitempty"`
	// +optional
	SchematicID string `json:"schematicID,omitempty"`
	// +optional
	ImageFactoryURL string `json:"imageFactoryURL,omitempty"`
}

// BuiltinSource identifies a fixed golden image, so its compatibility is
// explicit rather than following a later chart default.
type BuiltinSource struct {
	// +required
	// +kubebuilder:validation:Pattern=`^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9a-z.]+)?$`
	Version string `json:"version"`
	// +required
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	SchematicID string `json:"schematicID"`
}

// TalosImageSource selects one substrate image source.
// +kubebuilder:validation:XValidation:rule="!(has(self.factory) && has(self.builtin))",message="select only one of factory or builtin"
type TalosImageSource struct {
	// +optional
	Factory *FactorySource `json:"factory,omitempty"`
	// +optional
	Builtin *BuiltinSource `json:"builtin,omitempty"`
}

type KubeVirtSource struct {
	// +optional
	OSImage *TalosImageSource `json:"osImage,omitempty"`
}

type ProxmoxSource struct {
	// TemplateTags name the existing template, not an image import. On a Talos
	// class its Talos version and schematic are declared by the class's talos
	// fields; on a Kairos class it is the Kairos disk of image.kubernetesVersion.
	// +required
	// +kubebuilder:validation:MinItems=1
	TemplateTags []string `json:"templateTags"`
}

type Substrates struct {
	// +optional
	KubeVirt *KubeVirtSource `json:"kubevirt,omitempty"`
	// +optional
	Proxmox *ProxmoxSource `json:"proxmox,omitempty"`
}

// WorkerClassSpec is immutable: publish another class to change it.
// Generated class names hash the canonical JSON of this type, so a new field
// must be omitempty and the schema must declare no default, or every
// generated class gets another name.
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec is immutable; create a new WorkerClass"
// +kubebuilder:validation:XValidation:rule="self.bootstrap != 'talos' || (has(self.talos) && !has(self.image))",message="bootstrap talos requires talos and forbids image"
// +kubebuilder:validation:XValidation:rule="self.bootstrap != 'kairos' || (has(self.image) && !has(self.talos) && !has(self.kernelModules) && (!has(self.substrates) || !has(self.substrates.kubevirt)))",message="bootstrap kairos requires image and forbids talos, kernelModules and substrates.kubevirt"
type WorkerClassSpec struct {
	// +required
	Bootstrap Bootstrap `json:"bootstrap"`
	// +optional
	Image *WorkerImage `json:"image,omitempty"`
	// +optional
	Talos *TalosSettings `json:"talos,omitempty"`
	// Nil applies the automatic NVIDIA module rule to a pool with an NVIDIA
	// GPU; an empty list loads no module.
	// +optional
	KernelModules *[]KernelModule `json:"kernelModules,omitempty"`
	// +optional
	Substrates *Substrates `json:"substrates,omitempty"`
}

// WorkerClass is the complete OS profile of the worker pools that name it.
// Only the managed-Kubernetes package installs this kind and its controller.
// No class takes the names talos and kairos: a pool may request talos, which
// admission replaces with the platform's current class, and admission
// refuses kairos, for which the platform publishes no class.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:metadata:annotations="helm.sh/resource-policy=keep"
// +kubebuilder:validation:XValidation:rule="!(self.metadata.name in ['talos', 'kairos'])",message="talos is a family alias and kairos is reserved; neither is a class name"
// +kubebuilder:validation:XValidation:rule="!self.metadata.name.startsWith('talos-') && !self.metadata.name.startsWith('legacy-') && !self.metadata.name.startsWith('kairos-') || self.metadata.name.matches('^(talos-|legacy-|kairos-v[0-9]+-[0-9]+-)[0-9a-f]{40}$')",message="talos-, legacy- and kairos- are reserved for generated names with a forty-character content hash"
// +kubebuilder:printcolumn:name="Bootstrap",type="string",JSONPath=".spec.bootstrap"
// +kubebuilder:printcolumn:name="Talos",type="string",JSONPath=".spec.talos.version"
// +kubebuilder:printcolumn:name="Kubernetes",type="string",JSONPath=".spec.image.kubernetesVersion"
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
