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
	"reflect"
	"strings"
	"testing"

	cmv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	gatewayv1alpha1 "github.com/cozystack/cozystack/api/gateway/v1alpha1"
)

const testClusterIssuer = "tenant-gateway-tenant-foo"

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

func getClusterIssuer(t *testing.T, c client.Client, name string) (*cmv1.ClusterIssuer, bool) {
	t.Helper()
	got := &cmv1.ClusterIssuer{}
	err := c.Get(context.TODO(), types.NamespacedName{Name: name}, got)
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatalf("get ClusterIssuer %s: %v", name, err)
	}
	return got, err == nil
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

// TestReconcile_HTTP01PublishesAClusterIssuer pins the object that
// Certificates outside the tenant namespace are issued from: the
// Issuer's ACME server, a solver on the ACME ListenerSet, an account key
// Secret no other tenant shares, and labels in place of an owner
// reference.
func TestReconcile_HTTP01PublishesAClusterIssuer(t *testing.T) {
	for _, mode := range []gatewayv1alpha1.CertMode{"", gatewayv1alpha1.CertModeHTTP01} {
		t.Run("certMode="+string(mode), func(t *testing.T) {
			s := newScheme(t)
			foo := http01TenantGateway("cozystack", "tenant-foo")
			foo.Spec.CertMode = mode
			foo.Spec.IssuerName = gatewayv1alpha1.IssuerNameLetsEncryptStage
			bar := http01TenantGateway("cozystack", "tenant-bar")
			c := fake.NewClientBuilder().WithScheme(s).WithObjects(foo, bar).WithStatusSubresource(foo).Build()
			r := &Reconciler{Client: c, Scheme: s}
			for _, tgw := range []*gatewayv1alpha1.TenantGateway{foo, bar} {
				if _, err := r.Reconcile(context.TODO(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tgw)}); err != nil {
					t.Fatalf("reconcile %s: %v", tgw.Namespace, err)
				}
			}

			got, ok := getClusterIssuer(t, c, testClusterIssuer)
			if !ok {
				t.Fatalf("ClusterIssuer %s not created", testClusterIssuer)
			}
			if len(got.OwnerReferences) != 0 {
				t.Errorf("ownerReferences=%+v; the garbage collector deletes a cluster-scoped object owned by a namespaced one", got.OwnerReferences)
			}
			issuer := &cmv1.Issuer{}
			if err := c.Get(context.TODO(), types.NamespacedName{Namespace: "tenant-foo", Name: gatewayIssuerName(foo)}, issuer); err != nil {
				t.Fatalf("get Issuer: %v", err)
			}
			if got.Spec.ACME.Server != letsencryptStageServer || got.Spec.ACME.Server != issuer.Spec.ACME.Server {
				t.Errorf("server=%q, Issuer has %q, want %q in both", got.Spec.ACME.Server, issuer.Spec.ACME.Server, letsencryptStageServer)
			}
			if len(got.Spec.ACME.Solvers) != 1 || got.Spec.ACME.Solvers[0].HTTP01 == nil {
				t.Fatalf("solvers=%+v, want one HTTP-01 solver", got.Spec.ACME.Solvers)
			}
			ns := gatewayv1.Namespace("tenant-foo")
			wantRefs := []gatewayv1.ParentReference{{
				Group:     ptrGroup("gateway.networking.k8s.io"),
				Kind:      ptrKind("ListenerSet"),
				Namespace: &ns,
				Name:      "cozystack-acme",
			}}
			if refs := got.Spec.ACME.Solvers[0].HTTP01.GatewayHTTPRoute.ParentRefs; !reflect.DeepEqual(refs, wantRefs) {
				t.Errorf("solver parentRefs=%+v, want ListenerSet tenant-foo/cozystack-acme", refs)
			}
			if _, ok := getACMEListenerSet(t, c); !ok {
				t.Error("the ListenerSet the solver names does not exist")
			}

			other, ok := getClusterIssuer(t, c, "tenant-gateway-tenant-bar")
			if !ok {
				t.Fatal("ClusterIssuer of the second tenant not created")
			}
			if got.Spec.ACME.PrivateKey.Name == other.Spec.ACME.PrivateKey.Name {
				t.Errorf("both tenants keep the account key in Secret %q", got.Spec.ACME.PrivateKey.Name)
			}
		})
	}
}

