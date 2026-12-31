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
)

// EndpointApplicationReference names the managed application whose endpoint
// is attached. All three fields are compared against the lineage labels the
// platform stamps on the application's objects.
type EndpointApplicationReference struct {
	// Group of the application's API.
	// +kubebuilder:default=apps.cozystack.io
	// +optional
	Group string `json:"group,omitempty"`

	// Kind of the application, e.g. Postgres.
	// +kubebuilder:validation:MinLength=1
	Kind string `json:"kind"`

	// Name of the application instance in this namespace.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
}

// LocalPortClaimReference names a cozyplane PortClaim (sdn.cozystack.io) in
// the attachment's namespace.
type LocalPortClaimReference struct {
	// Name of the PortClaim.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
}

// EndpointReference selects one endpoint of the application: a Service, or
// one address of one of its network interfaces.
// +kubebuilder:validation:XValidation:rule="has(self.serviceName) != has(self.portClaimRef)",message="exactly one of serviceName and portClaimRef must be set"
type EndpointReference struct {
	// ServiceName is a tenant-facing Service of the application, in the
	// attachment's namespace.
	// +kubebuilder:validation:MinLength=1
	// +optional
	ServiceName string `json:"serviceName,omitempty"`

	// PortClaimRef is a cozyplane PortClaim of the application: the claim of
	// an interface selects that interface's own address, and a claim with a
	// parentRef selects that further address. The claim must carry the
	// application's lineage labels and sit in a VPC of this namespace. The
	// address is bound one to one through a FloatingIP, so it needs method
	// WholeIP and a cluster that serves sdn.cozystack.io.
	// +optional
	PortClaimRef *LocalPortClaimReference `json:"portClaimRef,omitempty"`
}

// AddressFamily is the IP family an address claim requests.
// +kubebuilder:validation:Enum=IPv4;IPv6;Dual
type AddressFamily string

const (
	AddressFamilyIPv4 AddressFamily = "IPv4"
	AddressFamilyIPv6 AddressFamily = "IPv6"
	AddressFamilyDual AddressFamily = "Dual"
)

// ExposureMethod selects a VM datapath mode rendered through the cozy-proxy
// Service contract. The values are the vm-instance chart's externalMethod
// vocabulary.
// +kubebuilder:validation:Enum=WholeIP;PortList
type ExposureMethod string

const (
	ExposureMethodWholeIP  ExposureMethod = "WholeIP"
	ExposureMethodPortList ExposureMethod = "PortList"
)

// LoadBalancerAttachment attaches a dedicated address through one additive
// type: LoadBalancer Service that mirrors the endpoint Service.
//
// className, claimName and family select the address and are immutable:
// changing any of them could re-mint or release an address a client has
// allow-listed. ports, method and allowICMP only shape the rendered Service.
// +kubebuilder:validation:XValidation:rule="!(has(self.className) && has(self.claimName))",message="className and claimName are mutually exclusive"
// +kubebuilder:validation:XValidation:rule="has(self.className) == has(oldSelf.className) && (!has(self.className) || self.className == oldSelf.className)",message="className is immutable"
// +kubebuilder:validation:XValidation:rule="has(self.claimName) == has(oldSelf.claimName) && (!has(self.claimName) || self.claimName == oldSelf.claimName)",message="claimName is immutable"
// +kubebuilder:validation:XValidation:rule="has(self.family) == has(oldSelf.family) && (!has(self.family) || self.family == oldSelf.family)",message="family is immutable"
// +kubebuilder:validation:XValidation:rule="!has(self.allowICMP) || (has(self.method) && self.method == 'PortList')",message="allowICMP applies to method PortList only"
// +kubebuilder:validation:XValidation:rule="!(has(self.method) && self.method == 'PortList') || (has(self.ports) && size(self.ports) > 0)",message="method PortList requires ports"
type LoadBalancerAttachment struct {
	// ClassName mints a fresh IPAddressClaim from this IPAddressClass. Empty
	// with no claimName mints from the default class.
	// +optional
	ClassName string `json:"className,omitempty"`

	// ClaimName binds a pre-reserved IPAddressClaim in this namespace instead
	// of minting one. The claim outlives the attachment.
	// +optional
	ClaimName string `json:"claimName,omitempty"`

	// Family is passed to a minted claim and validated against a referenced
	// one.
	// +optional
	Family AddressFamily `json:"family,omitempty"`

	// Ports is a subset of the endpoint's ports to publish. It is the only
	// port source when the endpoint has nothing meaningful to mirror (a VM's
	// sentinel-port Service).
	// +kubebuilder:validation:MaxItems=256
	// +kubebuilder:validation:items:Minimum=1
	// +kubebuilder:validation:items:Maximum=65535
	// +listType=set
	// +optional
	Ports []int32 `json:"ports,omitempty"`

	// Method selects a VM datapath mode. WholeIP renders 1:1 NAT of every
	// port to a single backend; PortList renders the listed ports.
	// +optional
	Method ExposureMethod `json:"method,omitempty"`

	// AllowICMP lets ICMP through in PortList mode.
	// +optional
	AllowICMP *bool `json:"allowICMP,omitempty"`
}

