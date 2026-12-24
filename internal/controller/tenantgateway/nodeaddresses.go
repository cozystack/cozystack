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

package tenantgateway

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	sigsyaml "sigs.k8s.io/yaml"

	gatewayv1alpha1 "github.com/cozystack/cozystack/api/gateway/v1alpha1"
)

// On an install that sets publishing.externalIPs the platform is reached
// on addresses the nodes already own, so there is nothing for a
// load-balancer controller to allocate. This file gives those addresses
// to the publishing tenant's Gateway: it moves the Gateway to a
// GatewayClass whose Services carry a loadBalancerClass no controller
// claims, and writes the addresses into the generated Service itself.

const (
	// bundledClass is the only class the move applies to. A tenant or an
	// operator who chose another one chose how that Gateway is reached.
	bundledClass = "cilium"

	// nodeAddressesClass and nodeAddressesLBClass are rendered by
	// packages/system/cilium-gateway-classes. The class is never written
	// into a TenantGateway: everything that decides by class name (edge
	// termination, tlsOptions, the ACME solver) keeps reading the class
	// the Gateway would otherwise be on.
	nodeAddressesClass   = "cilium-node-addresses"
	nodeAddressesLBClass = "gateway.cozystack.io/node-addresses"

	// owningGatewayLabel is set by the Cilium operator on every object it
	// generates for a Gateway.
	owningGatewayLabel = "io.cilium.gateway/owning-gateway"

	// defaultPublishingNamespace is what the gateway chart falls back to
	// when the platform values carry no expose-ingress.
	defaultPublishingNamespace = "tenant-root"

	// conditionNodeAddresses says whether the publishing Gateway got the
	// addresses. It is apart from Ready, which stays true for a Gateway
	// that serves on its previous address while another Service holds
	// these.
	conditionNodeAddresses = "NodeAddressesAssigned"
)

// platformValuesKey names the Secret the platform publishes its values in.
// The manager's Secret cache admits it by name, see
// wildcardsecret.SecretCacheByObject.
var platformValuesKey = types.NamespacedName{Namespace: "cozy-system", Name: "cozystack-values"}

// nodeAddressConfig is what the platform values say about node addresses.
type nodeAddressConfig struct {
	publishingNamespace string
	addresses           []string
}

// readNodeAddressConfig reads the platform values. known is false when the
// Secret or the key in it is absent, or its content does not parse: the
// desired state is then unknown, which is not the same as no addresses.
func (r *Reconciler) readNodeAddressConfig(ctx context.Context) (cfg nodeAddressConfig, known bool, err error) {
	secret := &corev1.Secret{}
	if err := r.Get(ctx, platformValuesKey, secret); err != nil {
		if apierrors.IsNotFound(err) {
			return cfg, false, nil
		}
		return cfg, false, fmt.Errorf("get platform values: %w", err)
	}
	var values struct {
		Cluster struct {
			ExposeExternalIPs *string `json:"expose-external-ips"`
			ExposeIngress     string  `json:"expose-ingress"`
			GatewayEnabled    string  `json:"gateway-enabled"`
		} `json:"_cluster"`
	}
	if err := sigsyaml.Unmarshal(secret.Data["values.yaml"], &values); err != nil {
		// Not returned: a broken values Secret must not stop the
		// listeners and certificates of every tenant Gateway.
		log.FromContext(ctx).Error(err, "parse platform values, keeping node addresses as they are")
		return cfg, false, nil
	}
	if values.Cluster.ExposeExternalIPs == nil {
		return cfg, false, nil
	}
	cfg.publishingNamespace = values.Cluster.ExposeIngress
	if cfg.publishingNamespace == "" {
		cfg.publishingNamespace = defaultPublishingNamespace
	}
	// A tenant can have a Gateway while the platform does not publish
	// through Gateway API. The addresses are then not for it to take.
	if values.Cluster.GatewayEnabled != "true" {
		return cfg, true, nil
	}
	for _, a := range strings.Split(*values.Cluster.ExposeExternalIPs, ",") {
		if a = strings.TrimSpace(a); a != "" {
			cfg.addresses = append(cfg.addresses, a)
		}
	}
	return cfg, true, nil
}