// TestReconcile_ClusterIssuerFollowsTheSpec pins that a changed issuer
// reaches the ClusterIssuer and an unchanged one is not rewritten,
// which would requeue the TenantGateway through the watch forever.
func TestReconcile_ClusterIssuerFollowsTheSpec(t *testing.T) {
	s := newScheme(t)
	tgw := http01TenantGateway("cozystack", "tenant-foo")
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(tgw).WithStatusSubresource(tgw).Build()
	r := &Reconciler{Client: c, Scheme: s}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tgw)}
	reconcileOnce := func() *cmv1.ClusterIssuer {
		t.Helper()
		if _, err := r.Reconcile(context.TODO(), req); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
		got, ok := getClusterIssuer(t, c, testClusterIssuer)
		if !ok {
			t.Fatal("ClusterIssuer missing")
		}
		return got
	}

	first := reconcileOnce()
	if second := reconcileOnce(); second.ResourceVersion != first.ResourceVersion {
		t.Errorf("resourceVersion moved on a no-op reconcile: %s to %s", first.ResourceVersion, second.ResourceVersion)
	}
	if err := c.Get(context.TODO(), req.NamespacedName, tgw); err != nil {
		t.Fatalf("get TenantGateway: %v", err)
	}
	tgw.Spec.IssuerName = gatewayv1alpha1.IssuerNameLetsEncryptStage
	if err := c.Update(context.TODO(), tgw); err != nil {
		t.Fatalf("update TenantGateway: %v", err)
	}
	if got := reconcileOnce(); got.Spec.ACME.Server != letsencryptStageServer {
		t.Errorf("server=%q after the issuer changed, want %q", got.Spec.ACME.Server, letsencryptStageServer)
	}
}

// TestReconcile_ClusterIssuerGoesWithTheMode pins the cleanup on a
// switch out of http01.
func TestReconcile_ClusterIssuerGoesWithTheMode(t *testing.T) {
	for _, mode := range []gatewayv1alpha1.CertMode{
		gatewayv1alpha1.CertModeDNS01,
		gatewayv1alpha1.CertModeExistingSecret,
		gatewayv1alpha1.CertModeEdge,
	} {
		t.Run(string(mode), func(t *testing.T) {
			s := newScheme(t)
			tgw := http01TenantGateway("cozystack", "tenant-foo")
			c := fake.NewClientBuilder().WithScheme(s).WithObjects(tgw).WithStatusSubresource(tgw).Build()
			r := &Reconciler{Client: c, Scheme: s}
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tgw)}
			if _, err := r.Reconcile(context.TODO(), req); err != nil {
				t.Fatalf("http01 reconcile: %v", err)
			}
			if _, ok := getClusterIssuer(t, c, testClusterIssuer); !ok {
				t.Fatal("precondition: no ClusterIssuer in http01")
			}

			if err := c.Get(context.TODO(), req.NamespacedName, tgw); err != nil {
				t.Fatalf("get TenantGateway: %v", err)
			}
			tgw.Spec.CertMode = mode
			tgw.Spec.WildcardSecretRef = &corev1.LocalObjectReference{Name: "wildcard"}
			tgw.Spec.DNS01 = &gatewayv1alpha1.DNS01Config{
				Provider: "cloudflare",
				Cloudflare: &gatewayv1alpha1.CloudflareDNS01{
					APITokenSecretRef: corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "token"}, Key: "api-token"},
				},
			}
			if err := c.Update(context.TODO(), tgw); err != nil {
				t.Fatalf("update TenantGateway: %v", err)
			}
			if _, err := r.Reconcile(context.TODO(), req); err != nil {
				t.Fatalf("%s reconcile: %v", mode, err)
			}
			if _, ok := getClusterIssuer(t, c, testClusterIssuer); ok {
				t.Errorf("ClusterIssuer survived the switch to %s", mode)
			}
		})
	}
}

