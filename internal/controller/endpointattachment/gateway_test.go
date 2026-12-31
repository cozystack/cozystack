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
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiextensions "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/defaulting"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	runtimeschema "k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/json"
	utilrand "k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	gatewayv1alpha2 "sigs.k8s.io/gateway-api/apis/v1alpha2"
	"sigs.k8s.io/yaml"

	cozyv1alpha1 "github.com/cozystack/cozystack/api/localsdn/v1alpha1"
)

const (
	gatewayNS = "tenant-root"
	dbHost    = "mydb.foo.example.org"
)

func gatewayScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := newScheme(t)
	if err := gatewayv1.Install(s); err != nil {
		t.Fatal(err)
	}
	if err := gatewayv1alpha2.Install(s); err != nil {
		t.Fatal(err)
	}
	return s
}

// newGatewayClient serves the given Gateway API kinds, all three when none is
// named.
func newGatewayClient(t *testing.T, funcs interceptor.Funcs, served []runtimeschema.GroupVersionKind, objs ...client.Object) client.Client {
	t.Helper()
	if served == nil {
		served = []runtimeschema.GroupVersionKind{listenerSetGVK, tlsRouteGVK, tcpRouteGVK}
	}
	mapper := meta.NewDefaultRESTMapper(nil)
	for _, gvk := range served {
		mapper.Add(gvk, meta.RESTScopeNamespace)
	}
	return fake.NewClientBuilder().
		WithScheme(gatewayScheme(t)).
		WithRESTMapper(mapper).
		WithStatusSubresource(&cozyv1alpha1.EndpointAttachment{}, &gatewayv1.ListenerSet{}, &gatewayv1.TLSRoute{}, &gatewayv1alpha2.TCPRoute{}).
		WithObjects(objs...).
		WithInterceptorFuncs(funcs).
		Build()
}

func tenantNamespace(gateway string) *corev1.Namespace {
	n := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns, Labels: map[string]string{hostNamespaceLabel: "foo.example.org"}}}
	if gateway != "" {
		n.Labels[gatewayNamespaceLabel] = gateway
	}
	return n
}

func gatewayAttachment(kind string, protocol cozyv1alpha1.GatewayProtocol) *cozyv1alpha1.EndpointAttachment {
	ea := attachment("mydb-public", "ea-1", kind, "mydb", "db-mydb", cozyv1alpha1.LoadBalancerAttachment{})
	ea.Spec.LoadBalancer = nil
	ea.Spec.Gateway = &cozyv1alpha1.GatewayAttachment{Hostname: dbHost, Protocol: protocol}
	return ea
}

// gatewayObjects is a resolvable application of the attachment's kind whose
// endpoint has the given TCP ports, in a namespace a Gateway serves.
func gatewayObjects(ea *cozyv1alpha1.EndpointAttachment, ports ...int32) []client.Object {
	kind := ea.Spec.ApplicationRef.Kind
	return []client.Object{
		tenantNamespace(gatewayNS),
		helmRelease("db-mydb", "hr-1", kind, "mydb"),
		endpoint("db-mydb", kind, "mydb", map[string]string{"role": "primary"}, ports...),
		ea,
	}
}

func listenerSets(t *testing.T, c client.Client) []gatewayv1.ListenerSet {
	t.Helper()
	list := &gatewayv1.ListenerSetList{}
	if err := c.List(context.TODO(), list); err != nil {
		t.Fatal(err)
	}
	return list.Items
}

func tlsRoutes(t *testing.T, c client.Client) []gatewayv1.TLSRoute {
	t.Helper()
	list := &gatewayv1.TLSRouteList{}
	if err := c.List(context.TODO(), list); err != nil {
		t.Fatal(err)
	}
	return list.Items
}

func tcpRoutes(t *testing.T, c client.Client) []gatewayv1alpha2.TCPRoute {
	t.Helper()
	list := &gatewayv1alpha2.TCPRouteList{}
	if err := c.List(context.TODO(), list); err != nil {
		t.Fatal(err)
	}
	return list.Items
}

func expectNoGatewayObjects(t *testing.T, c client.Client) {
	t.Helper()
	if ls, tls, tcp := len(listenerSets(t, c)), len(tlsRoutes(t, c)), len(tcpRoutes(t, c)); ls+tls+tcp != 0 {
		t.Fatalf("expected no Gateway API objects, got %d ListenerSets, %d TLSRoutes, %d TCPRoutes", ls, tls, tcp)
	}
}

func condition(condType string, status metav1.ConditionStatus, reason, message string, generation int64) metav1.Condition {
	return metav1.Condition{Type: condType, Status: status, Reason: reason, Message: message, ObservedGeneration: generation, LastTransitionTime: metav1.Now()}
}

func setListenerSetStatus(t *testing.T, c client.Client, status gatewayv1.ListenerSetStatus) {
	t.Helper()
	all := listenerSets(t, c)
	if len(all) != 1 {
		t.Fatalf("expected one ListenerSet, got %d", len(all))
	}
	all[0].Status = status
	if err := c.Status().Update(context.TODO(), &all[0]); err != nil {
		t.Fatal(err)
	}
}

func acceptListenerSet(t *testing.T, c client.Client) {
	t.Helper()
	g := listenerSets(t, c)[0].Generation
	setListenerSetStatus(t, c, gatewayv1.ListenerSetStatus{Conditions: []metav1.Condition{
		condition("Accepted", metav1.ConditionTrue, "Accepted", "", g),
		condition("Programmed", metav1.ConditionTrue, "Programmed", "", g),
	}})
}

// parentStatus is the verdict a Gateway writes for each parentRef of a route.
func parentStatus(refs []gatewayv1.ParentReference, c metav1.Condition) gatewayv1.RouteStatus {
	var out gatewayv1.RouteStatus
	for _, ref := range refs {
		out.Parents = append(out.Parents, gatewayv1.RouteParentStatus{
			ParentRef: ref, ControllerName: "example.org/gateway", Conditions: []metav1.Condition{c},
		})
	}
	return out
}

func setRouteStatuses(t *testing.T, c client.Client, status metav1.ConditionStatus, reason, message string) {
	t.Helper()
	for _, route := range tlsRoutes(t, c) {
		route.Status.RouteStatus = parentStatus(route.Spec.ParentRefs, condition("Accepted", status, reason, message, route.Generation))
		if err := c.Status().Update(context.TODO(), &route); err != nil {
			t.Fatal(err)
		}
	}
	for _, route := range tcpRoutes(t, c) {
		route.Status.RouteStatus = parentStatus(route.Spec.ParentRefs, condition("Accepted", status, reason, message, route.Generation))
		if err := c.Status().Update(context.TODO(), &route); err != nil {
			t.Fatal(err)
		}
	}
}

func provisionedMessage(t *testing.T, ea *cozyv1alpha1.EndpointAttachment) string {
	t.Helper()
	c := meta.FindStatusCondition(ea.Status.Conditions, cozyv1alpha1.ConditionProvisioned)
	if c == nil {
		t.Fatalf("no Provisioned condition: %+v", ea.Status)
	}
	return c.Message
}