// nodeAddressPlan is the verdict of one pass.
type nodeAddressPlan struct {
	// onClass puts the Gateway on nodeAddressesClass.
	onClass bool
	// assign is what the generated Service gets; empty means its status
	// and class are left alone.
	assign []netip.Addr
	// condition is what to report; nil means the TenantGateway has
	// nothing to do with node addresses.
	condition *metav1.Condition
	// unknown keeps whatever condition is there.
	unknown bool
}

func nodeAddressesCondition(tgw *gatewayv1alpha1.TenantGateway, status metav1.ConditionStatus, reason, message string) *metav1.Condition {
	return &metav1.Condition{
		Type:               conditionNodeAddresses,
		Status:             status,
		ObservedGeneration: tgw.Generation,
		Reason:             reason,
		Message:            message,
	}
}

// planNodeAddresses decides whether the Gateway belongs on the node
// addresses. existing is the live Gateway, nil before the first one;
// desired is the render it is about to be replaced with.
//
// A Gateway already on the class stays there when only a transient
// condition fails: moving it back would not free its Service, whose
// loadBalancerClass is immutable.
func (r *Reconciler) planNodeAddresses(ctx context.Context, tgw *gatewayv1alpha1.TenantGateway, existing, desired *gatewayv1.Gateway) (nodeAddressPlan, error) {
	if gatewayClassName(tgw) != bundledClass || tgw.Spec.CertMode == gatewayv1alpha1.CertModeEdge {
		return nodeAddressPlan{}, nil
	}
	already := existing != nil && existing.Spec.GatewayClassName == nodeAddressesClass

	cfg, known, err := r.readNodeAddressConfig(ctx)
	if err != nil {
		return nodeAddressPlan{}, err
	}
	if !known {
		return nodeAddressPlan{onClass: already, unknown: true}, nil
	}
	if tgw.Namespace != cfg.publishingNamespace || len(cfg.addresses) == 0 {
		return nodeAddressPlan{}, nil
	}

	withheld := func(reason, message string) nodeAddressPlan {
		return nodeAddressPlan{onClass: already, condition: nodeAddressesCondition(tgw, metav1.ConditionFalse, reason, message)}
	}

	addresses := make([]netip.Addr, 0, len(cfg.addresses))
	for _, a := range cfg.addresses {
		ip, err := netip.ParseAddr(a)
		if err != nil {
			return withheld("InvalidAddress", fmt.Sprintf("publishing.externalIPs entry %q is not an IP address", a)), nil
		}
		if !slices.Contains(addresses, ip) {
			addresses = append(addresses, ip)
		}
	}

	class := &gatewayv1.GatewayClass{}
	if err := r.Get(ctx, types.NamespacedName{Name: nodeAddressesClass}, class); err != nil {
		if !apierrors.IsNotFound(err) {
			return nodeAddressPlan{}, fmt.Errorf("get GatewayClass %s: %w", nodeAddressesClass, err)
		}
		// Cilium tears down what it generated for a Gateway whose class
		// is gone, so staying on it would serve nothing.
		plan := withheld("GatewayClassNotReady", fmt.Sprintf("GatewayClass %s does not exist", nodeAddressesClass))
		plan.onClass = false
		return plan, nil
	}
	// Cilium accepts the class once it can read the config that sets the
	// loadBalancerClass. Without the config it would generate a Service
	// with no class at all.
	if !apimeta.IsStatusConditionTrue(class.Status.Conditions, string(gatewayv1.GatewayClassConditionStatusAccepted)) {
		return withheld("GatewayClassNotReady", fmt.Sprintf("GatewayClass %s has not been accepted by its controller", nodeAddressesClass)), nil
	}

	holder, err := r.nodeAddressHolder(ctx, existing, desired, addresses)
	if err != nil {
		return nodeAddressPlan{}, err
	}
	if holder != "" {
		return withheld("AddressInUse", holder), nil
	}
	return nodeAddressPlan{onClass: true, assign: addresses}, nil
}