// TestReconcile_ClusterIssuerGoesWithTheTenantGateway pins the cleanup
// no owner reference does: the reconcile that finds the TenantGateway
// gone collects the ClusterIssuer rendered for it.
func TestReconcile_ClusterIssuerGoesWithTheTenantGateway(t *testing.T) {
	s := newScheme(t)
	tgw := http01TenantGateway("cozystack", "tenant-foo")
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(tgw).WithStatusSubresource(tgw).Build()
	r := &Reconciler{Client: c, Scheme: s}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tgw)}
	if _, err := r.Reconcile(context.TODO(), req); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if err := c.Delete(context.TODO(), tgw); err != nil {
		t.Fatalf("delete TenantGateway: %v", err)
	}
	// Another TenantGateway of the namespace going away is not the one
	// this ClusterIssuer was rendered for.
	if _, err := r.Reconcile(context.TODO(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "tenant-foo", Name: "other"}}); err != nil {
		t.Fatalf("reconcile of another absent TenantGateway: %v", err)
	}
	issuer, ok := getClusterIssuer(t, c, testClusterIssuer)
	if !ok {
		t.Fatal("ClusterIssuer collected for a TenantGateway it does not belong to")
	}

	// After a restart the ClusterIssuer watch is all that names the
	// deleted TenantGateway, so the key has to come from there.
	reqs := mapClusterIssuerToTenantGateway(context.TODO(), issuer)
	if len(reqs) != 1 || reqs[0] != req {
		t.Fatalf("ClusterIssuer mapped to %v, want %v", reqs, req)
	}
	if _, err := r.Reconcile(context.TODO(), reqs[0]); err != nil {
		t.Fatalf("reconcile after deletion: %v", err)
	}
	if _, ok := getClusterIssuer(t, c, testClusterIssuer); ok {
		t.Error("ClusterIssuer outlived its TenantGateway")
	}
}

// TestReconcile_ForeignClusterIssuerIsLeftAlone pins the takeover guard
// on every path that writes: an administrator's ClusterIssuer under the
// derived name is neither rewritten nor deleted, and the refusal does
// not cost the tenant's own routes their listeners.
func TestReconcile_ForeignClusterIssuerIsLeftAlone(t *testing.T) {
	s := newScheme(t)
	tgw := http01TenantGateway("cozystack", "tenant-foo")
	foreign := &cmv1.ClusterIssuer{
		ObjectMeta: metav1.ObjectMeta{Name: testClusterIssuer},
		Spec:       cmv1.IssuerSpec{IssuerConfig: cmv1.IssuerConfig{SelfSigned: &cmv1.SelfSignedIssuer{}}},
	}
	route := httpRouteAttached("harbor", "tenant-foo", "harbor.foo.example.com")
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(tgw, foreign, route).WithStatusSubresource(tgw, route).Build()
	r := &Reconciler{Client: c, Scheme: s}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tgw)}

	_, err := r.Reconcile(context.TODO(), req)
	if err == nil || !strings.Contains(err.Error(), "does not belong to TenantGateway tenant-foo/cozystack") {
		t.Fatalf("err=%v, want a takeover refusal", err)
	}
	gw := &gatewayv1.Gateway{}
	if err := c.Get(context.TODO(), req.NamespacedName, gw); err != nil {
		t.Fatalf("get Gateway: %v", err)
	}
	if len(gw.Spec.Listeners) != 2 {
		t.Errorf("listeners=%+v, want http and the route's own", gw.Spec.Listeners)
	}
	if cond := acceptedCondition(t, c, "harbor", "tenant-foo"); cond == nil || cond.Status != metav1.ConditionTrue {
		t.Errorf("route condition=%+v, want Accepted=True", cond)
	}
	if err := c.Delete(context.TODO(), tgw); err != nil {
		t.Fatalf("delete TenantGateway: %v", err)
	}
	if _, err := r.Reconcile(context.TODO(), req); err != nil {
		t.Fatalf("reconcile after deletion: %v", err)
	}
	got, ok := getClusterIssuer(t, c, testClusterIssuer)
	if !ok || got.Spec.SelfSigned == nil || got.Spec.ACME != nil {
		t.Errorf("foreign ClusterIssuer was touched: present=%v spec=%+v", ok, got.Spec)
	}
	if reqs := mapClusterIssuerToTenantGateway(context.TODO(), foreign); len(reqs) != 0 {
		t.Errorf("foreign ClusterIssuer mapped to %v, want nothing", reqs)
	}
}

func getACMEListenerSet(t *testing.T, c client.Client) (*gatewayv1.ListenerSet, bool) {
	t.Helper()
	got := &gatewayv1.ListenerSet{}
	err := c.Get(context.TODO(), types.NamespacedName{Namespace: "tenant-foo", Name: "cozystack-acme"}, got)
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatalf("get ListenerSet: %v", err)
	}
	return got, err == nil
}

