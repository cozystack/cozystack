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
	"reflect"
	"testing"

	cmv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	gatewayv1alpha1 "github.com/cozystack/cozystack/api/gateway/v1alpha1"
)

func http01TenantGateway(name, namespace string) *gatewayv1alpha1.TenantGateway {
	return &gatewayv1alpha1.TenantGateway{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, UID: types.UID(namespace + "-" + name)},
		Spec: gatewayv1alpha1.TenantGatewaySpec{
			Apex:             "foo.example.com",
			CertMode:         gatewayv1alpha1.CertModeHTTP01,
			GatewayClassName: "cilium",
		},
	}
}

// TestReconcile_AllowedListenersFollowTheRouteSelector pins that a
// ListenerSet is admitted from the namespaces the HTTPS listeners admit
// routes from, and from none on an edge-terminated Gateway.
func TestReconcile_AllowedListenersFollowTheRouteSelector(t *testing.T) {
	for _, mode := range []gatewayv1alpha1.CertMode{
		"",
		gatewayv1alpha1.CertModeHTTP01,
		gatewayv1alpha1.CertModeDNS01,
		gatewayv1alpha1.CertModeExistingSecret,
		gatewayv1alpha1.CertModeEdge,
	} {
		t.Run("certMode="+string(mode), func(t *testing.T) {
			tgw := http01TenantGateway("cozystack", "tenant-foo")
			tgw.Spec.CertMode = mode
			tgw.Spec.WildcardSecretRef = &corev1.LocalObjectReference{Name: "wildcard"}
			r := &Reconciler{Scheme: newScheme(t)}
			gw, err := r.renderGateway(tgw, []string{"harbor.foo.example.com"}, nil)
			if err != nil {
				t.Fatalf("renderGateway: %v", err)
			}
			got := gw.Spec.AllowedListeners
			if mode == gatewayv1alpha1.CertModeEdge {
				if got != nil {
					t.Fatalf("allowedListeners=%+v on an edge-terminated Gateway, want none", got)
				}
				return
			}
			if got == nil || got.Namespaces == nil || got.Namespaces.From == nil || *got.Namespaces.From != gatewayv1.NamespacesFromSelector {
				t.Fatalf("allowedListeners=%+v, want namespaces.from=Selector", got)
			}
			want := map[string]string{"namespace.cozystack.io/gateway": "tenant-foo"}
			if !reflect.DeepEqual(got.Namespaces.Selector.MatchLabels, want) {
				t.Errorf("selector=%+v, want matchLabels %v", got.Namespaces.Selector, want)
			}
			sawTLS := false
			for _, l := range gw.Spec.Listeners {
				if l.Protocol != gatewayv1.HTTPSProtocolType {
					continue
				}
				sawTLS = true
				if !reflect.DeepEqual(l.AllowedRoutes.Namespaces.Selector, got.Namespaces.Selector) {
					t.Errorf("listener %s selects %+v, allowedListeners selects %+v", l.Name, l.AllowedRoutes.Namespaces.Selector, got.Namespaces.Selector)
				}
			}
			if !sawTLS {
				t.Fatal("no HTTPS listener rendered to compare against")
			}
		})
	}
}

// TestReconcile_RouteOnAListenerSetIsLeftAlone pins that a route whose
// parent is a ListenerSet is none of this controller's business: its
// listener and certificate come with the set, so claiming the hostname
// here would order a second certificate and put a competing listener on
// the Gateway. The sets carry the Gateway's own name and namespace, so
// the kind is all that tells the two parents apart.
func TestReconcile_RouteOnAListenerSetIsLeftAlone(t *testing.T) {
	s := newScheme(t)
	tgw := http01TenantGateway("cozystack", "tenant-foo")
	kind := gatewayv1.Kind("ListenerSet")

	httpRoute := httpRouteAttached("harbor", "tenant-foo", "harbor.foo.example.com")
	httpRoute.Spec.ParentRefs[0].Kind = &kind
	tlsRoute := tlsRouteAttached("db", "tenant-foo", "db.foo.example.com", "db", "tenant-foo")
	tlsRoute.Spec.ParentRefs[0].Kind = &kind

	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(tgw, httpRoute, tlsRoute).
		WithStatusSubresource(tgw, &gatewayv1.Gateway{}, &gatewayv1.HTTPRoute{}, &gatewayv1.TLSRoute{}).
		Build()
	r := &Reconciler{Client: c, Scheme: s}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tgw)}
	if _, err := r.Reconcile(context.TODO(), req); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	gw := &gatewayv1.Gateway{}
	if err := c.Get(context.TODO(), req.NamespacedName, gw); err != nil {
		t.Fatalf("get Gateway: %v", err)
	}
	if len(gw.Spec.Listeners) != 1 || gw.Spec.Listeners[0].Name != "http" {
		t.Errorf("listeners=%+v, want the http listener alone", gw.Spec.Listeners)
	}
	certs := &cmv1.CertificateList{}
	if err := c.List(context.TODO(), certs); err != nil {
		t.Fatalf("list Certificates: %v", err)
	}
	if len(certs.Items) != 0 {
		t.Errorf("got %d Certificates, want none", len(certs.Items))
	}
	if err := c.Get(context.TODO(), client.ObjectKeyFromObject(httpRoute), httpRoute); err != nil {
		t.Fatalf("get HTTPRoute: %v", err)
	}
	if len(httpRoute.Status.Parents) != 0 {
		t.Errorf("HTTPRoute status.parents=%+v, want none", httpRoute.Status.Parents)
	}
	if err := c.Get(context.TODO(), client.ObjectKeyFromObject(tlsRoute), tlsRoute); err != nil {
		t.Fatalf("get TLSRoute: %v", err)
	}
	if len(tlsRoute.Status.Parents) != 0 {
		t.Errorf("TLSRoute status.parents=%+v, want none", tlsRoute.Status.Parents)
	}
}