// TestGatewayTLSPassthrough walks resolve, render and report for a database
// published by SNI.
func TestGatewayTLSPassthrough(t *testing.T) {
	ea := gatewayAttachment("Postgres", cozyv1alpha1.GatewayProtocolTLSPassthrough)
	c := newGatewayClient(t, interceptor.Funcs{}, nil, gatewayObjects(ea, 5432)...)

	got := run(t, c, nil, ea)
	expectCondition(t, got, cozyv1alpha1.ConditionResolved, metav1.ConditionTrue, cozyv1alpha1.ReasonResolved)
	expectCondition(t, got, cozyv1alpha1.ConditionProvisioned, metav1.ConditionFalse, cozyv1alpha1.ReasonListenerNotAccepted)
	if msg := provisionedMessage(t, got); !strings.Contains(msg, "tenant-root/cozystack") {
		t.Fatalf("message %q does not name the Gateway it waits for", msg)
	}

	ls := listenerSets(t, c)[0]
	if !strings.HasPrefix(ls.Name, "mydb-public-") || ls.Namespace != ns || !isControlledBy(&ls, ea) {
		t.Fatalf("ListenerSet identity: %+v", ls.ObjectMeta)
	}
	if p := ls.Spec.ParentRef; p.Name != "cozystack" || *p.Namespace != gatewayNS || *p.Kind != "Gateway" {
		t.Fatalf("parentRef = %+v", p)
	}
	if len(ls.Spec.Listeners) != 1 {
		t.Fatalf("listeners = %+v", ls.Spec.Listeners)
	}
	l := ls.Spec.Listeners[0]
	if l.Port != 5432 || l.Protocol != gatewayv1.TLSProtocolType || *l.TLS.Mode != gatewayv1.TLSModePassthrough ||
		*l.Hostname != dbHost || *l.AllowedRoutes.Namespaces.From != gatewayv1.NamespacesFromSame {
		t.Fatalf("listener = %+v", l)
	}

	route := tlsRoutes(t, c)[0]
	if !strings.HasPrefix(route.Name, "mydb-public-") || !isControlledBy(&route, ea) {
		t.Fatalf("route identity: %+v", route.ObjectMeta)
	}
	if !reflect.DeepEqual(route.Spec.Hostnames, []gatewayv1.Hostname{dbHost}) {
		t.Fatalf("hostnames = %v", route.Spec.Hostnames)
	}
	if p := route.Spec.ParentRefs[0]; *p.Kind != "ListenerSet" || string(p.Name) != ls.Name || *p.SectionName != l.Name {
		t.Fatalf("parentRef = %+v", p)
	}
	if b := route.Spec.Rules[0].BackendRefs[0]; b.Name != "db-mydb" || *b.Port != 5432 {
		t.Fatalf("backendRef = %+v", b)
	}

	acceptListenerSet(t, c)
	got = run(t, c, nil, ea)
	expectCondition(t, got, cozyv1alpha1.ConditionProvisioned, metav1.ConditionFalse, cozyv1alpha1.ReasonRouteNotAccepted)

	setRouteStatuses(t, c, metav1.ConditionTrue, "Accepted", "")
	got = run(t, c, nil, ea)
	expectCondition(t, got, cozyv1alpha1.ConditionProvisioned, metav1.ConditionTrue, cozyv1alpha1.ReasonProvisioned)
	if msg := provisionedMessage(t, got); !strings.Contains(msg, "certificate, which must carry hostname "+dbHost) {
		t.Fatalf("message %q does not say what the certificate must carry", msg)
	}
	if got.Status.Phase != cozyv1alpha1.EndpointAttachmentAttached {
		t.Fatalf("phase = %s", got.Status.Phase)
	}
	if got.Status.RouteName != route.Name || got.Status.URL != "tls://mydb.foo.example.org:5432" {
		t.Fatalf("status = %+v", got.Status)
	}
	if got.Status.ServiceName != "" || got.Status.ClaimName != "" || got.Status.Addresses != nil {
		t.Fatalf("a gateway attachment holds no address: %+v", got.Status)
	}
	if n := len(renderedServices(t, c, ea)); n != 0 {
		t.Fatalf("a gateway attachment renders no Service, got %d", n)
	}
}

// TestGatewayMultiPortTCP: every TCP port gets its own listener and route, a
// UDP port gets neither, and the routes follow the endpoint's ports.
func TestGatewayMultiPortTCP(t *testing.T) {
	ea := gatewayAttachment("Redis", cozyv1alpha1.GatewayProtocolTCP)
	objs := gatewayObjects(ea, 6379, 26379)
	ep := objs[2].(*corev1.Service)
	ep.Spec.Ports = append(ep.Spec.Ports, corev1.ServicePort{Name: "gossip", Port: 7946, Protocol: corev1.ProtocolUDP})
	c := newGatewayClient(t, interceptor.Funcs{}, nil, objs...)
	run(t, c, nil, ea)

	ls := listenerSets(t, c)[0]
	if len(ls.Spec.Listeners) != 2 {
		t.Fatalf("listeners = %+v", ls.Spec.Listeners)
	}
	for i, port := range []int32{6379, 26379} {
		l := ls.Spec.Listeners[i]
		if l.Port != port || l.Protocol != gatewayv1.TCPProtocolType || l.Hostname != nil || l.TLS != nil {
			t.Fatalf("listener %d = %+v", i, l)
		}
	}
	names := map[int32]string{}
	for _, route := range tcpRoutes(t, c) {
		port := *route.Spec.Rules[0].BackendRefs[0].Port
		if section := routeSection(&route); section != listenerName(port) {
			t.Fatalf("route to port %d attaches to listener %s", port, section)
		}
		names[port] = route.Name
	}
	if len(names) != 2 || names[6379] == "" || names[26379] == "" {
		t.Fatalf("routes = %v", names)
	}
	acceptListenerSet(t, c)
	setRouteStatuses(t, c, metav1.ConditionTrue, "Accepted", "")
	got := run(t, c, nil, ea)
	expectCondition(t, got, cozyv1alpha1.ConditionProvisioned, metav1.ConditionTrue, cozyv1alpha1.ReasonProvisioned)
	if got.Status.RouteName != names[6379] || got.Status.URL != "tcp://mydb.foo.example.org:6379" {
		t.Fatalf("status = %+v", got.Status)
	}

	live := &corev1.Service{}
	if err := c.Get(context.TODO(), client.ObjectKeyFromObject(ep), live); err != nil {
		t.Fatal(err)
	}
	live.Spec.Ports = live.Spec.Ports[:1]
	if err := c.Update(context.TODO(), live); err != nil {
		t.Fatal(err)
	}
	got = run(t, c, nil, ea)
	routes := tcpRoutes(t, c)
	if len(routes) != 1 || routes[0].Name != names[6379] || got.Status.RouteName != names[6379] {
		t.Fatalf("a port that left the endpoint keeps its route: %d routes, status %+v", len(routes), got.Status)
	}
	if n := len(listenerSets(t, c)[0].Spec.Listeners); n != 1 {
		t.Fatalf("listeners = %d, want 1", n)
	}
}

