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
	"fmt"
	"slices"
	"strings"
	"time"

	cmv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	cmmetav1 "github.com/cert-manager/cert-manager/pkg/apis/meta/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	gatewayv1alpha1 "github.com/cozystack/cozystack/api/gateway/v1alpha1"
)

// issueCertificatesLabel, set to "true" on a ListenerSet, asks this
// controller for the certificates its HTTPS listeners serve. It is a
// contract between cozy-lib.gateway.listenerset, which sets it, and this
// file, not an API for users. A set without it brings its own Secrets.
const issueCertificatesLabel = "gateway.cozystack.io/issue-certificates"

// secretHandOverDelay separates the pass that hands an issued Secret over to
// a new Certificate from the pass that creates the Certificate. cert-manager
// watches the two kinds apart, and one that sees the Certificate before the
// change of the Secret orders a certificate it already has.
const secretHandOverDelay = 5 * time.Second

// listenerSetCertLabels marks a Certificate issued for a ListenerSet and,
// through its secretTemplate, the Secret. Both live in the namespace of the
// ListenerSet, so on top of perListenerCertLabels they name the Gateway's.
func listenerSetCertLabels(gateway types.NamespacedName) map[string]string {
	labels := perListenerCertLabels(gateway.Name)
	labels[cozystackGatewayKey] = gateway.Namespace
	return labels
}

// listenerSetGateway returns the Gateway a ListenerSet attaches to, which is
// also the key of the TenantGateway that owns it, if one does.
func listenerSetGateway(set *gatewayv1.ListenerSet) (types.NamespacedName, bool) {
	ref := set.Spec.ParentRef
	if (ref.Group != nil && *ref.Group != gatewayv1.GroupName) || (ref.Kind != nil && *ref.Kind != "Gateway") {
		return types.NamespacedName{}, false
	}
	key := types.NamespacedName{Namespace: set.Namespace, Name: string(ref.Name)}
	if ref.Namespace != nil {
		key.Namespace = string(*ref.Namespace)
	}
	return key, true
}

// listenerSecrets returns the names of the Secrets in the set's own namespace
// that l serves. A passthrough listener serves none, and one in another
// namespace is not the application's to have issued.
func listenerSecrets(set *gatewayv1.ListenerSet, l *gatewayv1.ListenerEntry) []string {
	if l.Protocol != gatewayv1.HTTPSProtocolType || l.TLS == nil ||
		(l.TLS.Mode != nil && *l.TLS.Mode != gatewayv1.TLSModeTerminate) {
		return nil
	}
	var names []string
	for _, ref := range l.TLS.CertificateRefs {
		if (ref.Group != nil && *ref.Group != "") || (ref.Kind != nil && *ref.Kind != "Secret") ||
			(ref.Namespace != nil && string(*ref.Namespace) != set.Namespace) {
			continue
		}
		names = append(names, string(ref.Name))
	}
	return names
}

func servesSecret(set *gatewayv1.ListenerSet, name string) bool {
	return slices.ContainsFunc(set.Spec.Listeners, func(l gatewayv1.ListenerEntry) bool {
		return slices.Contains(listenerSecrets(set, &l), name)
	})
}

// uncached reads past the manager's cache; see Reconciler.Reader.
func (r *Reconciler) uncached() client.Reader {
	if r.Reader != nil {
		return r.Reader
	}
	return r.Client
}

