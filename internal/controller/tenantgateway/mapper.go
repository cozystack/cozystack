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

	cmv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	gatewayv1alpha1 "github.com/cozystack/cozystack/api/gateway/v1alpha1"
)

// routeToTenantGateway returns an EventHandler that maps an HTTPRoute
// or TLSRoute change back to the TenantGateway resources whose Gateway
// the route attaches to. controller-runtime requeues the parent so
// listener / cert lifecycle stays in sync with route additions and
// removals.
func (r *Reconciler) routeToTenantGateway() handler.EventHandler {
	return handler.EnqueueRequestsFromMapFunc(r.mapRouteToTenantGateways)
}

// mapRouteToTenantGateways is the underlying MapFunc, exposed as a
// method so tests can drive it directly without going through
// controller-runtime's EventHandler.Generic().
func (r *Reconciler) mapRouteToTenantGateways(ctx context.Context, obj client.Object) []reconcile.Request {
	var (
		parentRefs []gatewayv1.ParentReference
		routeNs    string
	)
	switch route := obj.(type) {
	case *gatewayv1.HTTPRoute:
		parentRefs = route.Spec.ParentRefs
		routeNs = route.Namespace
	case *gatewayv1.TLSRoute:
		parentRefs = route.Spec.ParentRefs
		routeNs = route.Namespace
	default:
		return nil
	}
	if len(parentRefs) == 0 {
		return nil
	}

	list := &gatewayv1alpha1.TenantGatewayList{}
	if err := r.List(ctx, list); err != nil {
		log.FromContext(ctx).Error(err, "list TenantGateways for route mapper")
		return nil
	}

	var out []reconcile.Request
	for i := range list.Items {
		tgw := &list.Items[i]
		if _, ok := pickAttachingParentRef(parentRefs, routeNs, tgw); !ok {
			continue
		}
		out = append(out, reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: tgw.Namespace,
				Name:      tgw.Name,
			},
		})
	}
	return out
}

// mapGatewayClassToTenantGateways requeues the TenantGateways on a
// class, because GatewayClassUnsupported is judged from the class's
// status.supportedFeatures, which a class writes after it is accepted
// and may change on an upgrade of its controller, with nothing on the
// TenantGateway changing.
func (r *Reconciler) mapGatewayClassToTenantGateways(ctx context.Context, obj client.Object) []reconcile.Request {
	list := &gatewayv1alpha1.TenantGatewayList{}
	if err := r.List(ctx, list); err != nil {
		log.FromContext(ctx).Error(err, "list TenantGateways for GatewayClass mapper")
		return nil
	}
	var out []reconcile.Request
	for i := range list.Items {
		tgw := &list.Items[i]
		if gatewayClassName(tgw) != obj.GetName() {
			continue
		}
		out = append(out, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: tgw.Namespace, Name: tgw.Name}})
	}
	return out
}

// mapClusterIssuerToTenantGateway requeues the TenantGateway a
// ClusterIssuer was rendered for, read off its labels. The TenantGateway
// is not looked up: one that is gone is the case that has the
// ClusterIssuer collected.
func mapClusterIssuerToTenantGateway(_ context.Context, obj client.Object) []reconcile.Request {
	issuer, ok := obj.(*cmv1.ClusterIssuer)
	if !ok {
		return nil
	}
	key := types.NamespacedName{
		Namespace: issuer.Labels[cozystackGatewayKey],
		Name:      issuer.Labels[cozystackTenantGatewayKey],
	}
	if key.Namespace == "" || key.Name == "" || !clusterIssuerBelongsTo(issuer, key) {
		return nil
	}
	return []reconcile.Request{{NamespacedName: key}}
}

// mapListenerSetToTenantGateway requeues the TenantGateway whose Gateway a
// ListenerSet attaches to, opted in or not: a set that stops asking for
// certificates has the ones it had collected.
func mapListenerSetToTenantGateway(_ context.Context, obj client.Object) []reconcile.Request {
	set, ok := obj.(*gatewayv1.ListenerSet)
	if !ok {
		return nil
	}
	key, ok := listenerSetGateway(set)
	if !ok {
		return nil
	}
	return []reconcile.Request{{NamespacedName: key}}
}

// mapCertificateToTenantGateways requeues the TenantGateways a Certificate
// outside their own namespace matters to. Its labels name the one it was
// issued through, whose Secret is swept once the Certificate is deleted. Any
// other Certificate matters while it holds a Secret that an opted-in
// ListenerSet waits for.
func (r *Reconciler) mapCertificateToTenantGateways(ctx context.Context, obj client.Object) []reconcile.Request {
	cert, ok := obj.(*cmv1.Certificate)
	if !ok {
		return nil
	}
	keys := map[types.NamespacedName]struct{}{}
	if cert.Labels[cozystackManagedByLabel] == cozystackManagedByValue && cert.Labels[cozystackGatewayKey] != "" {
		keys[types.NamespacedName{Namespace: cert.Labels[cozystackGatewayKey], Name: cert.Labels[cozystackTenantGatewayKey]}] = struct{}{}
	}
	sets := &gatewayv1.ListenerSetList{}
	if err := r.List(ctx, sets, client.InNamespace(cert.Namespace), client.MatchingLabels{issueCertificatesLabel: "true"}); err != nil {
		log.FromContext(ctx).Error(err, "list ListenerSets for Certificate mapper")
	}
	for i := range sets.Items {
		if key, ok := listenerSetGateway(&sets.Items[i]); ok && servesSecret(&sets.Items[i], cert.Spec.SecretName) {
			keys[key] = struct{}{}
		}
	}
	out := make([]reconcile.Request, 0, len(keys))
	for key := range keys {
		out = append(out, reconcile.Request{NamespacedName: key})
	}
	return out
}
