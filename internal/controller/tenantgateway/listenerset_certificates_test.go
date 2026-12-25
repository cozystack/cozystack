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
	"errors"
	"maps"
	"reflect"
	"slices"
	"testing"

	cmacmev1 "github.com/cert-manager/cert-manager/pkg/apis/acme/v1"
	cmv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	cmmetav1 "github.com/cert-manager/cert-manager/pkg/apis/meta/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	gatewayv1alpha1 "github.com/cozystack/cozystack/api/gateway/v1alpha1"
)

const (
	appNamespace = "tenant-bar"
	appHost      = "app.bar.foo.example.com"
	appSecret    = "app-tls"
)

func httpsListener(name, hostname, secret string) gatewayv1.ListenerEntry {
	h := gatewayv1.Hostname(hostname)
	return gatewayv1.ListenerEntry{
		Name: gatewayv1.SectionName(name), Hostname: &h, Port: 443, Protocol: gatewayv1.HTTPSProtocolType,
		TLS: &gatewayv1.ListenerTLSConfig{CertificateRefs: []gatewayv1.SecretObjectReference{{Name: gatewayv1.ObjectName(secret)}}},
	}
}

// appListenerSet is what cozy-lib renders for an application of a tenant
// that publishes on the Gateway of secretsGateway.
func appListenerSet(listeners ...gatewayv1.ListenerEntry) *gatewayv1.ListenerSet {
	if len(listeners) == 0 {
		listeners = []gatewayv1.ListenerEntry{httpsListener("https", appHost, appSecret)}
	}
	gateway := gatewayv1.Namespace("tenant-foo")
	return &gatewayv1.ListenerSet{
		ObjectMeta: metav1.ObjectMeta{
			Name: "app", Namespace: appNamespace, UID: "set-1",
			Labels: map[string]string{"gateway.cozystack.io/issue-certificates": "true"},
		},
		Spec: gatewayv1.ListenerSetSpec{
			ParentRef: gatewayv1.ParentGatewayReference{Name: "cozystack", Namespace: &gateway},
			Listeners: listeners,
		},
	}
}

func appTenant() *corev1.Namespace {
	return tenantNamespace(appNamespace, "bar.foo.example.com", "tenant-foo")
}

// chartCertificate is the Certificate an application's chart rendered for the
// Secret of appListenerSet.
func chartCertificate(name string) *cmv1.Certificate {
	return &cmv1.Certificate{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: appNamespace, UID: "chart-1",
			Labels: map[string]string{"app.kubernetes.io/managed-by": "Helm"},
		},
		Spec: cmv1.CertificateSpec{
			SecretName: appSecret, DNSNames: []string{appHost},
			IssuerRef: cmmetav1.IssuerReference{Group: "cert-manager.io", Kind: "ClusterIssuer", Name: testClusterIssuer},
		},
	}
}

func appIssuedSecret(certificate, issuer string) *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Namespace: appNamespace, Name: appSecret,
		Annotations: map[string]string{
			cmv1.CertificateNameKey:       certificate,
			cmv1.IssuerNameAnnotationKey:  issuer,
			cmv1.IssuerKindAnnotationKey:  "ClusterIssuer",
			cmv1.IssuerGroupAnnotationKey: "cert-manager.io",
		},
	}}
}

func acmeClusterIssuer(name, server string) *cmv1.ClusterIssuer {
	return &cmv1.ClusterIssuer{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       cmv1.IssuerSpec{IssuerConfig: cmv1.IssuerConfig{ACME: &cmacmev1.ACMEIssuer{Server: server}}},
	}
}

func appCertificates(t *testing.T, c client.Client) map[string]cmv1.Certificate {
	t.Helper()
	list := &cmv1.CertificateList{}
	if err := c.List(context.TODO(), list, client.InNamespace(appNamespace)); err != nil {
		t.Fatal(err)
	}
	out := map[string]cmv1.Certificate{}
	for _, cert := range list.Items {
		out[cert.Name] = cert
	}
	return out
}

func expectAppCertificates(t *testing.T, c client.Client, want ...string) {
	t.Helper()
	got := slices.Sorted(maps.Keys(appCertificates(t, c)))
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("Certificates = %v, want %v", got, want)
	}
}

func reconcileResult(t *testing.T, r *Reconciler) ctrl.Result {
	t.Helper()
	res, err := r.Reconcile(context.TODO(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(secretsGateway())})
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	return res
}

