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
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	gatewayv1alpha2 "sigs.k8s.io/gateway-api/apis/v1alpha2"

	cozyv1alpha1 "github.com/cozystack/cozystack/api/localsdn/v1alpha1"
)

const (
	// gatewayNamespaceLabel names, on a Namespace, the namespace whose Gateway
	// serves it. It is the namespaceGatewayLabel of internal/controller/tenantgateway,
	// which writes it together with the tenant chart.
	gatewayNamespaceLabel = "namespace.cozystack.io/gateway"

	// hostNamespaceLabel carries the domain of a tenant namespace, and
	// tenantNamespacePrefix tells such a namespace. The hostname admission
	// policies in packages/system/cozystack-basics judge by the same two.
	hostNamespaceLabel    = "namespace.cozystack.io/host"
	tenantNamespacePrefix = "tenant-"

	// gatewayName is the name packages/extra/gateway gives every
	// TenantGateway, which the Gateway rendered from it inherits.
	gatewayName = "cozystack"

	// The ports of the Gateway's own listeners.
	gatewayHTTPPort  int32 = 80
	gatewayHTTPSPort int32 = 443

	// gatewayProvisionedMessageSuffix keeps a green attachment from being read
	// as a reachability guarantee, like provisionedMessageSuffix does for an
	// address.
	gatewayProvisionedMessageSuffix = "; end-to-end reachability additionally depends on DNS for the hostname and on the CNI's own policy objects"

	// passthroughCertificateMessage is for the hostname. The certificate comes
	// from the application's chart, which does not know the attachment.
	passthroughCertificateMessage = "; clients get the application's own certificate, which must carry hostname %s and is not checked for it"
)

var (
	listenerSetGVK = gatewayv1.SchemeGroupVersion.WithKind("ListenerSet")
	tlsRouteGVK    = gatewayv1.SchemeGroupVersion.WithKind("TLSRoute")
	tcpRouteGVK    = gatewayv1alpha2.SchemeGroupVersion.WithKind("TCPRoute")
)