// TestGatewayRefusals: what cannot be published is refused with a reason,
// while the endpoint itself stays resolved, and nothing is rendered.
func TestGatewayRefusals(t *testing.T) {
	const tls, tcp = cozyv1alpha1.GatewayProtocolTLSPassthrough, cozyv1alpha1.GatewayProtocolTCP
	tests := []struct {
		name     string
		kind     string
		protocol cozyv1alpha1.GatewayProtocol
		ports    []int32
		mutate   func([]client.Object)
		reason   string // empty when the attachment is rendered
		message  string
	}{
		{name: "port 80 with passthrough", kind: "Harbor", protocol: tls, ports: []int32{80}, reason: cozyv1alpha1.ReasonPortReserved, message: "port 80"},
		{name: "port 80 with TCP", kind: "Harbor", protocol: tcp, ports: []int32{80}, reason: cozyv1alpha1.ReasonPortReserved, message: "port 80"},
		{name: "port 443 with TCP", kind: "Harbor", protocol: tcp, ports: []int32{443}, reason: cozyv1alpha1.ReasonPortReserved, message: "port 443"},
		{name: "a reserved port beside a free one", kind: "Harbor", protocol: tls, ports: []int32{5432, 80}, reason: cozyv1alpha1.ReasonPortReserved, message: "port 80"},
		{name: "port 443 with passthrough", kind: "Harbor", protocol: tls, ports: []int32{443}},
		{name: "Kafka with passthrough", kind: "Kafka", protocol: tls, ports: []int32{9094}, reason: cozyv1alpha1.ReasonProtocolUnsupported, message: "loadBalancer"},
		{name: "Kafka with TCP", kind: "Kafka", protocol: tcp, ports: []int32{9094}, reason: cozyv1alpha1.ReasonProtocolUnsupported, message: "loadBalancer"},
		{name: "MariaDB with passthrough", kind: "MariaDB", protocol: tls, ports: []int32{3306}, reason: cozyv1alpha1.ReasonProtocolUnsupported, message: "TCP"},
		{name: "MariaDB with TCP", kind: "MariaDB", protocol: tcp, ports: []int32{3306}},
		{name: "no gateway label", kind: "Postgres", protocol: tls, ports: []int32{5432},
			mutate: func(o []client.Object) { o[0] = tenantNamespace("") }, reason: cozyv1alpha1.ReasonGatewayNotFound, message: gatewayNamespaceLabel},
		{name: "UDP only", kind: "Postgres", protocol: tcp, ports: []int32{53},
			mutate: func(o []client.Object) { o[2].(*corev1.Service).Spec.Ports[0].Protocol = corev1.ProtocolUDP }, reason: cozyv1alpha1.ReasonNothingToPublish, message: "no TCP port"},
		{name: "placeholder port", kind: "VMInstance", protocol: tcp, ports: []int32{SentinelPort}, reason: cozyv1alpha1.ReasonNothingToPublish, message: "no TCP port"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ea := gatewayAttachment(tt.kind, tt.protocol)
			objs := gatewayObjects(ea, tt.ports...)
			if tt.mutate != nil {
				tt.mutate(objs)
			}
			c := newGatewayClient(t, interceptor.Funcs{}, nil, objs...)
			got := run(t, c, nil, ea)
			expectCondition(t, got, cozyv1alpha1.ConditionResolved, metav1.ConditionTrue, cozyv1alpha1.ReasonResolved)
			if tt.reason == "" {
				if n := len(listenerSets(t, c)); n != 1 {
					t.Fatalf("expected the attachment to render, got %d ListenerSets", n)
				}
				return
			}
			expectCondition(t, got, cozyv1alpha1.ConditionProvisioned, metav1.ConditionFalse, tt.reason)
			if msg := provisionedMessage(t, got); !strings.Contains(msg, tt.message) {
				t.Fatalf("message %q does not name %q", msg, tt.message)
			}
			expectNoGatewayObjects(t, c)
		})
	}
}

// TestGatewayTCPHostname: a TCP hostname reaches no object admission could
// judge, so the controller holds it to the namespace's domain itself.
func TestGatewayTCPHostname(t *testing.T) {
	const outside, unlabelled = "must equal foo.example.org or end with .foo.example.org", "carries no " + hostNamespaceLabel
	tests := []struct {
		name     string
		hostname string
		host     string // host label value; empty leaves the label out
		refused  string // a fragment of the message, empty when rendered
	}{
		{name: "under the domain", hostname: "mydb.foo.example.org", host: "foo.example.org"},
		{name: "the domain itself", hostname: "foo.example.org", host: "foo.example.org"},
		{name: "label in upper case", hostname: "mydb.foo.example.org", host: "Foo.example.org"},
		{name: "another domain", hostname: "dashboard.example.org", host: "foo.example.org", refused: outside},
		{name: "suffix without the dot", hostname: "evilfoo.example.org", host: "foo.example.org", refused: outside},
		{name: "no host label", hostname: "mydb.foo.example.org", refused: unlabelled},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ea := gatewayAttachment("MariaDB", cozyv1alpha1.GatewayProtocolTCP)
			ea.Spec.Gateway.Hostname = tt.hostname
			objs := gatewayObjects(ea, 3306)
			labels := objs[0].GetLabels()
			delete(labels, hostNamespaceLabel)
			if tt.host != "" {
				labels[hostNamespaceLabel] = tt.host
			}
			c := newGatewayClient(t, interceptor.Funcs{}, nil, objs...)
			got := run(t, c, nil, ea)
			if tt.refused == "" {
				if ls, routes := len(listenerSets(t, c)), len(tcpRoutes(t, c)); ls != 1 || routes != 1 {
					t.Fatalf("got %d ListenerSets and %d TCPRoutes, want one of each", ls, routes)
				}
				return
			}
			expectCondition(t, got, cozyv1alpha1.ConditionProvisioned, metav1.ConditionFalse, cozyv1alpha1.ReasonRenderFailed)
			if msg := provisionedMessage(t, got); !strings.Contains(msg, tt.refused) {
				t.Errorf("message %q does not say %q", msg, tt.refused)
			}
			if got.Status.URL != "" {
				t.Errorf("url = %s for a refused hostname", got.Status.URL)
			}
			expectNoGatewayObjects(t, c)
		})
	}

	platform := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "cozy-system"}}
	if msg := tcpHostnameProblem(gatewayAttachment("MariaDB", cozyv1alpha1.GatewayProtocolTCP), platform); msg != "" {
		t.Errorf("platform namespace refused: %s", msg)
	}
}

// TestGatewayLabelFollowed: the ListenerSet moves with the namespace's
// Gateway and is withdrawn when no Gateway serves the namespace any more.
func TestGatewayLabelFollowed(t *testing.T) {
	ea := gatewayAttachment("Postgres", cozyv1alpha1.GatewayProtocolTLSPassthrough)
	c := newGatewayClient(t, interceptor.Funcs{}, nil, gatewayObjects(ea, 5432)...)
	run(t, c, nil, ea)

	relabel := func(gateway string) {
		n := &corev1.Namespace{}
		if err := c.Get(context.TODO(), client.ObjectKey{Name: ns}, n); err != nil {
			t.Fatal(err)
		}
		n.Labels = tenantNamespace(gateway).Labels
		if err := c.Update(context.TODO(), n); err != nil {
			t.Fatal(err)
		}
	}
	relabel(ns)
	run(t, c, nil, ea)
	if got := *listenerSets(t, c)[0].Spec.ParentRef.Namespace; got != ns {
		t.Fatalf("parentRef.namespace = %s, want %s", got, ns)
	}
	relabel("")
	got := run(t, c, nil, ea)
	expectCondition(t, got, cozyv1alpha1.ConditionProvisioned, metav1.ConditionFalse, cozyv1alpha1.ReasonGatewayNotFound)
	expectNoGatewayObjects(t, c)
	if got.Status.RouteName != "" || got.Status.URL != "" {
		t.Fatalf("status still names what was withdrawn: %+v", got.Status)
	}
}