func mustDelete(t *testing.T, c client.Client, o client.Object) {
	t.Helper()
	if err := c.Delete(context.TODO(), o); err != nil {
		t.Fatalf("delete %T %s: %v", o, o.GetName(), err)
	}
}

// TestReconcile_ListenerSetCertificates pins what is issued: one Certificate
// per Secret the HTTPS listeners serve from the set's own namespace, and
// nothing for the other listeners.
func TestReconcile_ListenerSetCertificates(t *testing.T) {
	passthrough := httpsListener("passthrough", "pass.bar.foo.example.com", "pass-tls")
	mode := gatewayv1.TLSModePassthrough
	passthrough.Protocol, passthrough.TLS.Mode = gatewayv1.TLSProtocolType, &mode
	foreign := httpsListener("foreign", "foreign.bar.foo.example.com", "foreign-tls")
	other := gatewayv1.Namespace("tenant-foo")
	foreign.TLS.CertificateRefs[0].Namespace = &other

	r, store := newSecretsReconciler(t, secretsGateway(), appTenant(), appListenerSet(
		httpsListener("https", appHost, appSecret),
		httpsListener("console", "a-console.bar.foo.example.com", appSecret),
		httpsListener("second", "second.bar.foo.example.com", "second-tls"),
		passthrough, foreign,
		gatewayv1.ListenerEntry{Name: "tcp", Port: 5432, Protocol: gatewayv1.TCPProtocolType},
	))
	reconcileGatewayKey(t, r)
	expectAppCertificates(t, store, appSecret, "second-tls")

	got := appCertificates(t, store)[appSecret]
	labels := map[string]string{
		"cozystack.io/managed-by":        "cozystack-controller",
		"cozystack.io/tenantgateway":     "cozystack",
		"cozystack.io/gateway":           "tenant-foo",
		"cozystack.io/per-listener-cert": "true",
	}
	if !maps.Equal(got.Labels, labels) {
		t.Errorf("labels = %v, want %v", got.Labels, labels)
	}
	want := cmv1.CertificateSpec{
		SecretName:     appSecret,
		SecretTemplate: &cmv1.CertificateSecretTemplate{Labels: labels},
		IssuerRef:      cmmetav1.IssuerReference{Group: "cert-manager.io", Kind: "ClusterIssuer", Name: testClusterIssuer},
		DNSNames:       []string{"a-console.bar.foo.example.com", appHost},
	}
	if !reflect.DeepEqual(got.Spec, want) {
		t.Errorf("spec = %+v, want %+v", got.Spec, want)
	}
	owner := metav1.GetControllerOf(&got)
	if owner == nil || owner.Kind != "ListenerSet" || owner.UID != "set-1" {
		t.Fatalf("controller owner = %+v, want the ListenerSet", owner)
	}
	if owner.BlockOwnerDeletion != nil && *owner.BlockOwnerDeletion {
		t.Error("the Certificate blocks the deletion of its ListenerSet, which the controller has no grant for")
	}
}