// reconcileGatewayAttachment publishes a resolved endpoint on the Gateway that serves
// the namespace, through one ListenerSet and one route per port.
func (r *Reconciler) reconcileGatewayAttachment(ctx context.Context, ea *cozyv1alpha1.EndpointAttachment, endpoint *corev1.Service) (ctrl.Result, error) {
	if msg := protocolUnsupported(ea); msg != "" {
		return r.refuseGateway(ctx, ea, cozyv1alpha1.ReasonProtocolUnsupported, msg)
	}
	ports := gatewayPorts(endpoint)
	if len(ports) == 0 {
		return r.refuseGateway(ctx, ea, cozyv1alpha1.ReasonNothingToPublish,
			fmt.Sprintf("Service %s has no TCP port to publish on a Gateway", endpoint.Name))
	}
	for _, port := range ports {
		if portReserved(ea.Spec.Gateway.Protocol, port) {
			return r.refuseGateway(ctx, ea, cozyv1alpha1.ReasonPortReserved,
				fmt.Sprintf("Service %s has port %d, which the Gateway's own listeners hold for protocol %s", endpoint.Name, port, ea.Spec.Gateway.Protocol))
		}
	}
	namespace := &corev1.Namespace{}
	if err := r.Get(ctx, types.NamespacedName{Name: ea.Namespace}, namespace); err != nil {
		return ctrl.Result{}, err
	}
	gatewayNamespace := namespace.Labels[gatewayNamespaceLabel]
	if gatewayNamespace == "" {
		return r.refuseGateway(ctx, ea, cozyv1alpha1.ReasonGatewayNotFound,
			fmt.Sprintf("no Gateway serves namespace %s: it carries no %s label", ea.Namespace, gatewayNamespaceLabel))
	}
	if msg := tcpHostnameProblem(ea, namespace); msg != "" {
		return r.refuseGateway(ctx, ea, cozyv1alpha1.ReasonRenderFailed, msg)
	}
	// Both kinds are checked before either is written, so that a cluster
	// serving only one of them is not left with a listener nothing attaches to.
	for _, gvk := range []schema.GroupVersionKind{listenerSetGVK, routeGVK(ea)} {
		served, err := kindServed(r.RESTMapper(), gvk)
		if err != nil {
			return ctrl.Result{}, err
		}
		if !served {
			_, err := r.refuseGateway(ctx, ea, cozyv1alpha1.ReasonDatapathUnavailable,
				fmt.Sprintf("this cluster does not serve %s %s, which protocol %s is published through", gvk.GroupVersion(), gvk.Kind, ea.Spec.Gateway.Protocol))
			return ctrl.Result{RequeueAfter: requeueBackstop}, err
		}
	}

	liveSet, liveRoutes, err := r.liveGatewayObjects(ctx, ea, ports)
	if err != nil {
		return ctrl.Result{}, err
	}
	for _, o := range append(slices.Clone(liveRoutes), liveSet) {
		if o != nil && !o.GetDeletionTimestamp().IsZero() {
			setUnprovisioned(ea, cozyv1alpha1.ReasonWithdrawalPending,
				fmt.Sprintf("waiting for %s to be removed before it is rendered again", describeGatewayObject(o)))
			return ctrl.Result{RequeueAfter: withdrawalRequeue}, nil
		}
	}

	// Admission judges every object in a dry run before any is written, so a
	// refusal of one leaves nothing of the others behind. Writing them and
	// deleting them on a refusal would loop, since the watches on them enqueue
	// the attachment again at once.
	var listenerSet *gatewayv1.ListenerSet
	routes := make([]client.Object, len(ports))
	for _, dryRun := range []bool{true, false} {
		desired := desiredListenerSet(ea, gatewayNamespace, ports)
		applied, err := r.applyGatewayObject(ctx, ea, liveSet, desired, dryRun)
		if err != nil {
			return r.gatewayRenderFailed(ctx, ea, desired, err)
		}
		listenerSet = applied.(*gatewayv1.ListenerSet)
		for i, route := range desiredRoutes(ea, listenerSet.Name, endpoint.Name, ports) {
			if routes[i], err = r.applyGatewayObject(ctx, ea, liveRoutes[i], route, dryRun); err != nil {
				return r.gatewayRenderFailed(ctx, ea, route, err)
			}
		}
	}
	if err := r.pruneGatewayObjects(ctx, ea, append(slices.Clone(routes), listenerSet)); err != nil {
		return ctrl.Result{}, err
	}
	ea.Status.RouteName = routes[0].GetName()

	// What the Gateway refuses is kept, unlike what admission refuses. Its
	// verdict, such as a hostname or port another listener holds, exists only
	// on the live objects, and they can still be accepted once the other
	// listener is gone. A refused listener serves nothing meanwhile.
	gateway := gatewayNamespace + "/" + gatewayName
	if problem := listenerSetProblem(listenerSet, gateway); problem != "" {
		setUnprovisioned(ea, cozyv1alpha1.ReasonListenerNotAccepted, fmt.Sprintf("ListenerSet %s: %s", listenerSet.Name, problem))
		return r.settled(r.gatewayWatched), nil
	}
	for i, route := range routes {
		if problem := routeProblem(route, listenerSet.Name, listenerName(ports[i]), gateway); problem != "" {
			setUnprovisioned(ea, cozyv1alpha1.ReasonRouteNotAccepted, fmt.Sprintf("%s %s: %s", routeGVK(ea).Kind, route.GetName(), problem))
			return r.settled(r.gatewayWatched), nil
		}
	}
	message := fmt.Sprintf("Gateway %s accepted ListenerSet %s and its routes", gateway, listenerSet.Name) + gatewayProvisionedMessageSuffix
	if ea.Spec.Gateway.Protocol == cozyv1alpha1.GatewayProtocolTLSPassthrough {
		message += fmt.Sprintf(passthroughCertificateMessage, ea.Spec.Gateway.Hostname)
	}
	setCondition(ea, cozyv1alpha1.ConditionProvisioned, metav1.ConditionTrue, cozyv1alpha1.ReasonProvisioned, message)
	ea.Status.URL = gatewayURL(ea.Spec.Gateway, ports[0])
	return r.settled(r.gatewayWatched), nil
}