// reconcileListenerSetCertificates keeps a Certificate for every Secret the
// HTTPS listeners of an opted-in ListenerSet serve, and deletes the ones a
// set no longer asks for. It reports whether another pass is due after
// secretHandOverDelay.
//
// The controller issues them rather than the application's chart because a
// Helm release that holds a Certificate waits for the ACME order, and one
// that fails rolls the ListenerSet back with it.
//
// Only http01 issues. In dns01 and existingSecret the Gateway's wildcard
// listeners serve the names, and edge admits no ListenerSet.
//
// One set that cannot be served does not hold back the others.
func (r *Reconciler) reconcileListenerSetCertificates(ctx context.Context, tgw *gatewayv1alpha1.TenantGateway) (bool, error) {
	sets := &gatewayv1.ListenerSetList{}
	if err := r.List(ctx, sets); err != nil {
		return false, fmt.Errorf("list ListenerSets: %w", err)
	}
	var errs []error
	again := false
	for i := range sets.Items {
		set := &sets.Items[i]
		if gateway, ok := listenerSetGateway(set); !ok || gateway != client.ObjectKeyFromObject(tgw) || !set.DeletionTimestamp.IsZero() {
			continue
		}
		// The ACME ListenerSet, which serves plain HTTP.
		if ownedByTenantGateway(set.OwnerReferences, tgw) {
			continue
		}
		pending, err := r.reconcileCertificatesOf(ctx, tgw, set)
		if err != nil {
			errs = append(errs, fmt.Errorf("certificates of ListenerSet %s: %w", client.ObjectKeyFromObject(set), err))
		}
		again = again || pending
	}
	inUse := ""
	if tgw.Spec.WildcardSecretRef != nil {
		inUse = tgw.Spec.WildcardSecretRef.Name
	}
	errs = append(errs, r.sweepListenerSetSecrets(ctx, client.ObjectKeyFromObject(tgw), inUse))
	return again, errors.Join(errs...)
}

func (r *Reconciler) reconcileCertificatesOf(ctx context.Context, tgw *gatewayv1alpha1.TenantGateway, set *gatewayv1.ListenerSet) (bool, error) {
	wanted, err := r.listenerSetHostnames(ctx, tgw, set)
	if err != nil {
		return false, err
	}
	certs := &cmv1.CertificateList{}
	if err := r.List(ctx, certs, client.InNamespace(set.Namespace)); err != nil {
		return false, fmt.Errorf("list Certificates: %w", err)
	}

	var errs []error
	again := false
	for name, hostnames := range wanted {
		pending, err := r.ensureListenerSetCertificate(ctx, tgw, set, name, hostnames, certs.Items)
		if err != nil {
			errs = append(errs, fmt.Errorf("certificate %s: %w", name, err))
		}
		again = again || pending
	}
	for i := range certs.Items {
		c := &certs.Items[i]
		if _, keep := wanted[c.Name]; keep || !metav1.IsControlledBy(c, set) || c.Labels[cozystackManagedByLabel] != cozystackManagedByValue {
			continue
		}
		if err := r.Delete(ctx, c); err != nil && !apierrors.IsNotFound(err) {
			errs = append(errs, fmt.Errorf("delete Certificate %s: %w", c.Name, err))
		}
	}
	return again, errors.Join(errs...)
}

// listenerSetHostnames returns the hostnames to certify, by the Secret that
// is to hold the certificate.
//
// Admission has already judged the hostnames, but only on a write of the set,
// so the rule of cozystack-listenerset-hostname-policy is applied again to
// what the namespace is labelled with now. The names are further bound to
// those the ACME ListenerSet answers a challenge for: an order for any other,
// the bare apex included, can only fail.
func (r *Reconciler) listenerSetHostnames(ctx context.Context, tgw *gatewayv1alpha1.TenantGateway, set *gatewayv1.ListenerSet) (map[string][]string, error) {
	if !solvesHTTP01(tgw) || set.Labels[issueCertificatesLabel] != "true" {
		return nil, nil
	}
	ns := &corev1.Namespace{}
	key := types.NamespacedName{Name: set.Namespace}
	if err := r.Get(ctx, key, ns); client.IgnoreNotFound(err) != nil {
		return nil, fmt.Errorf("get Namespace: %w", err)
	}
	if ns.Labels[namespaceGatewayLabel] != tgw.Namespace {
		// Nothing brings the TenantGateway back when the label arrives, so
		// a cache that is behind must not have the last word.
		if err := r.uncached().Get(ctx, key, ns); err != nil {
			return nil, fmt.Errorf("get Namespace: %w", err)
		}
		if ns.Labels[namespaceGatewayLabel] != tgw.Namespace {
			return nil, nil
		}
	}
	host := strings.ToLower(ns.Labels[namespaceHostLabel])

	wanted := map[string][]string{}
	for i := range set.Spec.Listeners {
		l := &set.Spec.Listeners[i]
		if l.Hostname == nil {
			continue
		}
		hostname := string(*l.Hostname)
		if strings.HasPrefix(hostname, "*") || !strings.HasSuffix(hostname, "."+tgw.Spec.Apex) ||
			(host != "" && !hostnameWithinApex(hostname, host)) {
			log.FromContext(ctx).Info("no certificate for a listener hostname this Gateway cannot certify",
				"namespace", set.Namespace, "listenerSet", set.Name, "hostname", hostname)
			continue
		}
		for _, name := range listenerSecrets(set, l) {
			if !slices.Contains(wanted[name], hostname) {
				wanted[name] = append(wanted[name], hostname)
			}
		}
	}
	for _, hostnames := range wanted {
		slices.Sort(hostnames)
	}
	return wanted, nil
}