// TestReconcile_ListenerSetWithoutCertificates pins every condition the
// controller stays out on.
func TestReconcile_ListenerSetWithoutCertificates(t *testing.T) {
	host := func(h string) func(*gatewayv1alpha1.TenantGateway, *corev1.Namespace, *gatewayv1.ListenerSet) {
		return func(_ *gatewayv1alpha1.TenantGateway, _ *corev1.Namespace, set *gatewayv1.ListenerSet) {
			set.Spec.Listeners = []gatewayv1.ListenerEntry{httpsListener("https", h, appSecret)}
		}
	}
	mode := func(m gatewayv1alpha1.CertMode) func(*gatewayv1alpha1.TenantGateway, *corev1.Namespace, *gatewayv1.ListenerSet) {
		return func(tgw *gatewayv1alpha1.TenantGateway, _ *corev1.Namespace, _ *gatewayv1.ListenerSet) {
			tgw.Spec.CertMode = m
			if m == gatewayv1alpha1.CertModeExistingSecret {
				tgw.Spec.WildcardSecretRef = &corev1.LocalObjectReference{Name: "wildcard-tls"}
			}
			if m == gatewayv1alpha1.CertModeDNS01 {
				tgw.Spec.DNS01 = &gatewayv1alpha1.DNS01Config{
					Provider: "cloudflare",
					Cloudflare: &gatewayv1alpha1.CloudflareDNS01{APITokenSecretRef: corev1.SecretKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{Name: "cf"}, Key: "token",
					}},
				}
			}
		}
	}
	for name, change := range map[string]func(*gatewayv1alpha1.TenantGateway, *corev1.Namespace, *gatewayv1.ListenerSet){
		"not asked for": func(_ *gatewayv1alpha1.TenantGateway, _ *corev1.Namespace, set *gatewayv1.ListenerSet) {
			set.Labels = nil
		},
		"another Gateway": func(_ *gatewayv1alpha1.TenantGateway, _ *corev1.Namespace, set *gatewayv1.ListenerSet) {
			set.Spec.ParentRef.Name = "other"
		},
		"namespace the Gateway does not admit": func(_ *gatewayv1alpha1.TenantGateway, ns *corev1.Namespace, _ *gatewayv1.ListenerSet) {
			delete(ns.Labels, "namespace.cozystack.io/gateway")
		},
		"dns01":                      mode(gatewayv1alpha1.CertModeDNS01),
		"existingSecret":             mode(gatewayv1alpha1.CertModeExistingSecret),
		"edge":                       mode(gatewayv1alpha1.CertModeEdge),
		"hostname of another tenant": host("app.baz.foo.example.com"),
		"hostname outside the apex":  host("app.example.org"),
		"wildcard":                   host("*.bar.foo.example.com"),
		"no hostname": func(_ *gatewayv1alpha1.TenantGateway, _ *corev1.Namespace, set *gatewayv1.ListenerSet) {
			set.Spec.Listeners[0].Hostname = nil
		},
		"apex, which has no solver": func(_ *gatewayv1alpha1.TenantGateway, ns *corev1.Namespace, set *gatewayv1.ListenerSet) {
			ns.Labels["namespace.cozystack.io/host"] = "foo.example.com"
			set.Spec.Listeners = []gatewayv1.ListenerEntry{httpsListener("https", "foo.example.com", appSecret)}
		},
	} {
		t.Run(name, func(t *testing.T) {
			tgw, ns, set := secretsGateway(), appTenant(), appListenerSet()
			change(tgw, ns, set)
			r, store := newSecretsReconciler(t, tgw, ns, set)
			reconcileGatewayKey(t, r)
			expectAppCertificates(t, store)
		})
	}
}

// TestReconcile_ListenerSetNamespaceLabelBehindTheCache: a namespace the
// cache has not seen labelled yet is asked for again, because no event of it
// reaches this controller.
func TestReconcile_ListenerSetNamespaceLabelBehindTheCache(t *testing.T) {
	r, store := newSecretsReconciler(t, secretsGateway(), appTenant(), appListenerSet())
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, o client.Object, opts ...client.GetOption) error {
			err := c.Get(ctx, key, o, opts...)
			if ns, ok := o.(*corev1.Namespace); ok && key.Name == appNamespace {
				ns.Labels = nil
			}
			return err
		},
	})
	reconcileGatewayKey(t, r)
	expectAppCertificates(t, store, appSecret)
}

// TestReconcile_ListenerSetTakesItsSecret: the Secret goes once neither a
// Certificate writes it nor a ListenerSet serves it, whether or not the
// TenantGateway is still there.
func TestReconcile_ListenerSetTakesItsSecret(t *testing.T) {
	for name, gatewayGone := range map[string]bool{"TenantGateway stays": false, "TenantGateway goes": true} {
		t.Run(name, func(t *testing.T) {
			tgw, set := secretsGateway(), appListenerSet()
			byHand := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
				Namespace: appNamespace, Name: "by-hand", Labels: listenerSetCertLabels(client.ObjectKeyFromObject(tgw)),
			}}
			r, store := newSecretsReconciler(t, tgw, appTenant(), set, byHand)
			reconcileGatewayKey(t, r)
			cert := appCertificates(t, store)[appSecret]
			mustCreate(t, store, issuedSecret(&cert))
			if gatewayGone {
				mustDelete(t, store, tgw)
			}

			mustDelete(t, store, set)
			reconcileGatewayKey(t, r)
			expectSecrets(t, store, appSecret, byHand.Name)

			// The garbage collector follows the owner reference.
			mustDelete(t, store, &cert)
			reconcileGatewayKey(t, r)
			expectSecrets(t, store, byHand.Name)
		})
	}
}