// protocolUnsupported names the application kinds that are known not to work
// behind a Gateway with the requested protocol, and what to use instead. An
// endpoint does not declare the protocol it speaks, so everything else is
// published as asked.
func protocolUnsupported(ea *cozyv1alpha1.EndpointAttachment) string {
	switch kind := ea.Spec.ApplicationRef.Kind; {
	case kind == "Kafka":
		return "Kafka clients connect to every broker at its own address, which one hostname on a Gateway does not give them; use the loadBalancer member"
	case kind == "MariaDB" && ea.Spec.Gateway.Protocol == cozyv1alpha1.GatewayProtocolTLSPassthrough:
		return "a MariaDB server speaks first and negotiates TLS in-band, so the connection carries no SNI to route on; use protocol TCP or the loadBalancer member"
	}
	return ""
}

// tcpHostnameProblem says why a TCP attachment may not claim its hostname, and
// is empty when it may. Neither a TCP listener nor a TCPRoute carries the
// hostname, so no admission policy sees it, while status.url reports it. A
// TLSPassthrough hostname is left to the policies, which judge the rendered
// objects. As in the route hostname policy, a tenant namespace without the
// label owns no hostname, and platform namespaces are not held to one.
func tcpHostnameProblem(ea *cozyv1alpha1.EndpointAttachment, namespace *corev1.Namespace) string {
	if ea.Spec.Gateway.Protocol != cozyv1alpha1.GatewayProtocolTCP || !strings.HasPrefix(namespace.Name, tenantNamespacePrefix) {
		return ""
	}
	host := strings.ToLower(namespace.Labels[hostNamespaceLabel])
	if host == "" {
		return fmt.Sprintf("hostname %s cannot be published: namespace %s carries no %s label", ea.Spec.Gateway.Hostname, namespace.Name, hostNamespaceLabel)
	}
	if hostname := strings.ToLower(ea.Spec.Gateway.Hostname); hostname != host && !strings.HasSuffix(hostname, "."+host) {
		return fmt.Sprintf("hostname %s must equal %s or end with .%s (namespace %s carries label %s=%s)", ea.Spec.Gateway.Hostname, host, host, namespace.Name, hostNamespaceLabel, host)
	}
	return ""
}

// gatewayPorts lists the endpoint's TCP ports, in the Service's order.
func gatewayPorts(endpoint *corev1.Service) []int32 {
	if isSentinelOnly(endpoint) {
		return nil
	}
	var ports []int32
	for _, p := range endpoint.Spec.Ports {
		if normProto(p.Protocol) == corev1.ProtocolTCP {
			ports = append(ports, p.Port)
		}
	}
	return ports
}

// portReserved reports a port one of the Gateway's own listeners holds. TLS
// passthrough shares 443 with them, because listeners of one port are told
// apart by SNI hostname; a TCP listener has none.
func portReserved(protocol cozyv1alpha1.GatewayProtocol, port int32) bool {
	return port == gatewayHTTPPort || (port == gatewayHTTPSPort && protocol == cozyv1alpha1.GatewayProtocolTCP)
}

func gatewayURL(gw *cozyv1alpha1.GatewayAttachment, port int32) string {
	scheme := "tls"
	if gw.Protocol == cozyv1alpha1.GatewayProtocolTCP {
		scheme = "tcp"
	}
	return fmt.Sprintf("%s://%s:%d", scheme, gw.Hostname, port)
}

func routeGVK(ea *cozyv1alpha1.EndpointAttachment) schema.GroupVersionKind {
	if ea.Spec.Gateway.Protocol == cozyv1alpha1.GatewayProtocolTCP {
		return tcpRouteGVK
	}
	return tlsRouteGVK
}

func listenerName(port int32) gatewayv1.SectionName {
	return gatewayv1.SectionName(fmt.Sprintf("port-%d", port))
}