// GatewayProtocol selects the listener and the route kind an endpoint is
// published through.
// +kubebuilder:validation:Enum=TLSPassthrough;TCP
type GatewayProtocol string

const (
	// GatewayProtocolTLSPassthrough routes a TLS stream to the endpoint by its
	// SNI hostname, without terminating it.
	GatewayProtocolTLSPassthrough GatewayProtocol = "TLSPassthrough"
	// GatewayProtocolTCP forwards every connection on the port to the
	// endpoint. The stream carries no name to route on, so the port is
	// exclusive to one attachment.
	GatewayProtocolTCP GatewayProtocol = "TCP"
)

// GatewayAttachment publishes the endpoint on the Gateway that serves the
// attachment's namespace, on the port numbers of the endpoint Service. No
// address is claimed: the Gateway already has one.
//
// Both fields are immutable: a client has the hostname and the protocol baked
// into its connection string.
type GatewayAttachment struct {
	// Hostname clients connect to. With protocol TLSPassthrough it is also the
	// SNI name the Gateway routes on, and the certificate clients get is the
	// application's own: it must carry this hostname for a client that verifies
	// it. The controller neither adds the hostname to that certificate nor
	// checks that it is there. Wildcards and IP addresses are not accepted.
	// Immutable.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="hostname is immutable"
	// +kubebuilder:validation:XValidation:rule="!isIP(self)",message="hostname must not be an IP address"
	Hostname string `json:"hostname"`

	// Protocol the endpoint is published with. TLSPassthrough needs a server
	// that accepts TLS from the first byte and a client that sends SNI; TCP
	// forwards the port as is. Immutable.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="protocol is immutable"
	Protocol GatewayProtocol `json:"protocol"`
}

// EndpointAttachmentSpec defines the desired state of EndpointAttachment.
//
// The mechanism is a union of loadBalancer and gateway. A future member is
// added by extending the lists in both rules.
// +kubebuilder:validation:XValidation:rule="[has(self.loadBalancer), has(self.gateway)].filter(m, m).size() == 1",message="exactly one mechanism member must be set"
// +kubebuilder:validation:XValidation:rule="has(self.loadBalancer) == has(oldSelf.loadBalancer) && has(self.gateway) == has(oldSelf.gateway)",message="the mechanism member is immutable"
// +kubebuilder:validation:XValidation:rule="!has(self.endpoint.portClaimRef) || (has(self.loadBalancer) && has(self.loadBalancer.method) && self.loadBalancer.method == 'WholeIP')",message="endpoint.portClaimRef requires loadBalancer.method WholeIP"
type EndpointAttachmentSpec struct {
	// ApplicationRef names the application in this namespace. Immutable.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="applicationRef is immutable"
	ApplicationRef EndpointApplicationReference `json:"applicationRef"`

	// Endpoint selects what of the application the address is attached to.
	Endpoint EndpointReference `json:"endpoint"`

	// LoadBalancer attaches a dedicated address through an additive
	// LoadBalancer Service.
	// +optional
	LoadBalancer *LoadBalancerAttachment `json:"loadBalancer,omitempty"`

	// Gateway publishes the endpoint under a hostname on the Gateway that
	// serves this namespace.
	// +optional
	Gateway *GatewayAttachment `json:"gateway,omitempty"`
}

// EndpointAttachmentPhase is a printed summary of the conditions.
// +kubebuilder:validation:Enum=Pending;Attached;Detached
type EndpointAttachmentPhase string

const (
	// EndpointAttachmentPending: not yet both resolved and provisioned.
	EndpointAttachmentPending EndpointAttachmentPhase = "Pending"
	// EndpointAttachmentAttached: Resolved and Provisioned are both true.
	EndpointAttachmentAttached EndpointAttachmentPhase = "Attached"
	// EndpointAttachmentDetached: the endpoint Service went away after the
	// attachment had rendered; nothing is published. With loadBalancer the
	// address is kept, with gateway there is nothing to keep.
	EndpointAttachmentDetached EndpointAttachmentPhase = "Detached"
)