func TestGatewayLabelChangesEnqueue(t *testing.T) {
	with, without := tenantNamespace(gatewayNS), tenantNamespace("")
	p := gatewayLabelsChanged()
	if !p.Update(event.UpdateEvent{ObjectOld: without, ObjectNew: with}) {
		t.Error("a new gateway label must enqueue")
	}
	otherHost := tenantNamespace(gatewayNS)
	otherHost.Labels[hostNamespaceLabel] = "bar.example.org"
	if !p.Update(event.UpdateEvent{ObjectOld: with, ObjectNew: otherHost}) {
		t.Error("a new host label must enqueue")
	}
	if p.Update(event.UpdateEvent{ObjectOld: with, ObjectNew: with}) {
		t.Error("an unrelated namespace update must not enqueue")
	}
	gw := gatewayAttachment("Postgres", cozyv1alpha1.GatewayProtocolTCP)
	c := newGatewayClient(t, interceptor.Funcs{}, nil, gw, dbAttachment())
	reqs := (&Reconciler{Client: c}).mapNamespace(context.TODO(), with)
	if len(reqs) != 1 || reqs[0].Name != gw.Name {
		t.Errorf("requests = %v, want the gateway attachment alone", reqs)
	}
}

// TestGatewayVerdictIsSurfaced: a refusal reaches the attachment in the
// Gateway's own words, wherever in the status it was written.
func TestGatewayVerdictIsSurfaced(t *testing.T) {
	accepted := condition("Accepted", metav1.ConditionTrue, "Accepted", "", 0)
	programmed := condition("Programmed", metav1.ConditionTrue, "Programmed", "", 0)
	// The URL is reported while the Gateway serves the attachment and only then;
	// the route stays named, since it is still there to look at.
	attach := func(t *testing.T, c client.Client, ea *cozyv1alpha1.EndpointAttachment) {
		t.Helper()
		if got := run(t, c, nil, ea); got.Status.URL != "" {
			t.Errorf("url = %s before the Gateway reported", got.Status.URL)
		}
		acceptListenerSet(t, c)
		setRouteStatuses(t, c, metav1.ConditionTrue, "Accepted", "")
		if got := run(t, c, nil, ea); got.Status.URL == "" {
			t.Fatalf("no url on an attached endpoint: %+v", got.Status)
		}
	}
	expectNoURL := func(t *testing.T, got *cozyv1alpha1.EndpointAttachment) {
		t.Helper()
		if got.Status.URL != "" || got.Status.RouteName == "" {
			t.Errorf("url = %q, routeName = %q, want only the route named", got.Status.URL, got.Status.RouteName)
		}
	}
	conflict := gatewayv1.ListenerEntryStatus{Name: "port-5432", Conditions: []metav1.Condition{
		condition("Conflicted", metav1.ConditionTrue, "HostnameConflict", "held by an older listener", 0),
	}}
	tests := []struct {
		name   string
		status gatewayv1.ListenerSetStatus
		want   []string
	}{
		{name: "namespace not allowed", status: gatewayv1.ListenerSetStatus{Conditions: []metav1.Condition{
			condition("Accepted", metav1.ConditionFalse, "NotAllowed", "not allowed by allowedListeners", 0), programmed,
		}}, want: []string{"NotAllowed", "not allowed by allowedListeners"}},
		{name: "not programmed", status: gatewayv1.ListenerSetStatus{Conditions: []metav1.Condition{
			accepted, condition("Programmed", metav1.ConditionFalse, "ParentNotProgrammed", "no address assigned", 0),
		}}, want: []string{"ParentNotProgrammed", "no address assigned"}},
		{name: "all listeners conflicted", status: gatewayv1.ListenerSetStatus{Conditions: []metav1.Condition{
			condition("Accepted", metav1.ConditionFalse, "ListenersNotValid", "invalid listeners", 0), programmed,
		}, Listeners: []gatewayv1.ListenerEntryStatus{conflict}}, want: []string{"ListenersNotValid", "held by an older listener"}},
		{name: "one listener conflicted in an accepted set", status: gatewayv1.ListenerSetStatus{
			Conditions: []metav1.Condition{accepted, programmed}, Listeners: []gatewayv1.ListenerEntryStatus{conflict},
		}, want: []string{"port-5432", "held by an older listener"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ea := gatewayAttachment("Postgres", cozyv1alpha1.GatewayProtocolTLSPassthrough)
			c := newGatewayClient(t, interceptor.Funcs{}, nil, gatewayObjects(ea, 5432)...)
			attach(t, c, ea)
			setListenerSetStatus(t, c, tt.status)
			got := run(t, c, nil, ea)
			expectCondition(t, got, cozyv1alpha1.ConditionProvisioned, metav1.ConditionFalse, cozyv1alpha1.ReasonListenerNotAccepted)
			expectNoURL(t, got)
			if ls, routes := len(listenerSets(t, c)), len(tlsRoutes(t, c)); ls != 1 || routes != 1 {
				t.Errorf("got %d ListenerSets and %d TLSRoutes, want both kept to carry the verdict", ls, routes)
			}
			for _, want := range tt.want {
				if msg := provisionedMessage(t, got); !strings.Contains(msg, want) {
					t.Errorf("message %q does not carry %q", msg, want)
				}
			}
		})
	}
	t.Run("route refused", func(t *testing.T) {
		ea := gatewayAttachment("Postgres", cozyv1alpha1.GatewayProtocolTCP)
		c := newGatewayClient(t, interceptor.Funcs{}, nil, gatewayObjects(ea, 5432)...)
		attach(t, c, ea)
		setRouteStatuses(t, c, metav1.ConditionFalse, "NotAllowedByListeners", "route kind is not allowed")
		got := run(t, c, nil, ea)
		expectCondition(t, got, cozyv1alpha1.ConditionProvisioned, metav1.ConditionFalse, cozyv1alpha1.ReasonRouteNotAccepted)
		expectNoURL(t, got)
		if msg := provisionedMessage(t, got); !strings.Contains(msg, "route kind is not allowed") {
			t.Errorf("message = %q", msg)
		}
	})
}