func gatewayObjectMeta(ea *cozyv1alpha1.EndpointAttachment) metav1.ObjectMeta {
	return metav1.ObjectMeta{
		Namespace:       ea.Namespace,
		GenerateName:    childGenerateName(ea.Name),
		Labels:          map[string]string{OwnerLabel: ownerLabelValue(ea.Name)},
		OwnerReferences: []metav1.OwnerReference{controllerOwnerReference(ea)},
	}
}

// desiredListenerSet builds the attachment's listeners. Fields the apiserver
// defaults are spelled out, here and in the routes: a desired value left unset
// would differ from the stored one on every reconcile.
func desiredListenerSet(ea *cozyv1alpha1.EndpointAttachment, gatewayNamespace string, ports []int32) *gatewayv1.ListenerSet {
	ls := &gatewayv1.ListenerSet{
		ObjectMeta: gatewayObjectMeta(ea),
		Spec: gatewayv1.ListenerSetSpec{
			ParentRef: gatewayv1.ParentGatewayReference{
				Group:     new(gatewayv1.Group(gatewayv1.GroupName)),
				Kind:      new(gatewayv1.Kind("Gateway")),
				Namespace: new(gatewayv1.Namespace(gatewayNamespace)),
				Name:      gatewayName,
			},
		},
	}
	for _, port := range ports {
		listener := gatewayv1.ListenerEntry{
			Name:     listenerName(port),
			Port:     port,
			Protocol: gatewayv1.TCPProtocolType,
			AllowedRoutes: &gatewayv1.AllowedRoutes{
				Namespaces: &gatewayv1.RouteNamespaces{From: new(gatewayv1.NamespacesFromSame)},
			},
		}
		if ea.Spec.Gateway.Protocol == cozyv1alpha1.GatewayProtocolTLSPassthrough {
			listener.Protocol = gatewayv1.TLSProtocolType
			listener.Hostname = new(gatewayv1.Hostname(ea.Spec.Gateway.Hostname))
			listener.TLS = &gatewayv1.ListenerTLSConfig{Mode: new(gatewayv1.TLSModePassthrough)}
		}
		ls.Spec.Listeners = append(ls.Spec.Listeners, listener)
	}
	return ls
}

// desiredRoutes builds one route per port, in the order of ports.
func desiredRoutes(ea *cozyv1alpha1.EndpointAttachment, listenerSet, service string, ports []int32) []client.Object {
	routes := make([]client.Object, 0, len(ports))
	for _, port := range ports {
		objectMeta := gatewayObjectMeta(ea)
		common := gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{{
			Group:       new(gatewayv1.Group(gatewayv1.GroupName)),
			Kind:        new(gatewayv1.Kind(listenerSetGVK.Kind)),
			Name:        gatewayv1.ObjectName(listenerSet),
			SectionName: new(listenerName(port)),
		}}}
		backends := []gatewayv1.BackendRef{{
			BackendObjectReference: gatewayv1.BackendObjectReference{
				Group: new(gatewayv1.Group("")),
				Kind:  new(gatewayv1.Kind("Service")),
				Name:  gatewayv1.ObjectName(service),
				Port:  new(port),
			},
			Weight: new(int32(1)),
		}}
		if ea.Spec.Gateway.Protocol == cozyv1alpha1.GatewayProtocolTCP {
			routes = append(routes, &gatewayv1alpha2.TCPRoute{
				ObjectMeta: objectMeta,
				Spec: gatewayv1alpha2.TCPRouteSpec{
					CommonRouteSpec: common,
					Rules:           []gatewayv1alpha2.TCPRouteRule{{BackendRefs: backends}},
				},
			})
			continue
		}
		routes = append(routes, &gatewayv1.TLSRoute{
			ObjectMeta: objectMeta,
			Spec: gatewayv1.TLSRouteSpec{
				CommonRouteSpec: common,
				Hostnames:       []gatewayv1.Hostname{gatewayv1.Hostname(ea.Spec.Gateway.Hostname)},
				Rules:           []gatewayv1.TLSRouteRule{{BackendRefs: backends}},
			},
		})
	}
	return routes
}