// renderListenerSetCertificate builds the Certificate for a Secret the set
// serves. It is named after the Secret, which is what lets the sweep tell a
// Secret issued here from one put in place by hand.
//
// The issuer is the ClusterIssuer, whose solver answers in every attached
// namespace; the Issuer of the Gateway's own listeners cannot be referenced
// from here. Its group is spelled out because the Certificates to take over
// from a chart spell it out too.
func (r *Reconciler) renderListenerSetCertificate(tgw *gatewayv1alpha1.TenantGateway, set *gatewayv1.ListenerSet, name string, hostnames []string) (*cmv1.Certificate, error) {
	labels := listenerSetCertLabels(client.ObjectKeyFromObject(tgw))
	cert := &cmv1.Certificate{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: set.Namespace, Labels: labels},
		Spec: cmv1.CertificateSpec{
			SecretName:     name,
			SecretTemplate: &cmv1.CertificateSecretTemplate{Labels: labels},
			IssuerRef: cmmetav1.IssuerReference{
				Group: "cert-manager.io",
				Kind:  cmv1.ClusterIssuerKind,
				Name:  clusterIssuerName(tgw.Namespace),
			},
			DNSNames: hostnames,
		},
	}
	if err := r.ownByListenerSet(set, cert); err != nil {
		return nil, err
	}
	return cert, nil
}

// ownByListenerSet has the Certificate deleted with its set. It does not
// block the deletion of the set, which would take a grant on the finalizers
// of every ListenerSet where the apiserver enforces it.
func (r *Reconciler) ownByListenerSet(set *gatewayv1.ListenerSet, cert *cmv1.Certificate) error {
	if err := controllerutil.SetControllerReference(set, cert, r.Scheme, controllerutil.WithBlockOwnerDeletion(false)); err != nil {
		return fmt.Errorf("set controller reference: %w", err)
	}
	return nil
}

// ensureListenerSetCertificate creates or updates the Certificate for one
// Secret of the set, and reports whether it has to be called again after
// secretHandOverDelay. certs are the Certificates of the set's namespace.
//
// A Certificate of somebody else that is in the way is waited for rather than
// replaced: the one cert-manager keeps for an Ingress would be fought over,
// and of two that name one Secret cert-manager serves only one. Its deletion
// brings the TenantGateway back.
func (r *Reconciler) ensureListenerSetCertificate(ctx context.Context, tgw *gatewayv1alpha1.TenantGateway, set *gatewayv1.ListenerSet, name string, hostnames []string, certs []cmv1.Certificate) (bool, error) {
	logger := log.FromContext(ctx).WithValues("namespace", set.Namespace, "listenerSet", set.Name, "certificate", name)
	desired, err := r.renderListenerSetCertificate(tgw, set, name, hostnames)
	if err != nil {
		return false, err
	}

	if i := slices.IndexFunc(certs, func(c cmv1.Certificate) bool { return c.Name == name }); i >= 0 {
		return false, r.updateListenerSetCertificate(ctx, set, certs[i].DeepCopy(), desired)
	}
	if i := slices.IndexFunc(certs, func(c cmv1.Certificate) bool { return c.Spec.SecretName == name }); i >= 0 {
		logger.Info("waiting for another Certificate to release the Secret", "other", certs[i].Name)
		return false, nil
	}
	handedOver, err := r.handOverSecret(ctx, desired)
	if err != nil || handedOver {
		return handedOver, err
	}
	if err := r.Create(ctx, desired); err != nil {
		return false, fmt.Errorf("create: %w", err)
	}
	logger.V(1).Info("created Certificate for a ListenerSet")
	return false, nil
}