// TestGatewayVerdictNeedsThisGeneration: an acceptance of an earlier spec must
// not attach the current one.
func TestGatewayVerdictNeedsThisGeneration(t *testing.T) {
	ls := &gatewayv1.ListenerSet{ObjectMeta: metav1.ObjectMeta{Generation: 2}}
	ls.Status.Conditions = []metav1.Condition{
		condition("Accepted", metav1.ConditionTrue, "Accepted", "", 1),
		condition("Programmed", metav1.ConditionTrue, "Programmed", "", 1),
	}
	if listenerSetProblem(ls, "tenant-root/cozystack") == "" {
		t.Error("a ListenerSet accepted at generation 1 reads as accepted at generation 2")
	}
	route := &gatewayv1.TLSRoute{ObjectMeta: metav1.ObjectMeta{Generation: 2}}
	refs := []gatewayv1.ParentReference{{Kind: new(gatewayv1.Kind("ListenerSet")), Name: "x", SectionName: new(listenerName(5432))}}
	route.Status.RouteStatus = parentStatus(refs, condition("Accepted", metav1.ConditionTrue, "Accepted", "", 1))
	if routeProblem(route, "x", listenerName(5432), "tenant-root/cozystack") == "" {
		t.Error("a route accepted at generation 1 reads as accepted at generation 2")
	}
	route.Generation = 1
	if p := routeProblem(route, "x", listenerName(5432), "tenant-root/cozystack"); p != "" {
		t.Errorf("accepted route reported as %q", p)
	}
	if routeProblem(route, "x", listenerName(9187), "tenant-root/cozystack") == "" {
		t.Error("an acceptance by another listener must not count")
	}
}

// TestGatewayDetachAndReattach: an endpoint that goes away takes the listener
// and the route with it. Nothing is held afterwards, so staying Detached over
// later reconciles depends on the status alone.
func TestGatewayDetachAndReattach(t *testing.T) {
	ea := gatewayAttachment("Postgres", cozyv1alpha1.GatewayProtocolTLSPassthrough)
	objs := gatewayObjects(ea, 5432)
	c := newGatewayClient(t, interceptor.Funcs{}, nil, objs...)
	run(t, c, nil, ea)
	if err := c.Delete(context.TODO(), objs[2]); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		got := run(t, c, nil, ea)
		if got.Status.Phase != cozyv1alpha1.EndpointAttachmentDetached {
			t.Fatalf("reconcile %d: phase = %s, want Detached (%+v)", i, got.Status.Phase, got.Status.Conditions)
		}
		expectCondition(t, got, cozyv1alpha1.ConditionResolved, metav1.ConditionFalse, cozyv1alpha1.ReasonEndpointNotFound)
		expectNoGatewayObjects(t, c)
		if got.Status.RouteName != "" || got.Status.URL != "" {
			t.Fatalf("status still names what was withdrawn: %+v", got.Status)
		}
	}

	if err := c.Create(context.TODO(), endpoint("db-mydb", "Postgres", "mydb", map[string]string{"role": "primary"}, 5432)); err != nil {
		t.Fatal(err)
	}
	run(t, c, nil, ea)
	acceptListenerSet(t, c)
	setRouteStatuses(t, c, metav1.ConditionTrue, "Accepted", "")
	if got := run(t, c, nil, ea); got.Status.Phase != cozyv1alpha1.EndpointAttachmentAttached || got.Status.RouteName == "" {
		t.Fatalf("not re-attached: %+v", got.Status)
	}
}

// TestGatewayNeverResolvedIsPending: Detached is for an endpoint that went
// away, not for one that never was.
func TestGatewayNeverResolvedIsPending(t *testing.T) {
	ea := gatewayAttachment("Postgres", cozyv1alpha1.GatewayProtocolTLSPassthrough)
	c := newGatewayClient(t, interceptor.Funcs{}, nil, tenantNamespace(gatewayNS), helmRelease("db-mydb", "hr-1", "Postgres", "mydb"), ea)
	for range 2 {
		got := run(t, c, nil, ea)
		if got.Status.Phase != cozyv1alpha1.EndpointAttachmentPending {
			t.Fatalf("phase = %s, want Pending", got.Status.Phase)
		}
		expectCondition(t, got, cozyv1alpha1.ConditionProvisioned, metav1.ConditionFalse, cozyv1alpha1.ReasonEndpointNotFound)
	}
}

// TestGatewayKindsNotServed: without either kind nothing is rendered, not even
// the half the cluster could store, and the attachment polls for the kind.
func TestGatewayKindsNotServed(t *testing.T) {
	tests := []struct {
		name    string
		served  []runtimeschema.GroupVersionKind
		missing string
	}{
		{name: "no ListenerSet", served: []runtimeschema.GroupVersionKind{tlsRouteGVK, tcpRouteGVK}, missing: "ListenerSet"},
		{name: "no TCPRoute", served: []runtimeschema.GroupVersionKind{listenerSetGVK, tlsRouteGVK}, missing: "TCPRoute"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ea := gatewayAttachment("Postgres", cozyv1alpha1.GatewayProtocolTCP)
			// A list of a kind the cluster does not serve fails the way the
			// real client's does.
			unserved := interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				kind := ""
				switch list.(type) {
				case *gatewayv1.ListenerSetList:
					kind = "ListenerSet"
				case *gatewayv1alpha2.TCPRouteList:
					kind = "TCPRoute"
				}
				if kind == tt.missing {
					return &meta.NoKindMatchError{GroupKind: runtimeschema.GroupKind{Group: gatewayv1.GroupName, Kind: kind}}
				}
				return c.List(ctx, list, opts...)
			}, Create: func(_ context.Context, _ client.WithWatch, o client.Object, _ ...client.CreateOption) error {
				t.Errorf("created %T on a cluster that does not serve %s", o, tt.missing)
				return nil
			}}
			c := newGatewayClient(t, unserved, tt.served, gatewayObjects(ea, 5432)...)
			res, err := reconcileOnce(&Reconciler{Client: c}, ea)
			if err != nil {
				t.Fatal(err)
			}
			if res.RequeueAfter != requeueBackstop {
				t.Errorf("RequeueAfter = %s, want %s", res.RequeueAfter, requeueBackstop)
			}
			got := getAttachment(t, c, ea)
			expectCondition(t, got, cozyv1alpha1.ConditionProvisioned, metav1.ConditionFalse, cozyv1alpha1.ReasonDatapathUnavailable)
			if msg := provisionedMessage(t, got); !strings.Contains(msg, tt.missing) {
				t.Errorf("message %q does not name %s", msg, tt.missing)
			}
		})
	}
}

// TestLoadBalancerTouchesNoGatewayObject: the loadBalancer path must keep
// working on a cluster with no Gateway API, so it neither reads nor writes any
// of its kinds, attached or detached.
func TestLoadBalancerTouchesNoGatewayObject(t *testing.T) {
	check := func(o runtime.Object) {
		switch o.(type) {
		case *gatewayv1.ListenerSet, *gatewayv1.ListenerSetList, *gatewayv1.TLSRoute, *gatewayv1.TLSRouteList, *gatewayv1alpha2.TCPRoute, *gatewayv1alpha2.TCPRouteList:
			t.Errorf("loadBalancer path touched %T", o)
		}
	}
	funcs := interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, o client.Object, opts ...client.GetOption) error {
			check(o)
			return c.Get(ctx, key, o, opts...)
		},
		List: func(ctx context.Context, c client.WithWatch, l client.ObjectList, opts ...client.ListOption) error {
			check(l)
			return c.List(ctx, l, opts...)
		},
		Create: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.CreateOption) error {
			check(o)
			return c.Create(ctx, o, opts...)
		},
	}
	ea := dbAttachment()
	objs := dbObjects(ea)
	c := newGatewayClient(t, funcs, nil, append(objs, tenantNamespace(gatewayNS))...)
	got := run(t, c, nil, ea)
	onlyRendered(t, c, ea)
	if got.Status.RouteName != "" || got.Status.URL != "" {
		t.Errorf("status = %+v", got.Status)
	}
	if err := c.Delete(context.TODO(), objs[1]); err != nil {
		t.Fatal(err)
	}
	run(t, c, nil, ea)
}

