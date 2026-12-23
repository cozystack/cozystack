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

package endpointattachment

import (
	"context"
	"fmt"
	"net/netip"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cozyv1alpha1 "github.com/cozystack/cozystack/api/localsdn/v1alpha1"
)

// A cozyplane PortClaim pins one address of one interface for as long as the
// claim exists, whichever pod holds it and whether or not one does. An
// attachment that names a claim therefore needs no Service and no backend pod
// to learn its target, and a VM with several interfaces or addresses is
// addressed one claim at a time. The kind is read as unstructured, like
// FloatingIP.
const (
	indexPortClaim = ".spec.endpoint.portClaimRef.name"

	// portClaimEndpointPrefix marks, in a FloatingIP's endpoint record, a
	// binding made for a PortClaim. A Service name cannot hold the slash.
	portClaimEndpointPrefix = "portclaim/"
)

var portClaimGVK = schema.GroupVersion{Group: "sdn.cozystack.io", Version: "v1alpha1"}.WithKind("PortClaim")

func newPortClaim() *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(portClaimGVK)
	return u
}

func portClaimIndexer(o client.Object) []string {
	if ref := o.(*cozyv1alpha1.EndpointAttachment).Spec.Endpoint.PortClaimRef; ref != nil {
		return []string{ref.Name}
	}
	return nil
}

func (r *Reconciler) mapPortClaim(ctx context.Context, o client.Object) []reconcile.Request {
	return r.attachmentsByIndex(ctx, o.GetNamespace(), indexPortClaim, o.GetName())
}

// claimAddress picks the address of the wanted family among those pinned to
// a PortClaim: a claim in a dual-stack VPC holds one of each, and a
// FloatingIP binds one. An empty family reads as IPv4, the address
// substrate's default.
func claimAddress(pc *unstructured.Unstructured, family string) (ip string, held []string) {
	held, _, _ = unstructured.NestedStringSlice(pc.Object, "status", "ips")
	if len(held) == 0 {
		if one, _, _ := unstructured.NestedString(pc.Object, "status", "ip"); one != "" {
			held = []string{one}
		}
	}
	wantV6 := family == string(cozyv1alpha1.AddressFamilyIPv6)
	for _, h := range held {
		a, err := netip.ParseAddr(h)
		if err != nil {
			continue
		}
		if a.Unmap().Is6() == wantV6 {
			return h, held
		}
	}
	return "", held
}

// reconcilePortClaimEndpoint binds the attachment's address to the VPC
// address a PortClaim pins, through a FloatingIP.
func (r *Reconciler) reconcilePortClaimEndpoint(ctx context.Context, ea *cozyv1alpha1.EndpointAttachment) (ctrl.Result, error) {
	res, err := r.bindPortClaim(ctx, ea)
	if err == nil && res.RequeueAfter == 0 {
		res = r.settled(r.portClaimWatched)
	}
	return res, err
}

func (r *Reconciler) bindPortClaim(ctx context.Context, ea *cozyv1alpha1.EndpointAttachment) (ctrl.Result, error) {
	name := ea.Spec.Endpoint.PortClaimRef.Name
	served, err := kindServed(r.RESTMapper(), portClaimGVK)
	if err != nil {
		return ctrl.Result{}, err
	}
	pc := newPortClaim()
	if served {
		err = r.Get(ctx, types.NamespacedName{Namespace: ea.Namespace, Name: name}, pc)
		if isNoKindMatch(err) {
			served, err = false, nil
		}
	}
	if !served {
		setUnresolved(ea, cozyv1alpha1.ReasonEndpointNotFound,
			"endpoint.portClaimRef names a cozyplane PortClaim, which this cluster does not serve (sdn.cozystack.io); attach to a Service of the application with endpoint.serviceName instead")
		res, derr := r.detach(ctx, ea, cozyv1alpha1.ReasonEndpointNotFound)
		res.RequeueAfter = requeueBackstop
		return res, derr
	}
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return ctrl.Result{}, err
		}
		setUnresolved(ea, cozyv1alpha1.ReasonEndpointNotFound,
			fmt.Sprintf("PortClaim %s not found in namespace %s", name, ea.Namespace))
		return r.detach(ctx, ea, cozyv1alpha1.ReasonEndpointNotFound)
	}
	for k, want := range lineageLabels(ea.Spec.ApplicationRef) {
		if got := pc.GetLabels()[k]; got != want {
			setUnresolved(ea, cozyv1alpha1.ReasonEndpointLineageMismatch,
				fmt.Sprintf("PortClaim %s has %s=%q, attachment targets %q", name, k, got, want))
			return r.detach(ctx, ea, cozyv1alpha1.ReasonEndpointLineageMismatch)
		}
	}
	setResolved(ea, cozyv1alpha1.ReasonResolved,
		fmt.Sprintf("PortClaim %s is an address of %s %s", name, ea.Spec.ApplicationRef.Kind, ea.Spec.ApplicationRef.Name))

	vpc, _, _ := unstructured.NestedString(pc.Object, "spec", "vpcRef", "name")
	if vpc == "" {
		setUnprovisioned(ea, cozyv1alpha1.ReasonPortClaimNotInVPC,
			fmt.Sprintf("PortClaim %s is on the default network, and a FloatingIP binds an address inside a VPC; attach to the application's Service with endpoint.serviceName instead", name))
		return ctrl.Result{}, r.withdrawAll(ctx, ea)
	}
	own, err := r.ownedService(ctx, ea)
	if err != nil {
		return ctrl.Result{}, err
	}
	fip, fipServed, err := r.ownedFloatingIP(ctx, ea)
	if err != nil {
		return ctrl.Result{}, err
	}
	view, lbClass, res, err := r.resolveAddress(ctx, ea, own, fip)
	if res != nil || err != nil {
		return deref(res), err
	}

	vb := vpcBackends{InVPC: true, Pods: 1}
	if vpcNS, _, _ := unstructured.NestedString(pc.Object, "spec", "vpcRef", "namespace"); vpcNS != "" && vpcNS != ea.Namespace {
		vb.Foreign = vpcNS + "/" + vpc
	}
	ip, held := claimAddress(pc, view.Family)
	if ip == "" {
		// reconcileVPCAttachment keeps a binding while its target is unknown,
		// which fits a Service whose pod is away. A claim without the address
		// is not unknown: a claim recreated under this name has released
		// what the binding targets to the VPC's pool.
		if err := r.withdrawFloatingIP(ctx, ea, fip); err != nil {
			return ctrl.Result{}, err
		}
		fip = nil
	}
	switch {
	case ip != "":
		vb.Targets = []vpcTarget{{VPC: vpc, IP: ip}}
	case len(held) > 0:
		family := view.Family
		if family == "" {
			family = string(cozyv1alpha1.AddressFamilyIPv4)
		}
		vb.Waiting = []string{fmt.Sprintf("PortClaim %s (it holds %s, and IPAddressClaim %s is %s)", name, strings.Join(held, ","), view.Name, family)}
	default:
		vb.Waiting = []string{fmt.Sprintf("PortClaim %s (cozyplane pins its address when the pod first binds it)", name)}
	}
	return r.reconcileVPCAttachment(ctx, ea, own, fip, fipServed, vb, view, lbClass, portClaimEndpointPrefix+name)
}