// TestReconcile_SecretAListenerSetStillServesStays: a set that stops asking
// for certificates loses the Certificate, not the Secret it serves.
func TestReconcile_SecretAListenerSetStillServesStays(t *testing.T) {
	set := appListenerSet()
	r, store := newSecretsReconciler(t, secretsGateway(), appTenant(), set)
	reconcileGatewayKey(t, r)
	cert := appCertificates(t, store)[appSecret]
	mustCreate(t, store, issuedSecret(&cert))

	if err := store.Get(context.TODO(), client.ObjectKeyFromObject(set), set); err != nil {
		t.Fatal(err)
	}
	set.Labels = nil
	if err := store.Update(context.TODO(), set); err != nil {
		t.Fatal(err)
	}
	reconcileGatewayKey(t, r)
	expectAppCertificates(t, store)
	expectSecrets(t, store, appSecret)
}

// TestReconcile_SecretInTheGatewaysNamespaceStays: an application next to the
// Gateway has its Secret judged as a ListenerSet's, not as a route's.
func TestReconcile_SecretInTheGatewaysNamespaceStays(t *testing.T) {
	set := appListenerSet(httpsListener("https", harborHost, appSecret))
	set.Namespace = "tenant-foo"
	set.Labels = nil
	secret := orphanSecret(appSecret, "cozystack")
	secret.Labels["cozystack.io/gateway"] = "tenant-foo"
	r, store := newSecretsReconciler(t, secretsGateway(), set, secret)
	reconcileGatewayKey(t, r)
	expectSecrets(t, store, appSecret)
}

// TestReconcile_ListenerSetReusesTheIssuedSecret: the certificate an earlier
// Certificate left in the Secret is passed on once that Certificate is gone,
// one pass before the new one is created, unless another ACME server issued it.
func TestReconcile_ListenerSetReusesTheIssuedSecret(t *testing.T) {
	for name, tc := range map[string]struct {
		certificate, issuer, server string
		reused                      bool
	}{
		"rendered by the chart":         {"app-gateway", testClusterIssuer, "", true},
		"issued for an Ingress":         {appSecret, "letsencrypt-prod", letsencryptProdServer, true},
		"issued by another ACME server": {appSecret, "letsencrypt-stage", letsencryptStageServer, false},
		"issued by an issuer not there": {appSecret, "gone", "", false},
	} {
		t.Run(name, func(t *testing.T) {
			old := chartCertificate(tc.certificate)
			old.Spec.IssuerRef.Name = tc.issuer
			objs := []client.Object{secretsGateway(), appTenant(), appListenerSet(), old, appIssuedSecret(tc.certificate, tc.issuer)}
			if tc.server != "" {
				objs = append(objs, acmeClusterIssuer(tc.issuer, tc.server))
			}
			r, store := newSecretsReconciler(t, objs...)
			reconcileGatewayKey(t, r)
			expectAppCertificates(t, store, tc.certificate)

			mustDelete(t, store, old)
			res := reconcileResult(t, r)
			want := appIssuedSecret(tc.certificate, tc.issuer).Annotations
			if tc.reused {
				want = appIssuedSecret(appSecret, testClusterIssuer).Annotations
				expectAppCertificates(t, store)
				if res.RequeueAfter != secretHandOverDelay {
					t.Errorf("RequeueAfter = %v, want %v", res.RequeueAfter, secretHandOverDelay)
				}
				reconcileGatewayKey(t, r)
			}
			expectAppCertificates(t, store, appSecret)
			secret := &corev1.Secret{}
			if err := store.Get(context.TODO(), types.NamespacedName{Namespace: appNamespace, Name: appSecret}, secret); err != nil {
				t.Fatal(err)
			}
			if !maps.Equal(secret.Annotations, want) {
				t.Errorf("annotations = %v, want %v", secret.Annotations, want)
			}
		})
	}
}

