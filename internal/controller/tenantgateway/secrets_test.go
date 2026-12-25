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
	"slices"
	"testing"

	cmv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	gatewayv1alpha1 "github.com/cozystack/cozystack/api/gateway/v1alpha1"
)

const (
	harborHost   = "harbor.foo.example.com"
	registryHost = "registry.foo.example.com"
)

func secretsGateway() *gatewayv1alpha1.TenantGateway {
	return &gatewayv1alpha1.TenantGateway{
		ObjectMeta: metav1.ObjectMeta{Name: "cozystack", Namespace: "tenant-foo", UID: "tgw-1"},
		Spec: gatewayv1alpha1.TenantGatewaySpec{
			Apex: "foo.example.com", CertMode: gatewayv1alpha1.CertModeHTTP01,
			GatewayClassName: "cilium", AttachedNamespaces: []string{"cozy-harbor"},
		},
	}
}

// newSecretsReconciler returns a Reconciler whose Client sees no Secret, as
// the manager's label-scoped cache does, and the store behind it.
func newSecretsReconciler(t *testing.T, objs ...client.Object) (*Reconciler, client.Client) {
	t.Helper()
	s := newScheme(t)
	store := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).
		WithStatusSubresource(&gatewayv1alpha1.TenantGateway{}, &gatewayv1.Gateway{}, &gatewayv1.HTTPRoute{}).Build()
	isSecret := func(kind string) bool { return kind == "Secret" || kind == "SecretList" }
	cached := interceptor.NewClient(store, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, o client.Object, opts ...client.GetOption) error {
			if gvk, err := c.GroupVersionKindFor(o); err == nil && isSecret(gvk.Kind) {
				return apierrors.NewNotFound(corev1.Resource("secrets"), key.Name)
			}
			return c.Get(ctx, key, o, opts...)
		},
		List: func(ctx context.Context, c client.WithWatch, l client.ObjectList, opts ...client.ListOption) error {
			if gvk, err := c.GroupVersionKindFor(l); err == nil && isSecret(gvk.Kind) {
				return nil
			}
			return c.List(ctx, l, opts...)
		},
	})
	return &Reconciler{Client: cached, Reader: store, Scheme: s}, store
}

func reconcileGatewayKey(t *testing.T, r *Reconciler) {
	t.Helper()
	if _, err := r.Reconcile(context.TODO(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(secretsGateway())}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
}

// issuedSecret is what cert-manager writes for a Certificate.
func issuedSecret(cert *cmv1.Certificate) *corev1.Secret {
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Namespace: cert.Namespace, Name: cert.Spec.SecretName,
		Annotations: map[string]string{cmv1.CertificateNameKey: cert.Name},
	}}
	if cert.Spec.SecretTemplate != nil {
		secret.Labels = cert.Spec.SecretTemplate.Labels
	}
	return secret
}

// orphanSecret is the Secret of a Certificate of tenantGateway that is gone.
func orphanSecret(name, tenantGateway string) *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Namespace: "tenant-foo", Name: name,
		Labels:      perListenerCertLabels(tenantGateway),
		Annotations: map[string]string{cmv1.CertificateNameKey: name},
	}}
}

func mustCreate(t *testing.T, c client.Client, o client.Object) {
	t.Helper()
	if err := c.Create(context.TODO(), o); err != nil {
		t.Fatalf("create %T %s: %v", o, o.GetName(), err)
	}
}

func getCertificate(t *testing.T, c client.Client, name string) *cmv1.Certificate {
	t.Helper()
	cert := &cmv1.Certificate{}
	if err := c.Get(context.TODO(), client.ObjectKey{Namespace: "tenant-foo", Name: name}, cert); err != nil {
		t.Fatalf("get Certificate %s: %v", name, err)
	}
	return cert
}

func expectSecrets(t *testing.T, c client.Client, want ...string) {
	t.Helper()
	list := &corev1.SecretList{}
	if err := c.List(context.TODO(), list); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, s := range list.Items {
		got = append(got, s.Name)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("Secrets = %v, want %v", got, want)
	}
}