// liveGatewayObjects returns the ListenerSet and, in the order of ports, the
// routes this attachment already has; what it lacks is nil. A route belongs to
// the port of the listener it names. As for the rendered Service, a missing
// object is rechecked past the cache before the caller creates one, and of
// duplicates the oldest counts.
func (r *Reconciler) liveGatewayObjects(ctx context.Context, ea *cozyv1alpha1.EndpointAttachment, ports []int32) (client.Object, []client.Object, error) {
	readers := []client.Reader{r.Client}
	if r.Reader != nil {
		readers = append(readers, r.Reader)
	}
	var listenerSet client.Object
	var routes []client.Object
	for _, reader := range readers {
		owned, err := r.ownedGatewayObjects(ctx, reader, ea)
		if err != nil {
			return nil, nil, err
		}
		slices.SortFunc(owned, func(a, b client.Object) int {
			return cmp.Or(a.GetCreationTimestamp().Compare(b.GetCreationTimestamp().Time), strings.Compare(a.GetName(), b.GetName()))
		})
		listenerSet, routes = nil, make([]client.Object, len(ports))
		for _, o := range slices.Backward(owned) {
			if _, ok := o.(*gatewayv1.ListenerSet); ok {
				listenerSet = o
				continue
			}
			for i, port := range ports {
				if routeSection(o) == listenerName(port) {
					routes[i] = o
				}
			}
		}
		if listenerSet != nil && !slices.Contains(routes, nil) {
			break
		}
	}
	return listenerSet, routes, nil
}

// routeSection is the listener a rendered route attaches to.
func routeSection(route client.Object) gatewayv1.SectionName {
	var refs []gatewayv1.ParentReference
	switch o := route.(type) {
	case *gatewayv1.TLSRoute:
		refs = o.Spec.ParentRefs
	case *gatewayv1alpha2.TCPRoute:
		refs = o.Spec.ParentRefs
	}
	if len(refs) == 0 || refs[0].SectionName == nil {
		return ""
	}
	return *refs[0].SectionName
}

// applyGatewayObject creates the object, or brings the live one to the desired
// spec, and returns what the API answered. A dry run stores nothing, leaves
// live as it was and returns the error the write would get.
func (r *Reconciler) applyGatewayObject(ctx context.Context, ea *cozyv1alpha1.EndpointAttachment, live, desired client.Object, dryRun bool) (client.Object, error) {
	var createOpts []client.CreateOption
	var updateOpts []client.UpdateOption
	if dryRun {
		createOpts, updateOpts = append(createOpts, client.DryRunAll), append(updateOpts, client.DryRunAll)
	}
	if live == nil {
		if err := r.Create(ctx, desired, createOpts...); err != nil {
			return nil, err
		}
		if !dryRun {
			r.event(ea, corev1.EventTypeNormal, "Rendered", "rendered %s", describeGatewayObject(desired))
		}
		return desired, nil
	}
	live = live.DeepCopyObject().(client.Object)
	if !syncGatewayObject(live, desired) {
		return live, nil
	}
	if err := r.Update(ctx, live, updateOpts...); err != nil {
		return nil, err
	}
	return live, nil
}

// syncGatewayObject copies the fields this controller owns, the whole spec and
// the ownership label, onto the live object and reports whether any changed.
func syncGatewayObject(live, desired client.Object) bool {
	changed := false
	if want := desired.GetLabels()[OwnerLabel]; live.GetLabels()[OwnerLabel] != want {
		labels := copyMap(live.GetLabels())
		if labels == nil {
			labels = map[string]string{}
		}
		labels[OwnerLabel] = want
		live.SetLabels(labels)
		changed = true
	}
	switch want := desired.(type) {
	case *gatewayv1.ListenerSet:
		if have := live.(*gatewayv1.ListenerSet); !equality.Semantic.DeepEqual(have.Spec, want.Spec) {
			have.Spec = want.Spec
			changed = true
		}
	case *gatewayv1.TLSRoute:
		if have := live.(*gatewayv1.TLSRoute); !equality.Semantic.DeepEqual(have.Spec, want.Spec) {
			have.Spec = want.Spec
			changed = true
		}
	case *gatewayv1alpha2.TCPRoute:
		if have := live.(*gatewayv1alpha2.TCPRoute); !equality.Semantic.DeepEqual(have.Spec, want.Spec) {
			have.Spec = want.Spec
			changed = true
		}
	}
	return changed
}