// TestGatewayAdmissionRefusalLeavesNothing: a policy that refuses one of the
// objects is heard by the tenant, and neither a listener nor a route is left,
// whichever object was refused and whether or not they were live before. A
// refused retry must not write any either: its deletion would enqueue the next.
// Once admission lets the objects through, all of them are rendered.
func TestGatewayAdmissionRefusalLeavesNothing(t *testing.T) {
	const verdict = "hostname is outside the tenant's host"
	for _, refusedKind := range []string{"TLSRoute", "ListenerSet"} {
		for _, wasLive := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/live=%v", refusedKind, wasLive), func(t *testing.T) {
				refusing := !wasLive
				writes := 0
				admit := func(o client.Object, dryRun []string) error {
					kind := ""
					switch o.(type) {
					case *gatewayv1.TLSRoute, *gatewayv1.ListenerSet:
						kind = gatewayObjectKind(o)
					}
					if !refusing || kind == "" {
						return nil
					}
					// The first port's route passes, so that a refusal in the
					// middle of the set is covered too.
					if kind == refusedKind && routeSection(o) != listenerName(5432) {
						return apierrors.NewInvalid(runtimeschema.GroupKind{Group: gatewayv1.GroupName, Kind: kind}, o.GetName(),
							field.ErrorList{field.Forbidden(field.NewPath("spec"), verdict)})
					}
					if len(dryRun) == 0 {
						writes++
					}
					return nil
				}
				ea := gatewayAttachment("Postgres", cozyv1alpha1.GatewayProtocolTLSPassthrough)
				objs := gatewayObjects(ea, 5432, 9187)
				foreign := &gatewayv1.TLSRoute{ObjectMeta: metav1.ObjectMeta{
					Namespace: ns, Name: "foreign", Labels: map[string]string{OwnerLabel: ea.Name},
				}}
				c := newGatewayClient(t, interceptor.Funcs{
					Create: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.CreateOption) error {
						if err := admit(o, (&client.CreateOptions{}).ApplyOptions(opts).DryRun); err != nil {
							return err
						}
						return c.Create(ctx, o, opts...)
					},
					Update: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.UpdateOption) error {
						if err := admit(o, (&client.UpdateOptions{}).ApplyOptions(opts).DryRun); err != nil {
							return err
						}
						return c.Update(ctx, o, opts...)
					},
				}, nil, append(objs, foreign)...)
				expectRendered := func() {
					t.Helper()
					if ls, routes := len(listenerSets(t, c)), len(tlsRoutes(t, c)); ls != 1 || routes != 3 {
						t.Fatalf("got %d ListenerSets and %d TLSRoutes, want 1 and 2 beside the foreign one", ls, routes)
					}
				}
				if wasLive {
					run(t, c, nil, ea)
					expectRendered()
					// A new port makes the next reconcile write both kinds.
					ep := &corev1.Service{}
					if err := c.Get(context.TODO(), client.ObjectKeyFromObject(objs[2]), ep); err != nil {
						t.Fatal(err)
					}
					ep.Spec.Ports[1].Port = 9188
					if err := c.Update(context.TODO(), ep); err != nil {
						t.Fatal(err)
					}
					refusing = true
				}
				for range 3 {
					if _, err := reconcileOnce(&Reconciler{Client: c}, ea); !apierrors.IsInvalid(err) {
						t.Fatalf("the refusal must be returned for a retry, got %v", err)
					}
					got := getAttachment(t, c, ea)
					expectCondition(t, got, cozyv1alpha1.ConditionProvisioned, metav1.ConditionFalse, cozyv1alpha1.ReasonRenderFailed)
					if msg := provisionedMessage(t, got); !strings.Contains(msg, verdict) {
						t.Errorf("message = %q", msg)
					}
					if got.Status.RouteName != "" || got.Status.URL != "" {
						t.Errorf("status names what is not published: %+v", got.Status)
					}
					if n := len(listenerSets(t, c)); n != 0 {
						t.Errorf("a refused attachment holds %d ListenerSets", n)
					}
					if left := tlsRoutes(t, c); len(left) != 1 || left[0].Name != foreign.Name {
						t.Errorf("a refused attachment must leave only the foreign route, got %d routes", len(left))
					}
				}
				if writes != 0 {
					t.Errorf("%d writes while refused", writes)
				}
				refusing = false
				run(t, c, nil, ea)
				expectRendered()
			})
		}
	}
}

// TestGatewayRefusalSettles: the apiserver names a refused object anew on every
// attempt and quotes that name. The attachment must read the same after each,
// or its own status write would enqueue the next attempt without a backoff.
func TestGatewayRefusalSettles(t *testing.T) {
	for _, refusedKind := range []string{"TLSRoute", "ListenerSet"} {
		for _, wasLive := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/live=%v", refusedKind, wasLive), func(t *testing.T) {
				refusing, writes := !wasLive, 0
				refuse := func(o client.Object) error {
					switch o.(type) {
					case *gatewayv1.TLSRoute, *gatewayv1.ListenerSet:
					default:
						return nil
					}
					if !refusing || gatewayObjectKind(o) != refusedKind {
						return nil
					}
					name := o.GetName()
					if name == "" {
						name = o.GetGenerateName() + utilrand.String(5)
					}
					why := "hostname is outside the tenant's host"
					if route, ok := o.(*gatewayv1.TLSRoute); ok {
						why += ", parent " + string(route.Spec.ParentRefs[0].Name)
					}
					return apierrors.NewForbidden(runtimeschema.GroupResource{Group: gatewayv1.GroupName, Resource: refusedKind}, name, errors.New(why))
				}
				ea := gatewayAttachment("Postgres", cozyv1alpha1.GatewayProtocolTLSPassthrough)
				objs := gatewayObjects(ea, 5432)
				c := newGatewayClient(t, interceptor.Funcs{
					Create: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.CreateOption) error {
						if err := refuse(o); err != nil {
							return err
						}
						// Unlike the fake client, the apiserver answers a dry
						// run with a generated name too.
						if o.GetName() == "" {
							o.SetName(o.GetGenerateName() + utilrand.String(5))
						}
						return c.Create(ctx, o, opts...)
					},
					Update: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.UpdateOption) error {
						if err := refuse(o); err != nil {
							return err
						}
						return c.Update(ctx, o, opts...)
					},
					SubResourcePatch: func(ctx context.Context, c client.Client, sub string, o client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
						writes++
						return c.SubResource(sub).Patch(ctx, o, patch, opts...)
					},
				}, nil, objs...)
				if wasLive {
					run(t, c, nil, ea)
					ep := &corev1.Service{}
					if err := c.Get(context.TODO(), client.ObjectKeyFromObject(objs[2]), ep); err != nil {
						t.Fatal(err)
					}
					ep.Spec.Ports[0].Port = 5433
					if err := c.Update(context.TODO(), ep); err != nil {
						t.Fatal(err)
					}
					refusing, writes = true, 0
				}
				for range 5 {
					if _, err := reconcileOnce(&Reconciler{Client: c}, ea); !apierrors.IsForbidden(err) {
						t.Fatalf("the refusal must be returned for a retry with backoff, got %v", err)
					}
				}
				got := getAttachment(t, c, ea)
				expectCondition(t, got, cozyv1alpha1.ConditionProvisioned, metav1.ConditionFalse, cozyv1alpha1.ReasonRenderFailed)
				if msg := provisionedMessage(t, got); !strings.Contains(msg, `"mydb-public-*" is forbidden: hostname is outside`) {
					t.Errorf("message = %q", msg)
				}
				if writes != 1 {
					t.Errorf("%d status writes over 5 refusals, want 1", writes)
				}
			})
		}
	}
}