// nodeAddressHolder describes a Service other than the Gateway's own that
// has one of the addresses on one of the Gateway's ports, or returns "".
//
// Cilium programs an address and port for one Service only. The one that
// comes second is refused whole, its ClusterIP included, and which one
// comes second is decided anew by every agent restart, so handing the
// Gateway an address ingress-nginx still has could take down either.
func (r *Reconciler) nodeAddressHolder(ctx context.Context, existing, desired *gatewayv1.Gateway, addresses []netip.Addr) (string, error) {
	services := &corev1.ServiceList{}
	if err := r.List(ctx, services); err != nil {
		return "", fmt.Errorf("list Services: %w", err)
	}

	ports := map[int32]struct{}{}
	for _, l := range desired.Spec.Listeners {
		ports[int32(l.Port)] = struct{}{}
	}
	// The generated Service also carries the ports of the ListenerSets
	// attached to the Gateway.
	for i := range services.Items {
		if generatedFor(&services.Items[i], existing) {
			for _, p := range services.Items[i].Spec.Ports {
				ports[p.Port] = struct{}{}
			}
		}
	}

	var holders []string
	for i := range services.Items {
		svc := &services.Items[i]
		if generatedFor(svc, existing) {
			continue
		}
		held := serviceAddresses(svc)
		for _, p := range svc.Spec.Ports {
			if _, ours := ports[p.Port]; !ours {
				continue
			}
			for _, a := range addresses {
				if slices.Contains(held, a) {
					holders = append(holders, fmt.Sprintf("Service %s/%s answers on %s port %d; the addresses are not given to the Gateway while it does", svc.Namespace, svc.Name, a, p.Port))
				}
			}
		}
	}
	if len(holders) == 0 {
		return "", nil
	}
	// The same one every pass, or the message would rewrite the status.
	return slices.Min(holders), nil
}

// serviceAddresses returns the addresses a Service answers on besides its
// ClusterIP.
func serviceAddresses(svc *corev1.Service) []netip.Addr {
	var out []netip.Addr
	for _, a := range svc.Spec.ExternalIPs {
		if ip, err := netip.ParseAddr(a); err == nil {
			out = append(out, ip)
		}
	}
	for _, in := range svc.Status.LoadBalancer.Ingress {
		if ip, err := netip.ParseAddr(in.IP); err == nil {
			out = append(out, ip)
		}
	}
	return out
}

// generatedFor reports whether the Cilium operator generated svc for gw.
func generatedFor(svc *corev1.Service, gw *gatewayv1.Gateway) bool {
	if gw == nil || gw.UID == "" || svc.Namespace != gw.Namespace {
		return false
	}
	owner := owningGateway(svc)
	return owner != nil && owner.UID == gw.UID && owner.Name == gw.Name
}

// owningGateway returns the controller reference of a Service the Cilium
// operator generated for a Gateway, nil for any other Service.
func owningGateway(svc *corev1.Service) *metav1.OwnerReference {
	if _, ok := svc.Labels[owningGatewayLabel]; !ok {
		return nil
	}
	owner := metav1.GetControllerOf(svc)
	if owner == nil || owner.Kind != "Gateway" || !strings.HasPrefix(owner.APIVersion, gatewayv1.GroupName+"/") {
		return nil
	}
	return owner
}