func gatewayObjectKind(o client.Object) string {
	switch o.(type) {
	case *gatewayv1.ListenerSet:
		return listenerSetGVK.Kind
	case *gatewayv1alpha2.TCPRoute:
		return tcpRouteGVK.Kind
	default:
		return tlsRouteGVK.Kind
	}
}

// describeGatewayObject names an object, by its kind alone while the apiserver
// has not named it.
func describeGatewayObject(o client.Object) string {
	return strings.TrimSpace(gatewayObjectKind(o) + " " + o.GetName())
}

// gatewayRenderFailed reports an object that could not be written. A write the
// API refused carries the refusal, which is where a hostname outside the
// tenant's own surfaces, and withdraws everything rendered earlier, so that a
// refused attachment holds no name or port on the Gateway and leaves no route.
func (r *Reconciler) gatewayRenderFailed(ctx context.Context, ea *cozyv1alpha1.EndpointAttachment, o client.Object, err error) (ctrl.Result, error) {
	what := gatewayObjectKind(o)
	setUnprovisioned(ea, cozyv1alpha1.ReasonRenderFailed, withoutGeneratedNames(ea, fmt.Sprintf("rendering the %s failed: %v", what, err)))
	err = fmt.Errorf("render %s: %w", what, err)
	if refusedByAPI(err) {
		if _, werr := r.withdrawGateway(ctx, ea); werr != nil {
			return ctrl.Result{}, errors.Join(err, werr)
		}
	}
	return ctrl.Result{}, err
}

// withoutGeneratedNames masks the names the apiserver generated for this
// attachment's objects. A refused object is named anew on every attempt, and a
// message that changed with it would be a status write, whose event brings the
// next attempt at once instead of after the retry's backoff. The class is the
// alphabet the apiserver draws the five characters from.
func withoutGeneratedNames(ea *cozyv1alpha1.EndpointAttachment, message string) string {
	prefix := childGenerateName(ea.Name)
	return regexp.MustCompile(regexp.QuoteMeta(prefix)+`[bcdfghjklmnpqrstvwxz2456789]{5}\b`).ReplaceAllLiteralString(message, prefix+"*")
}

// refusedByAPI tells a write the apiserver or its admission turned down from
// one that failed in passing, such as a conflict or a timeout, which must not
// take a working listener down. An admission policy answers Invalid unless it
// names another reason, a webhook Forbidden.
func refusedByAPI(err error) bool {
	return apierrors.IsInvalid(err) || apierrors.IsForbidden(err) || apierrors.IsBadRequest(err)
}

func (r *Reconciler) liveReader() client.Reader {
	if r.Reader != nil {
		return r.Reader
	}
	return r.Client
}

// ownedGatewayObjects lists the ListenerSets and routes rendered for an
// attachment. Identity is the controller owner reference, so an object that
// only carries the ownership label is never adopted. The protocol is
// immutable, so one route kind can hold any. A kind the cluster does not serve
// holds nothing.
func (r *Reconciler) ownedGatewayObjects(ctx context.Context, reader client.Reader, ea *cozyv1alpha1.EndpointAttachment) ([]client.Object, error) {
	var routes client.ObjectList = &gatewayv1.TLSRouteList{}
	if ea.Spec.Gateway.Protocol == cozyv1alpha1.GatewayProtocolTCP {
		routes = &gatewayv1alpha2.TCPRouteList{}
	}
	var owned []client.Object
	for _, list := range []client.ObjectList{routes, &gatewayv1.ListenerSetList{}} {
		if err := reader.List(ctx, list, client.InNamespace(ea.Namespace)); err != nil {
			if isNoKindMatch(err) {
				continue
			}
			return nil, err
		}
		if err := meta.EachListItem(list, func(item runtime.Object) error {
			if o := item.(client.Object); isControlledBy(o, ea) {
				owned = append(owned, o)
			}
			return nil
		}); err != nil {
			return nil, err
		}
	}
	return owned, nil
}