// TestGatewayPassingFailureKeepsTheListener: a write that failed without being
// refused must not take a working listener down.
func TestGatewayPassingFailureKeepsTheListener(t *testing.T) {
	failing := false
	ea := gatewayAttachment("Postgres", cozyv1alpha1.GatewayProtocolTLSPassthrough)
	objs := gatewayObjects(ea, 5432)
	c := newGatewayClient(t, interceptor.Funcs{Update: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.UpdateOption) error {
		if _, ok := o.(*gatewayv1.ListenerSet); ok && failing {
			return apierrors.NewConflict(runtimeschema.GroupResource{Resource: "listenersets"}, o.GetName(), errors.New("stale"))
		}
		return c.Update(ctx, o, opts...)
	}}, nil, objs...)
	run(t, c, nil, ea)
	ep := &corev1.Service{}
	if err := c.Get(context.TODO(), client.ObjectKeyFromObject(objs[2]), ep); err != nil {
		t.Fatal(err)
	}
	ep.Spec.Ports[0].Port = 5433
	if err := c.Update(context.TODO(), ep); err != nil {
		t.Fatal(err)
	}
	failing = true
	if _, err := reconcileOnce(&Reconciler{Client: c}, ea); !apierrors.IsConflict(err) {
		t.Fatalf("err = %v", err)
	}
	if n := len(listenerSets(t, c)); n != 1 {
		t.Fatalf("got %d ListenerSets, want the live one kept", n)
	}
}

// TestGatewayForeignObjectIsNotAdopted: an object that carries the ownership
// label, or even the attachment's name, without its owner reference is left as
// it is, on render and on detach.
func TestGatewayForeignObjectIsNotAdopted(t *testing.T) {
	ea := gatewayAttachment("Postgres", cozyv1alpha1.GatewayProtocolTLSPassthrough)
	foreign := &gatewayv1.ListenerSet{ObjectMeta: metav1.ObjectMeta{
		Namespace: ns, Name: ea.Name, Labels: map[string]string{OwnerLabel: ea.Name},
	}}
	objs := append(gatewayObjects(ea, 5432), foreign)
	c := newGatewayClient(t, interceptor.Funcs{}, nil, objs...)
	run(t, c, nil, ea)
	if n := len(listenerSets(t, c)); n != 2 {
		t.Fatalf("got %d ListenerSets, want the attachment's own beside the foreign one", n)
	}
	if err := c.Delete(context.TODO(), objs[2]); err != nil {
		t.Fatal(err)
	}
	run(t, c, nil, ea)
	left := listenerSets(t, c)
	if len(left) != 1 || left[0].Name != foreign.Name || len(left[0].Spec.Listeners) != 0 || len(left[0].OwnerReferences) != 0 {
		t.Fatalf("foreign ListenerSet was touched: %+v", left)
	}
}

// TestGatewayWaitsForATerminatingObject: a listener still being removed holds
// its port, and an update of it would be lost.
func TestGatewayWaitsForATerminatingObject(t *testing.T) {
	ea := gatewayAttachment("Postgres", cozyv1alpha1.GatewayProtocolTLSPassthrough)
	c := newGatewayClient(t, interceptor.Funcs{}, nil, gatewayObjects(ea, 5432)...)
	old := desiredListenerSet(ea, gatewayNS, []int32{5432})
	old.Finalizers = []string{"example.org/hold"}
	if err := c.Create(context.TODO(), old); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(context.TODO(), old); err != nil {
		t.Fatal(err)
	}
	res, err := reconcileOnce(&Reconciler{Client: c, gatewayWatched: true}, ea)
	if err != nil {
		t.Fatal(err)
	}
	if res.RequeueAfter != withdrawalRequeue {
		t.Errorf("RequeueAfter = %s", res.RequeueAfter)
	}
	got := getAttachment(t, c, ea)
	expectCondition(t, got, cozyv1alpha1.ConditionProvisioned, metav1.ConditionFalse, cozyv1alpha1.ReasonWithdrawalPending)
	if msg := provisionedMessage(t, got); !strings.Contains(msg, "ListenerSet "+old.Name) {
		t.Errorf("message %q does not name what it waits for", msg)
	}
	if n := len(listenerSets(t, c)); n != 1 {
		t.Errorf("got %d ListenerSets, want no second one beside the terminating", n)
	}
}

// TestGatewayRendersOnce: generated names do not collide, so a cache that has
// not seen what the previous reconcile created must not lead to a second set,
// and duplicates are collapsed to the oldest.
func TestGatewayRendersOnce(t *testing.T) {
	ea := gatewayAttachment("Postgres", cozyv1alpha1.GatewayProtocolTLSPassthrough)
	api := newGatewayClient(t, interceptor.Funcs{}, nil, gatewayObjects(ea, 5432, 9187)...)
	stale := interceptor.NewClient(api.(client.WithWatch), interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
		switch list.(type) {
		case *gatewayv1.ListenerSetList, *gatewayv1.TLSRouteList:
			return nil
		}
		return c.List(ctx, list, opts...)
	}})
	for range 2 {
		if _, err := reconcileOnce(&Reconciler{Client: stale, Reader: api}, ea); err != nil {
			t.Fatal(err)
		}
	}
	if ls, routes := len(listenerSets(t, api)), len(tlsRoutes(t, api)); ls != 1 || routes != 2 {
		t.Fatalf("got %d ListenerSets and %d TLSRoutes behind a stale cache, want 1 and 2", ls, routes)
	}

	kept := listenerSets(t, api)[0].Name
	later := metav1.NewTime(time.Now().Add(time.Hour))
	set := desiredListenerSet(ea, gatewayNS, []int32{5432, 9187})
	set.Name, set.CreationTimestamp = "a-duplicate", later
	route := desiredRoutes(ea, set.Name, "db-mydb", []int32{5432})[0]
	route.SetName("a-duplicate")
	route.SetCreationTimestamp(later)
	for _, o := range []client.Object{set, route} {
		if err := api.Create(context.TODO(), o); err != nil {
			t.Fatal(err)
		}
	}
	run(t, api, nil, ea)
	sets, routes := listenerSets(t, api), tlsRoutes(t, api)
	if len(sets) != 1 || sets[0].Name != kept || len(routes) != 2 {
		t.Fatalf("duplicates were not collapsed to the oldest: %d ListenerSets (%s, want %s), %d TLSRoutes", len(sets), sets[0].Name, kept, len(routes))
	}
	for _, route := range routes {
		if route.Name == "a-duplicate" || string(route.Spec.ParentRefs[0].Name) != kept {
			t.Fatalf("route %s attaches to %s, want the kept ListenerSet %s", route.Name, route.Spec.ParentRefs[0].Name, kept)
		}
	}
}