func tenantNamespace(name, host, gateway string) *corev1.Namespace {
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"namespace.cozystack.io/host": host}}}
	if gateway != "" {
		ns.Labels["namespace.cozystack.io/gateway"] = gateway
	}
	return ns
}

// TestReconcile_HTTP01RendersTheACMEListenerSet pins the set that
// challenges from the attached namespaces are answered on, and that the
// Gateway admits it: its namespace starts without the label
// allowedListeners selects on, as on a first reconcile, and has it by
// the time the set is written.
func TestReconcile_HTTP01RendersTheACMEListenerSet(t *testing.T) {
	for _, mode := range []gatewayv1alpha1.CertMode{"", gatewayv1alpha1.CertModeHTTP01} {
		t.Run("certMode="+string(mode), func(t *testing.T) {
			s := newScheme(t)
			tgw := http01TenantGateway("cozystack", "tenant-foo")
			tgw.Spec.CertMode = mode
			labelledFirst := false
			c := fake.NewClientBuilder().WithScheme(s).
				WithObjects(tgw,
					tenantNamespace("tenant-foo", "foo.example.com", ""),
					tenantNamespace("tenant-foo-alice", "alice.foo.example.com", "tenant-foo"),
					tenantNamespace("tenant-foo-bob", "bob.example.org", "tenant-foo"),
				).
				WithStatusSubresource(tgw).
				WithInterceptorFuncs(interceptor.Funcs{
					Create: func(ctx context.Context, w client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
						if _, isSet := obj.(*gatewayv1.ListenerSet); isSet {
							ns := &corev1.Namespace{}
							if err := w.Get(ctx, types.NamespacedName{Name: "tenant-foo"}, ns); err != nil {
								return err
							}
							labelledFirst = ns.Labels["namespace.cozystack.io/gateway"] == "tenant-foo"
						}
						return w.Create(ctx, obj, opts...)
					},
				}).
				Build()
			r := &Reconciler{Client: c, Scheme: s}
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tgw)}
			if _, err := r.Reconcile(context.TODO(), req); err != nil {
				t.Fatalf("reconcile: %v", err)
			}

			set, ok := getACMEListenerSet(t, c)
			if !ok {
				t.Fatal("ListenerSet cozystack-acme not created")
			}
			if !labelledFirst {
				t.Error("the set was written before its namespace carried the label allowedListeners selects on")
			}
			if !ownedByTenantGateway(set.OwnerReferences, tgw) {
				t.Errorf("ownerReferences=%+v, want the TenantGateway", set.OwnerReferences)
			}
			if p := set.Spec.ParentRef; p.Name != "cozystack" || p.Kind == nil || *p.Kind != "Gateway" || p.Namespace != nil {
				t.Errorf("parentRef=%+v, want the Gateway of the same namespace", p)
			}
			gw := &gatewayv1.Gateway{}
			if err := c.Get(context.TODO(), req.NamespacedName, gw); err != nil {
				t.Fatalf("get Gateway: %v", err)
			}
			var hostnames []string
			for _, l := range set.Spec.Listeners {
				hostnames = append(hostnames, string(*l.Hostname))
				if l.Port != 80 || l.Protocol != gatewayv1.HTTPProtocolType {
					t.Errorf("listener %s on %s/%d, want HTTP/80", l.Name, l.Protocol, l.Port)
				}
				if len(l.AllowedRoutes.Kinds) != 1 || l.AllowedRoutes.Kinds[0].Kind != "HTTPRoute" {
					t.Errorf("listener %s kinds=%+v, want HTTPRoute alone", l.Name, l.AllowedRoutes.Kinds)
				}
				if !reflect.DeepEqual(l.AllowedRoutes.Namespaces.Selector, gw.Spec.AllowedListeners.Namespaces.Selector) {
					t.Errorf("listener %s selects %+v, want the gateway label", l.Name, l.AllowedRoutes.Namespaces.Selector)
				}
			}
			// bob's domain lies outside the apex: the hostname policy
			// would refuse the set whole.
			if want := []string{"*.foo.example.com", "*.alice.foo.example.com"}; !reflect.DeepEqual(hostnames, want) {
				t.Errorf("hostnames=%v, want %v", hostnames, want)
			}

			if _, err := r.Reconcile(context.TODO(), req); err != nil {
				t.Fatalf("second reconcile: %v", err)
			}
			if again, _ := getACMEListenerSet(t, c); again.ResourceVersion != set.ResourceVersion {
				t.Errorf("resourceVersion moved on a no-op reconcile: %s to %s", set.ResourceVersion, again.ResourceVersion)
			}

			set.Spec.Listeners = set.Spec.Listeners[:1]
			set.Spec.Listeners[0].Port = 8080
			if err := c.Update(context.TODO(), set); err != nil {
				t.Fatalf("drift the ListenerSet: %v", err)
			}
			if _, err := r.Reconcile(context.TODO(), req); err != nil {
				t.Fatalf("reconcile after drift: %v", err)
			}
			if fixed, _ := getACMEListenerSet(t, c); len(fixed.Spec.Listeners) != 2 || fixed.Spec.Listeners[0].Port != 80 {
				t.Errorf("listeners=%+v after drift, want them restored", fixed.Spec.Listeners)
			}
		})
	}
}