// Condition types and reasons reported on an EndpointAttachment.
const (
	// ConditionResolved is true when the endpoint exists and belongs to the
	// application: a Service passes the tenant-facing authorization check, a
	// PortClaim carries the application's lineage labels.
	ConditionResolved = "Resolved"
	// ConditionProvisioned is true when the claim is bound and the rendered
	// Service carries its address, or, for gateway, when the Gateway accepted
	// the rendered listeners and routes. It asserts that wiring only;
	// end-to-end reachability additionally depends on the CNI's own policy
	// objects, and for gateway on DNS for the hostname. With TLSPassthrough it
	// does not say that the application's certificate carries the hostname.
	ConditionProvisioned = "Provisioned"

	ReasonResolved                     = "Resolved"
	ReasonApplicationNotFound          = "ApplicationNotFound"
	ReasonApplicationIncarnationChange = "ApplicationIncarnationChanged"
	ReasonEndpointNotFound             = "EndpointNotFound"
	ReasonEndpointLineageMismatch      = "EndpointLineageMismatch"
	ReasonEndpointNotTenantFacing      = "EndpointNotTenantFacing"

	ReasonProvisioned                 = "Provisioned"
	ReasonEndpointDetached            = "EndpointDetached"
	ReasonNothingToPublish            = "NothingToPublish"
	ReasonDatapathUnavailable         = "DatapathContractUnavailable"
	ReasonMultipleBackends            = "MultipleBackends"
	ReasonBackendAlreadyDelegated     = "BackendAlreadyDelegated"
	ReasonClaimNotFound               = "ClaimNotFound"
	ReasonClaimPending                = "ClaimPending"
	ReasonClassNotAccepted            = "ClassNotAccepted"
	ReasonFamilyUnsupportedByDatapath = "FamilyUnsupportedByDatapath"
	ReasonClaimInUse                  = "ClaimInUse"
	ReasonFamilyConflict              = "FamilyConflict"
	ReasonWaitingForAddress           = "WaitingForAddress"
	ReasonRenderFailed                = "RenderFailed"
	ReasonWaitingForBackend           = "WaitingForBackend"
	ReasonWithdrawalPending           = "WithdrawalPending"

	// Reasons on the path where a whole-IP backend sits in a cozyplane VPC
	// and the address is bound through a FloatingIP.
	ReasonMethodUnsupportedInVPC    = "MethodUnsupportedInVPC"
	ReasonVPCNotInNamespace         = "VPCNotInNamespace"
	ReasonWaitingForVPCAddress      = "WaitingForVPCAddress"
	ReasonFloatingIPNotReady        = "FloatingIPNotReady"
	ReasonDualStackUnsupportedInVPC = "DualStackUnsupportedInVPC"
	// ReasonPortClaimNotInVPC: endpoint.portClaimRef names a claim on the
	// default network, which a FloatingIP cannot bind.
	ReasonPortClaimNotInVPC = "PortClaimNotInVPC"

	// Reasons on the gateway path.
	ReasonGatewayNotFound     = "GatewayNotFound"
	ReasonPortReserved        = "PortReserved"
	ReasonProtocolUnsupported = "ProtocolUnsupported"
	ReasonListenerNotAccepted = "ListenerNotAccepted"
	ReasonRouteNotAccepted    = "RouteNotAccepted"
)

// EndpointAttachmentStatus defines the observed state of EndpointAttachment.
type EndpointAttachmentStatus struct {
	// ObservedGeneration is the spec generation the status reflects.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Phase summarises the conditions.
	// +optional
	Phase EndpointAttachmentPhase `json:"phase,omitempty"`

	// ServiceName is the rendered LoadBalancer Service.
	// +optional
	ServiceName string `json:"serviceName,omitempty"`

	// ClaimName is the IPAddressClaim the rendered Service consumes, minted
	// or referenced.
	// +optional
	ClaimName string `json:"claimName,omitempty"`

	// Addresses mirrors the claim's bound addresses.
	// +optional
	Addresses []string `json:"addresses,omitempty"`

	// RouteName is the route rendered for a gateway attachment; with several
	// ports, the route of the first one. It stays rendered and named while the
	// Gateway refuses it or its listener, for example over a hostname or a port
	// another listener holds: the reason is reported on the live objects only,
	// and they can still be accepted once the other listener is gone.
	// +optional
	RouteName string `json:"routeName,omitempty"`

	// URL is what clients of a gateway attachment connect to; with several
	// ports, on the first one. With protocol TLSPassthrough a client that
	// verifies the hostname succeeds only if the application's own certificate
	// carries it, which the controller does not check.
	// +optional
	URL string `json:"url,omitempty"`

	// Conditions follow metav1.Condition semantics.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Application",type="string",JSONPath=".spec.applicationRef.name"
// +kubebuilder:printcolumn:name="Endpoint",type="string",JSONPath=".spec.endpoint.serviceName"
// +kubebuilder:printcolumn:name="PortClaim",type="string",JSONPath=".spec.endpoint.portClaimRef.name",priority=1
// +kubebuilder:printcolumn:name="Phase",type="string",JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="Addresses",type="string",JSONPath=".status.addresses"
// +kubebuilder:printcolumn:name="URL",type="string",JSONPath=".status.url"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// EndpointAttachment attaches an external address to one tenant-facing
// endpoint of one managed application, or to one address of one of its
// network interfaces. With the gateway member it publishes the endpoint
// under a hostname on the Gateway that serves the namespace instead.
type EndpointAttachment struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// Spec is required: were it optional, removing it would skip the
	// immutability rules nested inside it, and restoring it would run them
	// with no old value to compare against.

	// +required
	Spec   EndpointAttachmentSpec   `json:"spec"`
	Status EndpointAttachmentStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// EndpointAttachmentList contains a list of EndpointAttachment.
type EndpointAttachmentList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []EndpointAttachment `json:"items"`
}

func init() {
	SchemeBuilder.Register(&EndpointAttachment{}, &EndpointAttachmentList{})
}