// pruneGatewayObjects removes the routes of ports the endpoint no longer has,
// and duplicates.
func (r *Reconciler) pruneGatewayObjects(ctx context.Context, ea *cozyv1alpha1.EndpointAttachment, keep []client.Object) error {
	owned, err := r.ownedGatewayObjects(ctx, r.Client, ea)
	if err != nil {
		return err
	}
	kept := map[string]bool{}
	for _, o := range keep {
		kept[describeGatewayObject(o)] = true
	}
	for _, o := range owned {
		if kept[describeGatewayObject(o)] {
			continue
		}
		if err := r.withdrawGatewayObject(ctx, ea, o); err != nil {
			return err
		}
	}
	return nil
}

func (r *Reconciler) withdrawGatewayObject(ctx context.Context, ea *cozyv1alpha1.EndpointAttachment, o client.Object) error {
	if !o.GetDeletionTimestamp().IsZero() {
		return nil
	}
	if err := r.Delete(ctx, o); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("withdraw %s: %w", describeGatewayObject(o), err)
	}
	r.event(ea, corev1.EventTypeNormal, "Withdrawn", "withdrew %s", describeGatewayObject(o))
	return nil
}

// withdrawGateway removes the routes and the ListenerSet, clears the status
// fields that name them, and reports whether there was anything to remove. It
// reads past the cache, which may not show an object the previous reconcile
// created.
func (r *Reconciler) withdrawGateway(ctx context.Context, ea *cozyv1alpha1.EndpointAttachment) (bool, error) {
	owned, err := r.ownedGatewayObjects(ctx, r.liveReader(), ea)
	if err != nil {
		return false, err
	}
	for _, o := range owned {
		if err := r.withdrawGatewayObject(ctx, ea, o); err != nil {
			return true, err
		}
	}
	ea.Status.RouteName = ""
	ea.Status.URL = ""
	return len(owned) > 0, nil
}

// refuseGateway reports why the endpoint is not published and withdraws what
// an earlier state of it had published.
func (r *Reconciler) refuseGateway(ctx context.Context, ea *cozyv1alpha1.EndpointAttachment, reason, message string) (ctrl.Result, error) {
	setUnprovisioned(ea, reason, message)
	_, err := r.withdrawGateway(ctx, ea)
	return ctrl.Result{}, err
}

// detachGateway is the endpoint-absent path. No address outlives the endpoint
// here, so once the objects are gone only the status still tells an endpoint
// that went away from one that never resolved: a Detached attachment stays so
// until its endpoint returns.
func (r *Reconciler) detachGateway(ctx context.Context, ea *cozyv1alpha1.EndpointAttachment, reason string) (ctrl.Result, error) {
	previous := meta.FindStatusCondition(ea.Status.Conditions, cozyv1alpha1.ConditionProvisioned)
	published := ea.Status.RouteName != "" || (previous != nil && previous.Reason == cozyv1alpha1.ReasonEndpointDetached)
	found, err := r.withdrawGateway(ctx, ea)
	switch {
	case err != nil:
		setUnprovisioned(ea, cozyv1alpha1.ReasonWithdrawalPending,
			fmt.Sprintf("endpoint is absent; withdrawing what was published is pending (%v)", err))
	case found || published:
		setUnprovisioned(ea, cozyv1alpha1.ReasonEndpointDetached, "endpoint is absent; what was published is withdrawn")
	default:
		setUnprovisioned(ea, reason, "nothing rendered: the endpoint did not resolve")
	}
	return ctrl.Result{}, err
}