// TestReconcile_DeletedRouteTakesItsSecret: the Certificate and the Secret of
// a hostname no route claims any more go together, and nothing else does.
func TestReconcile_DeletedRouteTakesItsSecret(t *testing.T) {
	tgw := secretsGateway()
	harbor, registry := perListenerCertName(tgw, harborHost), perListenerCertName(tgw, registryHost)
	route := httpRouteAttached("harbor", "cozy-harbor", harborHost)
	similar := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: tgw.Namespace, Name: "cozystack-harbor-tls"}}
	r, store := newSecretsReconciler(t, tgw, route, httpRouteAttached("registry", "cozy-harbor", registryHost), similar)
	reconcileGatewayKey(t, r)
	for _, name := range []string{harbor, registry} {
		mustCreate(t, store, issuedSecret(getCertificate(t, store, name)))
	}
	reconcileGatewayKey(t, r)
	expectSecrets(t, store, harbor, registry, similar.Name)

	if err := store.Delete(context.TODO(), route); err != nil {
		t.Fatal(err)
	}
	reconcileGatewayKey(t, r)
	if err := store.Get(context.TODO(), client.ObjectKey{Namespace: tgw.Namespace, Name: harbor}, &cmv1.Certificate{}); !apierrors.IsNotFound(err) {
		t.Errorf("Certificate of the deleted route: err = %v, want not found", err)
	}
	expectSecrets(t, store, registry, similar.Name)
}

// TestReconcile_UnlabelledSecretOfARetiredCertificate: a Secret issued before
// the Certificate had a secretTemplate goes with it too, unless cert-manager
// never took it over from whoever put it there.
func TestReconcile_UnlabelledSecretOfARetiredCertificate(t *testing.T) {
	for name, tc := range map[string]struct {
		annotations map[string]string
		kept        bool
	}{
		"issued by cert-manager":            {annotations: map[string]string{cmv1.CertificateNameKey: perListenerCertName(secretsGateway(), harborHost)}},
		"put there by hand":                 {kept: true},
		"copied from another Certificate's": {annotations: map[string]string{cmv1.CertificateNameKey: "harbor-ingress-tls"}, kept: true},
	} {
		t.Run(name, func(t *testing.T) {
			tgw := secretsGateway()
			route := httpRouteAttached("harbor", "cozy-harbor", harborHost)
			secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
				Namespace: tgw.Namespace, Name: perListenerCertName(tgw, harborHost), Annotations: tc.annotations,
			}}
			r, store := newSecretsReconciler(t, tgw, route, secret)
			reconcileGatewayKey(t, r)
			expectSecrets(t, store, secret.Name)
			if err := store.Delete(context.TODO(), route); err != nil {
				t.Fatal(err)
			}
			reconcileGatewayKey(t, r)
			if tc.kept {
				expectSecrets(t, store, secret.Name)
			} else {
				expectSecrets(t, store)
			}
		})
	}
}

// TestReconcile_SweepsOrphanSecrets: a Secret whose Certificate went in an
// earlier, interrupted pass is found by its labels. A Secret that merely looks
// like one, or that the Gateway serves, stays.
func TestReconcile_SweepsOrphanSecrets(t *testing.T) {
	tgw := secretsGateway()
	tgw.Spec.CertMode = gatewayv1alpha1.CertModeExistingSecret
	tgw.Spec.WildcardSecretRef = &corev1.LocalObjectReference{Name: "cozystack-chosen-00000000-tls"}

	seeded := orphanSecret("cozystack-seeded-00000000-tls", tgw.Name)
	seeded.Annotations[cmv1.CertificateNameKey] = "dashboard-web-tls"
	r, store := newSecretsReconciler(t, tgw,
		orphanSecret("cozystack-gone-00000000-tls", tgw.Name),
		orphanSecret("other-gone-00000000-tls", "other"),
		orphanSecret(tgw.Spec.WildcardSecretRef.Name, tgw.Name),
		seeded,
	)
	reconcileGatewayKey(t, r)
	expectSecrets(t, store, "other-gone-00000000-tls", tgw.Spec.WildcardSecretRef.Name, seeded.Name)
}

// TestReconcile_DeletedTenantGatewayTakesItsSecrets: the garbage collector
// removes the Certificates some time after the TenantGateway. Until then
// cert-manager would issue a deleted Secret again, so it stays.
func TestReconcile_DeletedTenantGatewayTakesItsSecrets(t *testing.T) {
	tgw := secretsGateway()
	name := perListenerCertName(tgw, harborHost)
	r, store := newSecretsReconciler(t, tgw, httpRouteAttached("harbor", "cozy-harbor", harborHost))
	reconcileGatewayKey(t, r)
	cert := getCertificate(t, store, name)
	mustCreate(t, store, issuedSecret(cert))
	if err := store.Delete(context.TODO(), tgw); err != nil {
		t.Fatal(err)
	}
	reconcileGatewayKey(t, r)
	expectSecrets(t, store, name)
	if err := store.Delete(context.TODO(), cert); err != nil {
		t.Fatal(err)
	}
	reconcileGatewayKey(t, r)
	expectSecrets(t, store)
}