// updateListenerSetCertificate brings an existing Certificate to desired. One
// without an owner is taken over if it already asks this Gateway's
// ClusterIssuer for this Secret, which is what an application's chart
// rendered before the controller issued it. Nothing in it that cert-manager
// issues by changes, so no certificate is ordered.
func (r *Reconciler) updateListenerSetCertificate(ctx context.Context, set *gatewayv1.ListenerSet, existing, desired *cmv1.Certificate) error {
	owner := metav1.GetControllerOf(existing)
	adoptable := owner == nil && existing.Spec.SecretName == desired.Spec.SecretName && existing.Spec.IssuerRef == desired.Spec.IssuerRef
	if !existing.DeletionTimestamp.IsZero() || (!adoptable && !metav1.IsControlledBy(existing, set)) {
		log.FromContext(ctx).Info("waiting for a Certificate that does not belong to the ListenerSet to go",
			"namespace", set.Namespace, "listenerSet", set.Name, "certificate", existing.Name)
		return nil
	}
	labels := mergeLabels(existing.Labels, desired.Labels)
	if owner != nil && labelsEqual(existing.Labels, labels) && equality.Semantic.DeepEqual(existing.Spec, desired.Spec) {
		return nil
	}
	existing.Labels = labels
	existing.Spec = desired.Spec
	if err := r.ownByListenerSet(set, existing); err != nil {
		return err
	}
	if err := r.Update(ctx, existing); err != nil {
		return fmt.Errorf("update: %w", err)
	}
	return nil
}

// handOverSecret makes the certificate already in the Secret of cert pass for
// one issued for cert, and reports whether it changed anything.
//
// cert-manager decides by the annotations it left on the Secret. If they name
// another Certificate or another issuer it orders again, however valid the
// certificate is, and an application that moves here from an Ingress or from
// a Certificate of its chart spends one of the few duplicates an ACME server
// grants a week. Only what the same ACME server issued is handed over. Whether
// it covers the hostnames and how long it lasts, cert-manager still checks.
//
// The caller has made sure that no Certificate names the Secret.
func (r *Reconciler) handOverSecret(ctx context.Context, cert *cmv1.Certificate) (bool, error) {
	secret := &metav1.PartialObjectMetadata{}
	secret.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("Secret"))
	if err := r.uncached().Get(ctx, types.NamespacedName{Namespace: cert.Namespace, Name: cert.Spec.SecretName}, secret); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	issuedFor := secret.Annotations[cmv1.CertificateNameKey]
	issuedBy := cmmetav1.IssuerReference{
		Group: secret.Annotations[cmv1.IssuerGroupAnnotationKey],
		Kind:  secret.Annotations[cmv1.IssuerKindAnnotationKey],
		Name:  secret.Annotations[cmv1.IssuerNameAnnotationKey],
	}
	if issuedBy.Group == "" {
		issuedBy.Group = cert.Spec.IssuerRef.Group
	}
	if issuedFor == "" || (issuedFor == cert.Name && issuedBy == cert.Spec.IssuerRef) {
		return false, nil
	}
	before, err := r.acmeServer(ctx, cert.Namespace, issuedBy)
	if err != nil {
		return false, err
	}
	now, err := r.acmeServer(ctx, cert.Namespace, cert.Spec.IssuerRef)
	if err != nil {
		return false, err
	}
	if before == "" || before != now {
		return false, nil
	}

	patch := client.MergeFromWithOptions(secret.DeepCopy(), client.MergeFromWithOptimisticLock{})
	secret.Annotations[cmv1.CertificateNameKey] = cert.Name
	secret.Annotations[cmv1.IssuerGroupAnnotationKey] = cert.Spec.IssuerRef.Group
	secret.Annotations[cmv1.IssuerKindAnnotationKey] = cert.Spec.IssuerRef.Kind
	secret.Annotations[cmv1.IssuerNameAnnotationKey] = cert.Spec.IssuerRef.Name
	if err := r.Patch(ctx, secret, patch); err != nil {
		return false, fmt.Errorf("hand over Secret: %w", err)
	}
	log.FromContext(ctx).Info("handed an issued Secret over to a new Certificate",
		"namespace", cert.Namespace, "secret", secret.Name, "issuedFor", issuedFor)
	return true, nil
}