// listenerSetProblem says why the ListenerSet is not serving, in the Gateway's
// own words, and is empty when it is. A ListenerSet may be accepted with some
// of its listeners refused, so a conflicting listener counts by itself.
func listenerSetProblem(ls *gatewayv1.ListenerSet, gateway string) string {
	refused := refusedListener(ls)
	for _, condType := range []gatewayv1.ListenerSetConditionType{gatewayv1.ListenerSetConditionAccepted, gatewayv1.ListenerSetConditionProgrammed} {
		problem := conditionProblem(ls.Status.Conditions, string(condType), ls.Generation, gateway)
		if problem == "" {
			continue
		}
		if refused != "" {
			problem += "; " + refused
		}
		return problem
	}
	return refused
}

func refusedListener(ls *gatewayv1.ListenerSet) string {
	for _, l := range ls.Status.Listeners {
		for _, c := range l.Conditions {
			if c.ObservedGeneration != ls.Generation {
				continue
			}
			var bad metav1.ConditionStatus
			switch gatewayv1.ListenerEntryConditionType(c.Type) {
			case gatewayv1.ListenerEntryConditionConflicted:
				bad = metav1.ConditionTrue
			case gatewayv1.ListenerEntryConditionAccepted, gatewayv1.ListenerEntryConditionProgrammed:
				bad = metav1.ConditionFalse
			default:
				continue
			}
			if c.Status == bad {
				return fmt.Sprintf("listener %s: %s", l.Name, describeCondition(c))
			}
		}
	}
	return ""
}

// routeProblem says why the route is not attached to its listener, and is
// empty when it is.
func routeProblem(route client.Object, listenerSet string, section gatewayv1.SectionName, gateway string) string {
	var parents []gatewayv1.RouteParentStatus
	switch o := route.(type) {
	case *gatewayv1.TLSRoute:
		parents = o.Status.Parents
	case *gatewayv1alpha2.TCPRoute:
		parents = o.Status.Parents
	}
	for _, p := range parents {
		ref := p.ParentRef
		if ref.Kind == nil || string(*ref.Kind) != listenerSetGVK.Kind || string(ref.Name) != listenerSet ||
			ref.SectionName == nil || *ref.SectionName != section {
			continue
		}
		return conditionProblem(p.Conditions, string(gatewayv1.RouteConditionAccepted), route.GetGeneration(), gateway)
	}
	return fmt.Sprintf("Gateway %s has not reported on it yet", gateway)
}

// conditionProblem is empty when the condition is true for this generation: a
// verdict on an earlier spec says nothing about the current one. A missing
// verdict names the Gateway it is due from, because the namespace label may
// point at a namespace that has none.
func conditionProblem(conditions []metav1.Condition, condType string, generation int64, gateway string) string {
	c := meta.FindStatusCondition(conditions, condType)
	switch {
	case c == nil || c.ObservedGeneration != generation:
		return fmt.Sprintf("Gateway %s has not reported %s for it yet", gateway, condType)
	case c.Status != metav1.ConditionTrue:
		return describeCondition(*c)
	}
	return ""
}

func describeCondition(c metav1.Condition) string {
	return strings.TrimSuffix(fmt.Sprintf("%s=%s, %s: %s", c.Type, c.Status, c.Reason, c.Message), ": ")
}

// mapNamespace enqueues the gateway attachments of a namespace whose Gateway
// or domain changed.
func (r *Reconciler) mapNamespace(ctx context.Context, o client.Object) []reconcile.Request {
	list := &cozyv1alpha1.EndpointAttachmentList{}
	if err := r.List(ctx, list, client.InNamespace(o.GetName())); err != nil {
		return nil
	}
	var out []reconcile.Request
	for i := range list.Items {
		if list.Items[i].Spec.Gateway != nil {
			out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&list.Items[i])})
		}
	}
	return out
}

func gatewayLabelsChanged() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return false },
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			before, after := e.ObjectOld.GetLabels(), e.ObjectNew.GetLabels()
			return before[gatewayNamespaceLabel] != after[gatewayNamespaceLabel] || before[hostNamespaceLabel] != after[hostNamespaceLabel]
		},
	}
}