// TestReconcile_ExistingCertificateOfAListenerSet: a Certificate already named
// after the Secret is taken over only if it is the one a chart rendered.
func TestReconcile_ExistingCertificateOfAListenerSet(t *testing.T) {
	yes := true
	for name, tc := range map[string]struct {
		change  func(*cmv1.Certificate)
		adopted bool
	}{
		"rendered by the chart": {func(*cmv1.Certificate) {}, true},
		"kept for an Ingress": {func(c *cmv1.Certificate) {
			c.OwnerReferences = []metav1.OwnerReference{{APIVersion: "networking.k8s.io/v1", Kind: "Ingress", Name: "app", UID: "ing-1", Controller: &yes}}
		}, false},
		"asks another issuer":   {func(c *cmv1.Certificate) { c.Spec.IssuerRef.Name = "letsencrypt-prod" }, false},
		"writes another Secret": {func(c *cmv1.Certificate) { c.Spec.SecretName = "elsewhere" }, false},
	} {
		t.Run(name, func(t *testing.T) {
			existing := chartCertificate(appSecret)
			tc.change(existing)
			r, store := newSecretsReconciler(t, secretsGateway(), appTenant(), appListenerSet(), existing)
			reconcileGatewayKey(t, r)
			got := appCertificates(t, store)[appSecret]
			if got.UID != "chart-1" {
				t.Fatalf("UID = %q, the Certificate was replaced", got.UID)
			}
			owner := metav1.GetControllerOf(&got)
			if adopted := owner != nil && owner.UID == "set-1"; adopted != tc.adopted {
				t.Errorf("adopted = %v, want %v", adopted, tc.adopted)
			}
			if tc.adopted {
				if got.Labels["cozystack.io/gateway"] != "tenant-foo" || got.Labels["app.kubernetes.io/managed-by"] != "Helm" {
					t.Errorf("labels = %v, want the controller's beside Helm's", got.Labels)
				}
			} else if !reflect.DeepEqual(got.Spec, existing.Spec) {
				t.Errorf("spec = %+v, want it untouched", got.Spec)
			}
		})
	}
}

// TestReconcile_ListenerSetFailureStaysWithTheSet: a Certificate one tenant's
// quota refuses fails neither the other sets nor the Gateway they share.
func TestReconcile_ListenerSetFailureStaysWithTheSet(t *testing.T) {
	second := appListenerSet(httpsListener("https", "second.bar.foo.example.com", "second-tls"))
	second.Name, second.UID = "second", "set-2"
	r, store := newSecretsReconciler(t, secretsGateway(), appTenant(), appListenerSet(), second)
	refused := errors.New("exceeded quota")
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.CreateOption) error {
			if _, ok := o.(*cmv1.Certificate); ok && o.GetName() == appSecret {
				return refused
			}
			return c.Create(ctx, o, opts...)
		},
	})
	_, err := r.Reconcile(context.TODO(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(secretsGateway())})
	if !errors.Is(err, refused) {
		t.Errorf("err = %v, want it retried for %v", err, refused)
	}
	expectAppCertificates(t, store, "second-tls")
	tgw := &gatewayv1alpha1.TenantGateway{}
	if err := store.Get(context.TODO(), client.ObjectKeyFromObject(secretsGateway()), tgw); err != nil {
		t.Fatal(err)
	}
	if ready := meta.FindStatusCondition(tgw.Status.Conditions, "Ready"); ready != nil && ready.Reason == "ReconcileError" {
		t.Errorf("Ready = %+v, want the Gateway not to fail with one application", ready)
	}
}

// TestMappers_ListenerSetCertificates pins the events that bring the
// TenantGateway back.
func TestMappers_ListenerSetCertificates(t *testing.T) {
	want := []types.NamespacedName{{Namespace: "tenant-foo", Name: "cozystack"}}
	bare := appListenerSet()
	bare.Labels = nil
	issued := chartCertificate("gone-tls")
	issued.Spec.SecretName = "gone-tls"
	issued.Labels = listenerSetCertLabels(want[0])
	unrelated := chartCertificate("unrelated")
	unrelated.Spec.SecretName = "unrelated"

	r, _ := newSecretsReconciler(t, appListenerSet())
	for name, tc := range map[string]struct {
		got  []ctrl.Request
		want []types.NamespacedName
	}{
		"ListenerSet that asks no more":          {mapListenerSetToTenantGateway(context.TODO(), bare), want},
		"Certificate issued here":                {r.mapCertificateToTenantGateways(context.TODO(), issued), want},
		"Certificate that holds a wanted Secret": {r.mapCertificateToTenantGateways(context.TODO(), chartCertificate("app-gateway")), want},
		"unrelated Certificate":                  {r.mapCertificateToTenantGateways(context.TODO(), unrelated), nil},
	} {
		var got []types.NamespacedName
		for _, req := range tc.got {
			got = append(got, req.NamespacedName)
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: requests = %v, want %v", name, got, tc.want)
		}
	}
}