// TestRenderACMEListenerSet_StaysUnderTheListenerCap pins that a tenant
// with more children than a ListenerSet holds listeners keeps the set.
func TestRenderACMEListenerSet_StaysUnderTheListenerCap(t *testing.T) {
	var children []string
	for i := range 80 {
		children = append(children, fmt.Sprintf("c%02d.foo.example.com", i))
	}
	r := &Reconciler{Scheme: newScheme(t)}
	set, err := r.renderACMEListenerSet(http01TenantGateway("cozystack", "tenant-foo"), children)
	if err != nil {
		t.Fatalf("renderACMEListenerSet: %v", err)
	}
	if len(set.Spec.Listeners) != 64 || *set.Spec.Listeners[0].Hostname != "*.foo.example.com" {
		t.Errorf("%d listeners, first %s; want 64 led by the apex wildcard", len(set.Spec.Listeners), *set.Spec.Listeners[0].Hostname)
	}
	names := map[gatewayv1.SectionName]struct{}{}
	for _, l := range set.Spec.Listeners {
		names[l.Name] = struct{}{}
	}
	if len(names) != len(set.Spec.Listeners) {
		t.Errorf("%d distinct names for %d listeners", len(names), len(set.Spec.Listeners))
	}
}

// TestReconcile_ACMEListenerSetGoesWithTheMode pins that the set and the
// redirect's parentRef to it exist in http01 alone.
func TestReconcile_ACMEListenerSetGoesWithTheMode(t *testing.T) {
	for _, mode := range []gatewayv1alpha1.CertMode{
		gatewayv1alpha1.CertModeDNS01,
		gatewayv1alpha1.CertModeExistingSecret,
		gatewayv1alpha1.CertModeEdge,
	} {
		t.Run(string(mode), func(t *testing.T) {
			s := newScheme(t)
			tgw := http01TenantGateway("cozystack", "tenant-foo")
			c := fake.NewClientBuilder().WithScheme(s).WithObjects(tgw).WithStatusSubresource(tgw).Build()
			r := &Reconciler{Client: c, Scheme: s}
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tgw)}
			if _, err := r.Reconcile(context.TODO(), req); err != nil {
				t.Fatalf("http01 reconcile: %v", err)
			}
			if _, ok := getACMEListenerSet(t, c); !ok {
				t.Fatal("precondition: no ListenerSet in http01")
			}

			if err := c.Get(context.TODO(), req.NamespacedName, tgw); err != nil {
				t.Fatalf("get TenantGateway: %v", err)
			}
			tgw.Spec.CertMode = mode
			tgw.Spec.WildcardSecretRef = &corev1.LocalObjectReference{Name: "wildcard"}
			tgw.Spec.DNS01 = &gatewayv1alpha1.DNS01Config{
				Provider: "cloudflare",
				Cloudflare: &gatewayv1alpha1.CloudflareDNS01{
					APITokenSecretRef: corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "token"}, Key: "api-token"},
				},
			}
			if err := c.Update(context.TODO(), tgw); err != nil {
				t.Fatalf("update TenantGateway: %v", err)
			}
			if _, err := r.Reconcile(context.TODO(), req); err != nil {
				t.Fatalf("%s reconcile: %v", mode, err)
			}
			if _, ok := getACMEListenerSet(t, c); ok {
				t.Errorf("ListenerSet survived the switch to %s", mode)
			}
			if mode == gatewayv1alpha1.CertModeEdge {
				return // edge has no redirect at all
			}
			redirect := &gatewayv1.HTTPRoute{}
			if err := c.Get(context.TODO(), types.NamespacedName{Namespace: "tenant-foo", Name: "cozystack-http-redirect"}, redirect); err != nil {
				t.Fatalf("get redirect: %v", err)
			}
			if refs := redirect.Spec.ParentRefs; len(refs) != 1 || *refs[0].Kind != "Gateway" {
				t.Errorf("redirect parentRefs=%+v in %s, want the Gateway alone", refs, mode)
			}
		})
	}
}