// acmeServer returns the ACME directory of the issuer ref names from
// namespace, or nothing if it is gone or is not an ACME issuer.
func (r *Reconciler) acmeServer(ctx context.Context, namespace string, ref cmmetav1.IssuerReference) (string, error) {
	var spec *cmv1.IssuerSpec
	var err error
	switch {
	case ref.Group != "cert-manager.io":
		return "", nil
	case ref.Kind == cmv1.ClusterIssuerKind:
		issuer := &cmv1.ClusterIssuer{}
		err = r.Get(ctx, types.NamespacedName{Name: ref.Name}, issuer)
		spec = &issuer.Spec
	default:
		issuer := &cmv1.Issuer{}
		err = r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: ref.Name}, issuer)
		spec = &issuer.Spec
	}
	if err != nil {
		if apierrors.IsNotFound(err) {
			return "", nil
		}
		return "", fmt.Errorf("get %s %s: %w", ref.Kind, ref.Name, err)
	}
	if spec.ACME == nil {
		return "", nil
	}
	return spec.ACME.Server, nil
}

// sweepListenerSetSecrets deletes the Secrets issued for ListenerSets of the
// gateway whose Certificate is gone, by the rules of sweepPerListenerSecrets,
// and with one more: a Secret a ListenerSet still names stays. The Certificate
// may be on its way back, or the application may have stopped asking for one,
// and either way the listener would go down with the Secret.
//
// inUse is the wildcard Secret of the Gateway, if it has one.
func (r *Reconciler) sweepListenerSetSecrets(ctx context.Context, gateway types.NamespacedName, inUse string) error {
	list := &metav1.PartialObjectMetadataList{}
	list.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("SecretList"))
	// The applications are in any number of namespaces, so this reads across
	// the cluster. Version 0 lets the apiserver answer from its cache instead
	// of reading every Secret out of etcd; the preconditions of the deletion
	// make up for its age.
	if err := r.uncached().List(ctx, list, client.MatchingLabels(listenerSetCertLabels(gateway)),
		&client.ListOptions{Raw: &metav1.ListOptions{ResourceVersion: "0"}}); err != nil {
		return fmt.Errorf("list Secrets of ListenerSets: %w", err)
	}
	var errs []error
	for i := range list.Items {
		secret := &list.Items[i]
		key := client.ObjectKeyFromObject(secret)
		if secret.Annotations[cmv1.CertificateNameKey] != secret.Name || key == (types.NamespacedName{Namespace: gateway.Namespace, Name: inUse}) {
			continue
		}
		// The cache settles it for a Secret in use, which is nearly all of
		// them. Only a deletion needs to be sure.
		needed, err := secretNeeded(ctx, r.Client, key)
		if err == nil && !needed {
			needed, err = secretNeeded(ctx, r.uncached(), key)
		}
		if err == nil && !needed {
			err = r.deleteOrphanSecret(ctx, secret)
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// secretNeeded reports whether a Certificate writes the Secret or a
// ListenerSet serves it.
func secretNeeded(ctx context.Context, reader client.Reader, key types.NamespacedName) (bool, error) {
	certs := &cmv1.CertificateList{}
	if err := reader.List(ctx, certs, client.InNamespace(key.Namespace)); err != nil {
		return false, fmt.Errorf("list Certificates: %w", err)
	}
	if slices.ContainsFunc(certs.Items, func(c cmv1.Certificate) bool { return c.Spec.SecretName == key.Name }) {
		return true, nil
	}
	sets := &gatewayv1.ListenerSetList{}
	if err := reader.List(ctx, sets, client.InNamespace(key.Namespace)); err != nil {
		return false, fmt.Errorf("list ListenerSets: %w", err)
	}
	return slices.ContainsFunc(sets.Items, func(s gatewayv1.ListenerSet) bool { return servesSecret(&s, key.Name) }), nil
}