// reconcileNodeAddresses carries plan out on the generated Service and
// returns the condition to report, nil for none.
func (r *Reconciler) reconcileNodeAddresses(ctx context.Context, tgw *gatewayv1alpha1.TenantGateway, plan nodeAddressPlan) (*metav1.Condition, error) {
	if plan.unknown {
		return nil, nil
	}
	gw := &gatewayv1.Gateway{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(tgw), gw); err != nil {
		return nil, fmt.Errorf("get Gateway for node addresses: %w", err)
	}
	svc, err := r.generatedService(ctx, gw)
	if err != nil {
		return nil, err
	}

	if !plan.onClass {
		// Not deleted here: nothing else is waiting for this Service, so
		// when it goes offline is for the operator to choose.
		if svc != nil && ptr.Deref(svc.Spec.LoadBalancerClass, "") == nodeAddressesLBClass {
			return nodeAddressesCondition(tgw, metav1.ConditionFalse, "ServiceKeepsClass",
				fmt.Sprintf("Service %s/%s still carries the node addresses, and its loadBalancerClass cannot be changed; delete it to have it recreated for the cluster's load balancer", svc.Namespace, svc.Name)), nil
		}
		return plan.condition, nil
	}
	if len(plan.assign) == 0 {
		return plan.condition, nil
	}

	pending := func(message string) *metav1.Condition {
		return nodeAddressesCondition(tgw, metav1.ConditionFalse, "Pending", message)
	}
	if svc == nil || !svc.DeletionTimestamp.IsZero() {
		return pending("Waiting for the Gateway controller to generate the Service"), nil
	}
	if ptr.Deref(svc.Spec.LoadBalancerClass, "") != nodeAddressesLBClass {
		// loadBalancerClass is immutable and the operator keeps whatever
		// the Service has, so only a new Service gets it. Deleting before
		// the operator has seen the Gateway on the new class would have
		// it recreate the old one.
		accepted := apimeta.FindStatusCondition(gw.Status.Conditions, string(gatewayv1.GatewayConditionAccepted))
		if gw.Spec.GatewayClassName != nodeAddressesClass || accepted == nil ||
			accepted.Status != metav1.ConditionTrue || accepted.ObservedGeneration != gw.Generation {
			return pending(fmt.Sprintf("Waiting for the Gateway to be accepted on GatewayClass %s", nodeAddressesClass)), nil
		}
		err := r.Delete(ctx, svc, client.Preconditions{UID: &svc.UID, ResourceVersion: &svc.ResourceVersion})
		if err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
			return nil, fmt.Errorf("delete Service %s to change its loadBalancerClass: %w", svc.Name, err)
		}
		log.FromContext(ctx).Info("deleted the generated Service to have it recreated with the node-addresses loadBalancerClass",
			"namespace", svc.Namespace, "name", svc.Name)
		return pending("Waiting for the Gateway controller to recreate the Service"), nil
	}

	if !ingressEquals(svc.Status.LoadBalancer.Ingress, plan.assign) {
		before := svc.DeepCopy()
		svc.Status.LoadBalancer.Ingress = make([]corev1.LoadBalancerIngress, 0, len(plan.assign))
		for _, a := range plan.assign {
			svc.Status.LoadBalancer.Ingress = append(svc.Status.LoadBalancer.Ingress, corev1.LoadBalancerIngress{IP: a.String()})
		}
		if err := r.Status().Patch(ctx, svc, client.MergeFrom(before)); err != nil {
			return nil, fmt.Errorf("write node addresses to Service %s: %w", svc.Name, err)
		}
	}
	return nodeAddressesCondition(tgw, metav1.ConditionTrue, "Assigned",
		fmt.Sprintf("Service %s/%s answers on publishing.externalIPs", svc.Namespace, svc.Name)), nil
}

// generatedService returns the Service generated for gw, nil if none is.
func (r *Reconciler) generatedService(ctx context.Context, gw *gatewayv1.Gateway) (*corev1.Service, error) {
	list := &corev1.ServiceList{}
	if err := r.List(ctx, list, client.InNamespace(gw.Namespace), client.HasLabels{owningGatewayLabel}); err != nil {
		return nil, fmt.Errorf("list generated Services: %w", err)
	}
	for i := range list.Items {
		if generatedFor(&list.Items[i], gw) {
			return &list.Items[i], nil
		}
	}
	return nil, nil
}

// ingressEquals compares addresses only: the apiserver fills in ipMode.
func ingressEquals(ingress []corev1.LoadBalancerIngress, want []netip.Addr) bool {
	return slices.EqualFunc(ingress, want, func(in corev1.LoadBalancerIngress, a netip.Addr) bool {
		ip, err := netip.ParseAddr(in.IP)
		return err == nil && ip == a && in.Hostname == ""
	})
}