// TestReconcile_RedirectCoversTheACMEListenerSet pins the redirect's
// second parent, and that the controller does not read it as a claim:
// the redirect's hostnames cover the whole apex, so taking it for one
// would refuse or provision for every name under it.
func TestReconcile_RedirectCoversTheACMEListenerSet(t *testing.T) {
	s := newScheme(t)
	tgw := http01TenantGateway("cozystack", "tenant-foo")
	route := httpRouteAttached("harbor", "tenant-foo", "harbor.foo.example.com")
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(tgw, route).WithStatusSubresource(tgw, route).Build()
	r := &Reconciler{Client: c, Scheme: s}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tgw)}
	// The second pass is the one that finds the redirect in place.
	for range 2 {
		if _, err := r.Reconcile(context.TODO(), req); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
	}

	redirect := &gatewayv1.HTTPRoute{}
	if err := c.Get(context.TODO(), types.NamespacedName{Namespace: "tenant-foo", Name: "cozystack-http-redirect"}, redirect); err != nil {
		t.Fatalf("get redirect: %v", err)
	}
	section := gatewayv1.SectionName("http")
	want := []gatewayv1.ParentReference{
		{Group: ptrGroup("gateway.networking.k8s.io"), Kind: ptrKind("Gateway"), Name: "cozystack", SectionName: &section},
		{Group: ptrGroup("gateway.networking.k8s.io"), Kind: ptrKind("ListenerSet"), Name: "cozystack-acme"},
	}
	if !reflect.DeepEqual(redirect.Spec.ParentRefs, want) {
		t.Errorf("parentRefs=%+v, want the http listener and the ACME ListenerSet", redirect.Spec.ParentRefs)
	}
	if len(redirect.Status.Parents) != 0 {
		t.Errorf("redirect status.parents=%+v, want none from this controller", redirect.Status.Parents)
	}
	gw := &gatewayv1.Gateway{}
	if err := c.Get(context.TODO(), req.NamespacedName, gw); err != nil {
		t.Fatalf("get Gateway: %v", err)
	}
	if len(gw.Spec.Listeners) != 2 {
		t.Errorf("listeners=%+v, want http and harbor's own", gw.Spec.Listeners)
	}
	if cond := acceptedCondition(t, c, "harbor", "tenant-foo"); cond == nil || cond.Status != metav1.ConditionTrue {
		t.Errorf("harbor condition=%+v, want Accepted=True", cond)
	}
}

// TestReconcile_ForeignACMEListenerSetIsLeftAlone pins the takeover
// guard when writing and when cleaning up, and that the refusal does not
// cost the tenant its redirect.
func TestReconcile_ForeignACMEListenerSetIsLeftAlone(t *testing.T) {
	s := newScheme(t)
	tgw := http01TenantGateway("cozystack", "tenant-foo")
	foreign := &gatewayv1.ListenerSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-foo", Name: "cozystack-acme"},
		Spec:       gatewayv1.ListenerSetSpec{ParentRef: gatewayv1.ParentGatewayReference{Name: "elsewhere"}},
	}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(tgw, foreign).WithStatusSubresource(tgw).Build()
	r := &Reconciler{Client: c, Scheme: s}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tgw)}

	_, err := r.Reconcile(context.TODO(), req)
	if err == nil || !strings.Contains(err.Error(), "listenerset tenant-foo/cozystack-acme exists but is not owned") {
		t.Fatalf("err=%v, want a takeover refusal", err)
	}
	if err := c.Get(context.TODO(), types.NamespacedName{Namespace: "tenant-foo", Name: "cozystack-http-redirect"}, &gatewayv1.HTTPRoute{}); err != nil {
		t.Errorf("redirect withheld by the refusal: %v", err)
	}
	if err := c.Get(context.TODO(), req.NamespacedName, tgw); err != nil {
		t.Fatalf("get TenantGateway: %v", err)
	}
	tgw.Spec.CertMode = gatewayv1alpha1.CertModeEdge
	if err := c.Update(context.TODO(), tgw); err != nil {
		t.Fatalf("update TenantGateway: %v", err)
	}
	if _, err := r.Reconcile(context.TODO(), req); err != nil {
		t.Fatalf("edge reconcile: %v", err)
	}
	if got, ok := getACMEListenerSet(t, c); !ok || got.Spec.ParentRef.Name != "elsewhere" {
		t.Errorf("foreign ListenerSet rewritten or deleted: %+v", got)
	}
}