// TestGatewayPortClaimEndpoint: admission refuses the combination, and the
// controller must not follow it into the path that reads loadBalancer.
func TestGatewayPortClaimEndpoint(t *testing.T) {
	ea := gatewayAttachment("VMInstance", cozyv1alpha1.GatewayProtocolTCP)
	ea.Spec.Endpoint = cozyv1alpha1.EndpointReference{PortClaimRef: &cozyv1alpha1.LocalPortClaimReference{Name: "box"}}
	served := []runtimeschema.GroupVersionKind{listenerSetGVK, tcpRouteGVK, portClaimGVK, floatingIPGVK}
	c := newGatewayClient(t, interceptor.Funcs{}, served, append(gatewayObjects(ea, 22), portClaim("box", "mydb", vpcName, vpcIP))...)
	got := run(t, c, nil, ea)
	expectCondition(t, got, cozyv1alpha1.ConditionResolved, metav1.ConditionFalse, cozyv1alpha1.ReasonRenderFailed)
	expectNoGatewayObjects(t, c)
}

// TestGatewaySettles: a second reconcile writes nothing, a drifted object is
// restored, and polling stops only when the kinds are watched.
func TestGatewaySettles(t *testing.T) {
	updates := 0
	ea := gatewayAttachment("Postgres", cozyv1alpha1.GatewayProtocolTLSPassthrough)
	c := newGatewayClient(t, interceptor.Funcs{Update: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.UpdateOption) error {
		updates++
		return c.Update(ctx, o, opts...)
	}}, nil, gatewayObjects(ea, 5432, 9187)...)
	run(t, c, nil, ea)
	for _, watched := range []bool{false, true} {
		res, err := reconcileOnce(&Reconciler{Client: c, gatewayWatched: watched}, ea)
		if err != nil {
			t.Fatal(err)
		}
		if watched != (res == ctrl.Result{}) {
			t.Errorf("gatewayWatched=%v: result = %+v", watched, res)
		}
	}
	if updates != 0 {
		t.Fatalf("%d updates on unchanged objects", updates)
	}
	route := tlsRoutes(t, c)[0]
	route.Spec.Hostnames = []gatewayv1.Hostname{"other.example.org"}
	if err := c.Update(context.TODO(), &route); err != nil {
		t.Fatal(err)
	}
	run(t, c, nil, ea)
	for _, route := range tlsRoutes(t, c) {
		if route.Spec.Hostnames[0] != dbHost {
			t.Fatalf("route %s was not restored: %v", route.Name, route.Spec.Hostnames)
		}
	}
}

// gatewayCRDs is the Gateway API bundle the platform ships.
const gatewayCRDs = "../../../packages/system/gateway-api-crds/templates/crds-experimental.yaml"

func shippedSchema(t *testing.T, gvk runtimeschema.GroupVersionKind) *apiextensionsv1.JSONSchemaProps {
	t.Helper()
	raw, err := os.ReadFile(gatewayCRDs)
	if err != nil {
		t.Fatal(err)
	}
	for _, doc := range strings.Split(string(raw), "\n---\n") {
		var crd apiextensionsv1.CustomResourceDefinition
		if err := yaml.Unmarshal([]byte(doc), &crd); err != nil || crd.Spec.Names.Kind != gvk.Kind {
			continue
		}
		for _, v := range crd.Spec.Versions {
			if v.Name == gvk.Version && v.Served {
				return v.Schema.OpenAPIV3Schema
			}
		}
	}
	t.Fatalf("the shipped bundle does not serve %s", gvk)
	return nil
}

// TestGatewayObjectsMatchTheShippedCRDs: the apiserver accepts what is
// rendered, for every name an attachment may have, and defaults nothing in it.
// A defaulted field would make every reconcile rewrite the object.
func TestGatewayObjectsMatchTheShippedCRDs(t *testing.T) {
	admission := map[string]*admissionCheck{}
	structurals := map[string]*schema.Structural{}
	for _, gvk := range []runtimeschema.GroupVersionKind{listenerSetGVK, tlsRouteGVK, tcpRouteGVK} {
		props := shippedSchema(t, gvk)
		admission[gvk.Kind] = compile(t, props)
		var internal apiextensions.JSONSchemaProps
		if err := apiextensionsv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(props, &internal, nil); err != nil {
			t.Fatal(err)
		}
		structural, err := schema.NewStructural(&internal)
		if err != nil {
			t.Fatal(err)
		}
		structurals[gvk.Kind] = structural
	}
	for _, name := range []string{"mydb-public", "1st.replicas", strings.Repeat("b", 253)} {
		for _, protocol := range []cozyv1alpha1.GatewayProtocol{cozyv1alpha1.GatewayProtocolTLSPassthrough, cozyv1alpha1.GatewayProtocolTCP} {
			for _, ports := range [][]int32{{5432}, {5432, 65535}} {
				ea := gatewayAttachment("Postgres", protocol)
				ea.Name = name
				objs := append(desiredRoutes(ea, "a-set", "db-mydb", ports), desiredListenerSet(ea, gatewayNS, ports))
				for _, o := range objs {
					kind := gatewayObjectKind(o)
					// The apiserver appends five characters to the prefix.
					if errs := validation.IsDNS1123Subdomain(o.GetGenerateName() + "x7ktq"); len(errs) > 0 {
						t.Errorf("%s name prefix %q would be refused: %v", kind, o.GetGenerateName(), errs)
					}
					o.SetName(o.GetGenerateName() + "x7ktq")
					if errs := validation.IsValidLabelValue(o.GetLabels()[OwnerLabel]); len(errs) > 0 {
						t.Errorf("%s label would be refused: %v", kind, errs)
					}
					raw, err := json.Marshal(o)
					if err != nil {
						t.Fatal(err)
					}
					var sent, stored map[string]interface{}
					if err := json.Unmarshal(raw, &sent); err != nil {
						t.Fatal(err)
					}
					// Only the spec is this controller's; the status
					// subresource drops the rest on a write.
					delete(sent, "status")
					stored = runtime.DeepCopyJSON(sent)
					defaulting.Default(stored, structurals[kind])
					delete(stored, "status")
					if !reflect.DeepEqual(sent, stored) {
						t.Errorf("the apiserver would default fields of the %s:\nsent   %v\nstored %v", kind, sent["spec"], stored["spec"])
					}
					if admission[kind].rejects(t, stored, nil) {
						t.Errorf("the shipped CRD refuses the rendered %s %s", kind, o.GetName())
					}
				}
			}
		}
	}
}