// TestReconcile_PlainHTTPRouteIsPointedAtTheACMEListenerSet pins what a
// route on the http listener is told about names the ACME ListenerSet
// answers: it stays Accepted, being attached, and the message names the
// hostnames it gets no requests for and the parent to add.
func TestReconcile_PlainHTTPRouteIsPointedAtTheACMEListenerSet(t *testing.T) {
	const attached = "Route attached to TenantGateway tenant-foo/cozystack"
	const told = attached + ", but plain HTTP for hostname(s) %s is served through ListenerSet tenant-foo/cozystack-acme: add it to parentRefs to receive those requests"
	section := gatewayv1.SectionName("http")
	port := gatewayv1.PortNumber(80)
	set := gatewayv1.ParentReference{Kind: ptrKind("ListenerSet"), Name: "cozystack-acme"}
	elsewhere := gatewayv1.Namespace("tenant-bar")
	for _, tc := range []struct {
		name      string
		hostnames []gatewayv1.Hostname
		pin       func(*gatewayv1.ParentReference)
		extra     []gatewayv1.ParentReference
		want      string
	}{
		{"pinned by name", []gatewayv1.Hostname{"b.foo.example.com", "foo.example.com", "a.foo.example.com"}, func(p *gatewayv1.ParentReference) { p.SectionName = &section }, nil, fmt.Sprintf(told, "a.foo.example.com, b.foo.example.com")},
		{"pinned by port", []gatewayv1.Hostname{"*.foo.example.com"}, func(p *gatewayv1.ParentReference) { p.Port = &port }, nil, fmt.Sprintf(told, "*.foo.example.com")},
		{"bare apex", []gatewayv1.Hostname{"foo.example.com"}, func(p *gatewayv1.ParentReference) { p.SectionName = &section }, nil, attached},
		{"names the set too", []gatewayv1.Hostname{"a.foo.example.com"}, func(p *gatewayv1.ParentReference) { p.SectionName = &section }, []gatewayv1.ParentReference{set}, attached},
		{"names a set of another namespace", []gatewayv1.Hostname{"a.foo.example.com"}, func(p *gatewayv1.ParentReference) { p.SectionName = &section }, []gatewayv1.ParentReference{{Kind: set.Kind, Name: set.Name, Namespace: &elsewhere}}, fmt.Sprintf(told, "a.foo.example.com")},
		{"on the terminate listener", []gatewayv1.Hostname{"a.foo.example.com"}, func(*gatewayv1.ParentReference) {}, nil, attached},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newScheme(t)
			tgw := http01TenantGateway("cozystack", "tenant-foo")
			route := httpRouteAttached("plain", "tenant-foo", "unused.foo.example.com")
			route.Spec.Hostnames = tc.hostnames
			tc.pin(&route.Spec.ParentRefs[0])
			route.Spec.ParentRefs = append(route.Spec.ParentRefs, tc.extra...)
			c := fake.NewClientBuilder().WithScheme(s).WithObjects(tgw, route).WithStatusSubresource(tgw, route).Build()
			r := &Reconciler{Client: c, Scheme: s}
			if _, err := r.Reconcile(context.TODO(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tgw)}); err != nil {
				t.Fatalf("reconcile: %v", err)
			}
			cond := acceptedCondition(t, c, "plain", "tenant-foo")
			if cond == nil || cond.Status != metav1.ConditionTrue {
				t.Fatalf("condition=%+v, want Accepted=True", cond)
			}
			if cond.Message != tc.want {
				t.Errorf("message %q, want %q", cond.Message, tc.want)
			}
		})
	}
}
