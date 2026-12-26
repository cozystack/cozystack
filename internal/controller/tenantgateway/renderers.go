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
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	cmacmev1 "github.com/cert-manager/cert-manager/pkg/apis/acme/v1"
	cmv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	cmmetav1 "github.com/cert-manager/cert-manager/pkg/apis/meta/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	gatewayv1alpha1 "github.com/cozystack/cozystack/api/gateway/v1alpha1"
)

// Label keys / values written by this controller. Hoisted to consts
// to keep occurrences in sync (CI's goconst flags ≥2 duplicates).
const (
	cozystackManagedByLabel   = "cozystack.io/managed-by"
	cozystackManagedByValue   = "cozystack-controller"
	cozystackTenantGatewayKey = "cozystack.io/tenantgateway"
	cozystackPerListenerCert  = "cozystack.io/per-listener-cert"
	cozystackGatewayKey       = "cozystack.io/gateway"

	// namespaceGatewayLabel marks a Namespace as attaching to the
	// Gateway owned by the tenant named in its value. Apps/tenant
	// chart writes it via namespace.yaml (own name when owning a
	// Gateway, inherited ancestor name otherwise); cozystack-
	// controller patches it onto every namespace in
	// TenantGateway.Spec.AttachedNamespaces so cozy-* system
	// namespaces (cert-manager, monitoring, harbor, …) reach the
	// publishing Gateway alongside the tenant tree.
	namespaceGatewayLabel = "namespace.cozystack.io/gateway"

	// namespaceHostLabel carries the tenant's domain, which the hostname
	// policies hold everything the namespace publishes to.
	namespaceHostLabel = "namespace.cozystack.io/host"

	// namespaceGatewayManagedByAnnotation tags namespaces the
	// controller wrote namespaceGatewayLabel onto. Labels without
	// this annotation are Helm-owned (apps/tenant chart) and the
	// controller MUST NOT strip them — stripping a chart-written
	// label would break inheritance for every child tenant under
	// this Gateway every reconcile cycle. The annotation also
	// scopes GC to "labels this specific TenantGateway wrote": if
	// two TGWs ever shared an attached namespace name (they
	// can't, but defensively), each only manages its own writes.
	namespaceGatewayManagedByAnnotation = "cozystack.io/gateway-attached-by"
)

// acmeServerForIssuer maps the operator-facing issuerName field to
// the concrete ACME server URL. Empty → default to letsencrypt-prod
// to match the CRD default and the historical chart behaviour.
func acmeServerForIssuer(name gatewayv1alpha1.IssuerName) (string, error) {
	switch name {
	case "", gatewayv1alpha1.IssuerNameLetsEncryptProd:
		return letsencryptProdServer, nil
	case gatewayv1alpha1.IssuerNameLetsEncryptStage:
		return letsencryptStageServer, nil
	default:
		return "", fmt.Errorf("unsupported issuerName %q (supported: letsencrypt-prod, letsencrypt-stage)", name)
	}
}

// httpRedirectRouteName returns the name of the controller-owned
// http→https redirect HTTPRoute for this TenantGateway. Shared by the
// renderer and by collectHostnameClaims, which excludes exactly this
// route from the hostname-claim set, so the two must agree on the name.
func httpRedirectRouteName(tgw *gatewayv1alpha1.TenantGateway) string {
	return tgw.Name + "-http-redirect"
}

// acmeListenerSetName returns the name of the controller-owned
// ListenerSet that HTTP-01 challenges from the attached namespaces are
// answered on. Shared by everything that names the set as a parent.
func acmeListenerSetName(tgw *gatewayv1alpha1.TenantGateway) string {
	return tgw.Name + "-acme"
}

// solvesHTTP01 reports whether certificates for this Gateway are issued
// through the HTTP-01 challenge, which is what an unset certMode means.
func solvesHTTP01(tgw *gatewayv1alpha1.TenantGateway) bool {
	return tgw.Spec.CertMode == gatewayv1alpha1.CertModeHTTP01 || tgw.Spec.CertMode == ""
}

// acmeChallengeNamespace is where cert-manager itself runs. Hardcoded to
// the cozystack platform default; if you ever move cert-manager out of
// cozy-cert-manager, add a TenantGateway spec field to override this.
//
// It is not where the HTTP-01 solver HTTPRoute appears: cert-manager
// creates the Challenge, and with it the solver route, in the
// Certificate's own namespace, which for these per-listener certs is the
// tenant namespace. That namespace is already on the port-80 allow list
// on its own account, so this entry is belt and braces.
const acmeChallengeNamespace = "cozy-cert-manager"

// buildAllowedRoutes computes the AllowedRoutes block the
// HTTPS-terminate and port-443 passthrough listeners carry. The
// native-port listeners from tlsPassthroughListeners do not: they take
// a narrower one from allowedRoutesFromValues, naming the publishing
// tenant's namespace alone. It is a label selector matching
// namespace.cozystack.io/gateway = <tgw.Namespace>. Every namespace
// carrying that label attaches to this Gateway. The label has two
// writers:
//
//   - apps/tenant chart namespace.yaml — every tenant namespace
//     gets the label pointing at the nearest ancestor that owns a
//     Gateway (self if owning, inherited otherwise). This is how
//     child tenants attach without their own LB IP / Certificate.
//   - cozystack-controller (see ensureNamespaceLabels in
//     reconciler.go) — patches the label onto every namespace
//     in tgw.Spec.AttachedNamespaces so cozy-* system namespaces
//     reach the Gateway alongside the tenant tree.
//
// The previous shape pinned a static `kubernetes.io/metadata.name
// In [list]` whitelist. That foreclosed inheritance because a child
// tenant's namespace was not literally on the list. The label-
// based selector restores inheritance parity with the legacy
// ingress flow and matches the upstream Gateway API multi-tenancy
// pattern (Kamaji, GKE, Istio Ambient).
func buildAllowedRoutes(tgw *gatewayv1alpha1.TenantGateway) *gatewayv1.AllowedRoutes {
	from := gatewayv1.NamespacesFromSelector
	return &gatewayv1.AllowedRoutes{
		Namespaces: &gatewayv1.RouteNamespaces{
			From: &from,
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{
					namespaceGatewayLabel: tgw.Namespace,
				},
			},
		},
	}
}

// buildAllowedListeners computes which namespaces may attach a
// ListenerSet to this Gateway: the ones buildAllowedRoutes admits
// routes from, by the same selector, so a namespace that may publish a
// hostname through a route may publish it through a listener of its own
// and no other namespace may.
//
// Edge gets none, which Gateway API reads as "no ListenerSets". TLS
// ends at the class provider there and the Gateway serves plain HTTP on
// port 80 alone, so a set carrying an HTTPS or a TLS-passthrough
// listener would open a port nothing forwards to. Leaving the field out
// has the set report NotAllowed instead of being accepted and never
// reached.
func buildAllowedListeners(tgw *gatewayv1alpha1.TenantGateway) *gatewayv1.AllowedListeners {
	if tgw.Spec.CertMode == gatewayv1alpha1.CertModeEdge {
		return nil
	}
	routes := buildAllowedRoutes(tgw).Namespaces
	return &gatewayv1.AllowedListeners{
		Namespaces: &gatewayv1.ListenerNamespaces{
			From:     routes.From,
			Selector: routes.Selector,
		},
	}
}

// buildHTTPListenerAllowedRoutes returns a strictly narrower
// allowedRoutes for the port-80 listener: only the tenant namespace,
// where both the controller-owned http→https redirect HTTPRoute and
// cert-manager's transient HTTP-01 solver route under
// /.well-known/acme-challenge/ live, plus the namespace cert-manager
// itself runs in (see acmeChallengeNamespace).
//
// Why: app HTTPRoutes (harbor, keycloak, dashboard, bucket) attach
// by hostname with no sectionName, so any of them the filter admits
// reaches the HTTP listener and can serve plaintext there. The filter
// keeps out the ones published from elsewhere; an app in the Gateway's
// own namespace is admitted and is not covered by this. Restricting the HTTP
// listener's allowedRoutes namespaces keeps out routes from the other
// cozy-* namespaces and from inheriting child tenants. The Gateway's
// own namespace stays open, because the redirect and the ACME solver
// route both live there, and so does acmeChallengeNamespace.
func buildHTTPListenerAllowedRoutes(tgw *gatewayv1alpha1.TenantGateway) *gatewayv1.AllowedRoutes {
	return allowedRoutesFromValues(httpListenerNamespaces(tgw))
}

// httpListenerNamespaces is the attach set of the port-80 listener. The
// claims pass reads it to tell a route that selects that listener and
// is admitted by it from one that selects it and is not, and the render
// reads it to write the selector, so the two cannot disagree.
func httpListenerNamespaces(tgw *gatewayv1alpha1.TenantGateway) []string {
	values := []string{tgw.Namespace}
	if acmeChallengeNamespace != tgw.Namespace {
		values = append(values, acmeChallengeNamespace)
	}
	return values
}

// The ports the Gateway's own HTTP listeners are published on. The
// port-80 listener carries the ACME challenge route and the redirect,
// and the HTTP-01 terminate listener rendered for each claimed hostname
// sits on 443. A route that pins a parentRef port is attached to the
// listeners on that port alone, so these are what such a pin is judged
// against.
const (
	httpListenerName  = "http"
	httpListenerPort  = 80
	httpsListenerPort = 443
)

// wildcardLabel stands in for a leading "*" in the names derived from a
// hostname. Gateway API admits "*." as the first label of a listener or
// route hostname and refuses "*" in a listener name, and a Certificate
// object name is a DNS-1123 subdomain that refuses it too.
const wildcardLabel = "wildcard"

func allowedRoutesFromValues(values []string) *gatewayv1.AllowedRoutes {
	from := gatewayv1.NamespacesFromSelector
	return &gatewayv1.AllowedRoutes{
		Namespaces: &gatewayv1.RouteNamespaces{
			From: &from,
			Selector: &metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{
					{
						Key:      "kubernetes.io/metadata.name",
						Operator: metav1.LabelSelectorOpIn,
						Values:   values,
					},
				},
			},
		},
	}
}

// hostnameFirstLabel returns the first DNS label of a hostname (the
// part before the first '.'), normalised to lowercase, with a wildcard
// label rewritten to wildcardLabel. The lowercase
// pass is defensive: Gateway listener names and Certificate object
// names both must satisfy RFC 1123 (lowercase), so an upper-case
// input hostname like `HARBOR.foo.example.com` would otherwise
// produce an invalid listener name `https-HARBOR-...`. The upstream
// Gateway API admission webhook normalises hostnames already, but
// running ToLower here matches what hostnameSuffix does and keeps
// the contract local.
//
// The wildcard rewrite is the same contract on the other character the
// hostname rule admits and the name rules do not. A name built from
// "*" is refused by the apiserver, and refused for the whole Gateway
// rather than for the one listener, so every other listener on it
// stops converging. The rewrite reaches no name that was admissible
// before it: "*" is the one label it touches, and the suffix hashes
// the whole hostname, asterisk included, so a hostname whose first
// label is the word itself still gets a name of its own.
func hostnameFirstLabel(hostname string) string {
	hostname = strings.ToLower(hostname)
	label, _, _ := strings.Cut(hostname, ".")
	if label == "*" {
		return wildcardLabel
	}
	return label
}

// hostnameSuffix returns a short stable suffix derived from the full
// hostname so that two routes whose first label collides
// ("harbor.foo.example.com" vs "harbor.alice.example.com") produce
// distinct listener / cert names. Without this suffix, listener
// admission rejects the second listener with a duplicate-name error
// and the entire Gateway becomes Programmed=False.
func hostnameSuffix(hostname string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(hostname)))
	return hex.EncodeToString(sum[:4])
}

// passthroughListenerPrefix is the "tls-" prefix both passthrough
// render loops (TLSPassthroughServices and TLSPassthroughListeners) put
// in front of their identifier to form the Gateway listener name.
// Hoisted to a const so the collision check below and the two render
// sites can never drift apart.
const passthroughListenerPrefix = "tls-"

// isReservedGatewayPort reports whether port is one renderGateway always
// occupies with its own listeners: 80 (the http listener carrying the
// ACME challenge and the http->https redirect) and 443 (the
// HTTPS-terminate listeners and the port-443 TLSPassthroughServices
// listeners). A native-port passthrough listener must avoid both: a TLS
// listener on port 80 alongside the HTTP listener, or on 443 alongside a
// terminate listener for the same hostname, is a protocol conflict.
// Gateway API admits either — its listener uniqueness rule keys on
// (port, protocol, hostname), so differing protocols are distinct — and
// calls for the conflict to surface as Conflicted on both listeners,
// which then serve nothing. Cilium marks such a pair Conflicted from the
// listener specs alone (listenerPairConflict in
// operator/pkg/gateway-api/status_listener.go, v1.20.2). Rejecting the
// entry up front turns either into a per-field error on TenantGateway
// status instead.
//
// A function rather than a package-level set: the ports are a property
// of what renderGateway emits, so nothing should be able to write to
// them from another file.
func isReservedGatewayPort(port int32) bool {
	return port == httpListenerPort || port == httpsListenerPort
}

// maxGatewayListeners mirrors the MaxItems Gateway API declares on
// Gateway.spec.listeners. Exceeding it fails admission on the whole
// Gateway, so renderGateway checks the assembled total against it.
const maxGatewayListeners = 64

// maxListenerSetListeners is the same bound on ListenerSet.spec.listeners,
// counted apart from the Gateway's.
const maxListenerSetListeners = 64

// maxGatewayNameLength is the bound Gateway API puts on both a listener
// name (SectionName) and a listener hostname. Named once because the
// rendered values this package builds have to fit it, and the fields
// they are built from are bounded separately from their sum.
const maxGatewayNameLength = 253

// validatePassthroughListenerCertMode refuses passthrough listeners
// under edge, which ends TLS at the class provider and renders no TLS
// listener for an entry to bind to.
//
// It judges the field against a sibling field rather than against
// itself, which is why it is separate from
// validateTLSPassthroughListeners. The wildcard "*.<apex>" terminate
// listener of dns01 and existingSecret SNI-overlaps every entry, but on
// another port: Gateway API treats listeners on different ports as
// compatible, and the shipped Cilium (v1.20.2) gives each port its own
// Envoy listener when their SNI overlaps (NeedsCrossProtocolSplit in
// operator/pkg/model/model.go), so neither reaches the other's backend.
//
// Relaxing or tightening this means editing two copies, this one and
// the matching CEL rule on TenantGatewaySpec.
func validatePassthroughListenerCertMode(listeners []gatewayv1alpha1.TLSPassthroughListener, mode gatewayv1alpha1.CertMode) error {
	if len(listeners) == 0 {
		return nil
	}
	if rendersPassthroughListeners(mode) {
		return nil
	}
	return fmt.Errorf("tlsPassthroughListeners: unsupported with certMode %q; edge terminates TLS at the class provider and renders no TLS listener at all", mode)
}

// rendersPassthroughListeners reports whether a certificate mode renders
// the listeners a tlsPassthroughListeners entry can sit beside.
//
// Stated as the set that can rather than the set that cannot, so a mode
// added to the CertMode enum is refused until someone rules on it. The
// empty value is http01: the field is optional and an object written
// before certMode existed carries none, and the render path reads that
// same absence as http01.
func rendersPassthroughListeners(mode gatewayv1alpha1.CertMode) bool {
	switch mode {
	case gatewayv1alpha1.CertModeHTTP01, gatewayv1alpha1.CertModeDNS01, gatewayv1alpha1.CertModeExistingSecret, "":
		return true
	}
	return false
}

// passthroughListener is one listener the spec renders on its own,
// before a single route is collected: "<svc>.<apex>" for each
// TLSPassthroughServices entry and the declared Hostname of each
// TLSPassthroughListeners entry. Both come from the spec with no route
// involved, so the set is known before any claim is collected.
//
// A hostname one of these answers is reserved: none of them may also
// get an HTTPS-terminate listener, and the reason differs by field
// only in which layer refuses.
//
// A TLSPassthroughServices entry shares port 443 with the terminate
// listeners. A wildcard terminate listener beside it is served: the
// operator image this repo ships accepts an HTTPS and a TLS-passthrough
// listener on one port when the passthrough hostname is strictly
// narrower (packages/system/cilium/images/cilium-operator/patches), and
// Envoy selects the exact server name before the wildcard. A terminate
// listener for the entry's own hostname is not narrower but identical.
// Envoy cannot hold two filter chains with one match, so Cilium marks
// both Conflicted and neither serves.
//
// A TLSPassthroughListeners entry sits on its own port, where Gateway
// API would serve it beside a terminate listener for the same name on
// 443. The reservation holds there as a policy: a name a passthrough
// listener serves stays with it, so an app cannot take a platform name
// on 443. It is read off the spec alone, not off the routes on
// the entry, so a route's status does not follow how one
// implementation builds its filter chains.
//
// The cost is that an HTTPRoute claiming a hostname declared here gets
// no listener. Nothing hostile is needed to reach that:
// tlsPassthroughServices is a chart value shipped defaulted to api,
// vm-exportproxy and cdi-uploadproxy, so a tenant app named after one of
// them collides with a platform default.
// updateRouteStatuses reports it on the route as Accepted=False with
// NoMatchingListenerHostname naming the passthrough hostname that
// answers the claim, unless the route also claims a name outside the
// reservation, which is served.
//
// The caller matches a claimed hostname against these by overlap
// rather than by equality, because a "*.db.<apex>" entry answers
// "pg.db.<apex>" exactly as an explicit entry would.
type passthroughListener struct {
	// section is the rendered Gateway listener name, which is also the
	// sectionName a route pins itself to.
	section string
	// hostname is the SNI the listener answers.
	hostname string
	// port is the Gateway port the listener is published on: 443 for a
	// TLSPassthroughServices entry, the declared native port otherwise.
	// A route may pin itself to a listener by port as well as by name,
	// so the eligibility check needs it.
	port int32
	// tenantOnly reports whether the listener admits the publishing
	// tenant's namespace alone. The native-port listeners do; the
	// port-443 ones select on the gateway label, which every attached
	// namespace carries.
	tenantOnly bool
}

// passthroughListeners enumerates them: one per rendered
// TLSPassthroughServices entry on port 443, then one per
// TLSPassthroughListeners entry on its native port, in the order
// renderGateway emits them.
//
// Rendered, not declared: the port-443 entries are the ones the mode
// actually turns into listeners, which is none under edge. Reading the
// spec field instead would name a tls-<svc> hostname on a Gateway that
// carries no listener answering it, withdrawing the hostname from the
// terminate listener that would have.
//
// One walk of the two spec fields rather than one per question. The
// reconciler needs the reserved hostnames, the section a route attaches
// by, and the attach set, and deriving each by its own walk is how a
// third passthrough source gets added to one and missed by the others,
// with nothing to catch the divergence.
func passthroughListeners(tgw *gatewayv1alpha1.TenantGateway) []passthroughListener {
	services := renderedPassthroughServices(tgw)
	out := make([]passthroughListener, 0, len(services)+len(tgw.Spec.TLSPassthroughListeners))
	for _, svc := range services {
		out = append(out, passthroughListener{
			section:  passthroughListenerPrefix + svc,
			hostname: svc + "." + tgw.Spec.Apex,
			port:     443,
		})
	}
	for _, pl := range tgw.Spec.TLSPassthroughListeners {
		out = append(out, passthroughListener{
			section:    passthroughListenerPrefix + pl.Name,
			hostname:   pl.Hostname,
			port:       pl.Port,
			tenantOnly: true,
		})
	}
	return out
}

// validateTLSPassthroughListeners enforces the cross-field invariants on
// spec.tlsPassthroughListeners that the CRD schema cannot express on its
// own: DNS-1123 label names unique across the list AND not colliding
// with a name that spec.tlsPassthroughServices already renders as a
// tls-<svc> listener; ports in 1..65535, unique across the list, and
// never one of the reserved Gateway ports (80/443); and hostnames that
// are a syntactically valid exact RFC 1123 domain or left-most-label
// wildcard AND fall within the tenant apex. It returns a descriptive
// error on the first violation so the reconcile fails loudly — markFailed
// surfaces it on the TenantGateway status — rather than emitting a
// Gateway with a duplicate, clashing, or out-of-apex listener that the
// Gateway API (or the cozystack-gateway-hostname-policy VAP) would then
// reject wholesale, taking every other listener (including every app's
// HTTP/HTTPS listener) down with it.
//
// passthroughServices is tgw.Spec.TLSPassthroughServices: the port-443
// passthrough list whose rendered tls-<svc> names share the listener
// namespace with this list. Both loops use passthroughListenerPrefix, so
// a raw name == svc comparison is exactly a rendered-name collision.
// apex is tgw.Spec.Apex, the hostname suffix every listener on the tenant
// Gateway must fall under.
func validateTLSPassthroughListeners(listeners []gatewayv1alpha1.TLSPassthroughListener, passthroughServices []string, apex string) error {
	serviceNames := make(map[string]struct{}, len(passthroughServices))
	for _, svc := range passthroughServices {
		// A repeated entry renders the same tls-<svc> listener name
		// twice, and Gateway API rejects the object for duplicate
		// listener names — the same wholesale failure this function
		// exists to convert into a status error. The schema does not
		// catch it: the field is a plain array, not a set.
		if _, dup := serviceNames[svc]; dup {
			return fmt.Errorf("tlsPassthroughServices: duplicate entry %q; it would render the %s%s Gateway listener twice", svc, passthroughListenerPrefix, svc)
		}
		serviceNames[svc] = struct{}{}
	}
	// Judged only once an entry exists to be judged by it, and named
	// for the value that is wrong. A hostname has to be a lowercase DNS
	// name and has to fall within the apex, so an apex that is not
	// itself one leaves every entry unsatisfiable, and the containment
	// error names the hostname, which is not the value the tenant can
	// change: the apex reaches this CR verbatim from a namespace label
	// that may carry upper case. On a cluster whose CRD carries the
	// containment CEL rule that error is admission's, since the rule
	// compares bytes as well and refuses the write, failing the gateway
	// HelmRelease. This check is reached where the CRD lags the
	// controller, and there it costs the one Gateway and names the
	// apex. Guarded on the count so a tenant that never declares a
	// listener is unaffected: the entries above are validated in this
	// same function.
	if len(listeners) > 0 {
		if errs := validation.IsDNS1123Subdomain(apex); len(errs) > 0 {
			return fmt.Errorf("tlsPassthroughListeners: tenant apex %q is not a lowercase DNS name (%s), so no listener hostname can sit within it", apex, strings.Join(errs, "; "))
		}
	}

	seenNames := make(map[string]struct{}, len(listeners))
	seenPorts := make(map[int32]struct{}, len(listeners))
	// Seeded with the hostnames the port-443 service listeners already
	// occupy (<svc>.<apex>, matching renderGateway) so the check below
	// spans both lists: a listener entry can collide with a service
	// hostname while their names differ, which the name checks miss.
	// source names the claimant the way the user wrote it, not the way
	// it renders: an error that says tls-api sends the reader looking
	// through the Gateway for a name they never typed, while the entry
	// they have to edit sits in the TenantGateway spec.
	type claimedHostname struct{ hostname, source string }
	seenHostnames := make([]claimedHostname, 0, len(listeners)+len(passthroughServices))
	for _, svc := range passthroughServices {
		// Checked here as well as by the field's pattern, and by the
		// same rule: an entry becomes a sectionName, so the bound is
		// Gateway API's SectionName rather than a single DNS label.
		// Without this the two layers disagree about this field and the
		// parity test cannot see it, since a malformed entry reaching
		// the renderer produces a listener name the apiserver refuses
		// and takes the whole Gateway with it.
		if errs := validation.IsDNS1123Subdomain(svc); len(errs) > 0 {
			return fmt.Errorf("tlsPassthroughServices: invalid entry %q: %s", svc, strings.Join(errs, "; "))
		}
		// Checked on the composed values rather than on the entry,
		// because neither component's own bound constrains the sum: an
		// entry inside SectionName's 253 still overflows it once the
		// tls- prefix is added, and an entry inside its own bound still
		// overflows the hostname once the apex is appended. Both
		// overflows render an object the apiserver refuses whole, so
		// the Gateway loses every listener rather than this one.
		if n := passthroughListenerPrefix + svc; len(n) > maxGatewayNameLength {
			return fmt.Errorf("tlsPassthroughServices: entry %q renders listener name %q, %d characters over the %d Gateway API allows", svc, n, len(n)-maxGatewayNameLength, maxGatewayNameLength)
		}
		if h := svc + "." + apex; len(h) > maxGatewayNameLength {
			return fmt.Errorf("tlsPassthroughServices: entry %q renders hostname %q, %d characters over the %d Gateway API allows", svc, h, len(h)-maxGatewayNameLength, maxGatewayNameLength)
		}
		seenHostnames = append(seenHostnames, claimedHostname{svc + "." + apex, fmt.Sprintf("tlsPassthroughServices entry %q", svc)})
	}
	for _, l := range listeners {
		if errs := validation.IsDNS1123Label(l.Name); len(errs) > 0 {
			return fmt.Errorf("tlsPassthroughListeners: invalid name %q: %s", l.Name, strings.Join(errs, "; "))
		}
		if _, dup := seenNames[l.Name]; dup {
			return fmt.Errorf("tlsPassthroughListeners: duplicate name %q", l.Name)
		}
		if _, clash := serviceNames[l.Name]; clash {
			return fmt.Errorf("tlsPassthroughListeners: name %q collides with tlsPassthroughServices entry %q; both render a %s%s Gateway listener", l.Name, l.Name, passthroughListenerPrefix, l.Name)
		}
		seenNames[l.Name] = struct{}{}

		if l.Port < 1 || l.Port > 65535 {
			return fmt.Errorf("tlsPassthroughListeners: listener %q port %d out of range 1..65535", l.Name, l.Port)
		}
		if isReservedGatewayPort(l.Port) {
			return fmt.Errorf("tlsPassthroughListeners: listener %q port %d is reserved for the Gateway's http (80) and terminate (443) listeners; use the engine's native port", l.Name, l.Port)
		}
		// One listener per port is a phase-1 narrowing, not a Gateway
		// API requirement: TLS listeners are distinct by the (port,
		// protocol, hostname) triple, so several passthrough listeners
		// could share a port and be selected by SNI — the port-443
		// tls-<svc> listeners above already do exactly that. It is
		// narrowed here because the field's purpose is the engine's
		// native port, where a second listener means two engines
		// answering on one port and the SNI deciding which, and
		// nothing downstream (routing, certificates) exists yet to
		// make that configuration testable. Lifting it means removing
		// this check and the matching CEL rule in the CRD, which is a
		// schema change with no field or type change, so the shape stays
		// available once the later phases land.
		if _, dup := seenPorts[l.Port]; dup {
			return fmt.Errorf("tlsPassthroughListeners: duplicate port %d (listener %q)", l.Port, l.Name)
		}
		seenPorts[l.Port] = struct{}{}

		if errs := validatePassthroughHostname(l.Hostname); len(errs) > 0 {
			return fmt.Errorf("tlsPassthroughListeners: listener %q invalid hostname %q: %s", l.Name, l.Hostname, strings.Join(errs, "; "))
		}
		if !hostnameWithinApex(l.Hostname, apex) {
			return fmt.Errorf("tlsPassthroughListeners: listener %q hostname %q is outside the tenant apex %q; it must equal the apex or be a subdomain of it (the cozystack-gateway-hostname-policy VAP rejects out-of-apex listener hostnames, failing the whole Gateway)", l.Name, l.Hostname, apex)
		}

		// Two listeners sharing a hostname on different ports are
		// distinct to Gateway API — listeners are keyed by (port,
		// protocol, hostname) — and the object is accepted. Cilium
		// before 1.19.6 routed passthrough by SNI without
		// distinguishing the port (cilium#42898), so only one of them
		// worked, a raw stream forwarded to the wrong backend with
		// Accepted and Programmed both true. From 1.19.6 (cilium#44889,
		// backported by cilium#46826) a Gateway with two routed
		// passthrough ports gets an Envoy listener per port
		// (NeedsPerPortTLSPassthroughListeners in
		// operator/pkg/model/model.go), so the shipped 1.20.2 no longer
		// needs this refusal; lifting it is tracked in cozystack/cozystack#4765.
		//
		// Checked after the apex test on purpose: an out-of-apex
		// hostname that also happens to overlap should report the apex
		// violation, which names the actual mistake.
		for _, claimed := range seenHostnames {
			if !hostnamesOverlap(l.Hostname, claimed.hostname) {
				continue
			}
			return fmt.Errorf("tlsPassthroughListeners: listener %q hostname %q overlaps %s hostname %q; two passthrough listeners may not match the same ClientHello SNI, even on different ports", l.Name, l.Hostname, claimed.source, claimed.hostname)
		}
		seenHostnames = append(seenHostnames, claimedHostname{l.Hostname, fmt.Sprintf("listener %q", l.Name)})
	}
	return nil
}

// hostnamesOverlap reports whether two listener hostnames can match the
// same ClientHello SNI. Exact-string equality is not enough: a wildcard
// matches any number of labels to its left, per Gateway API's Hostname
// contract, so "*.foo.example.com" covers both "api.foo.example.com"
// and "a.b.foo.example.com" — and covers "*.db.foo.example.com" too.
// A wildcard does NOT match the bare suffix itself ("*.foo.example.com"
// does not match "foo.example.com"), which is why the exact leg tests
// for the leading dot.
//
// This matters because the caller rejects overlapping hostnames. An exact-match
// check would let a single "*.<apex>" entry silently shadow the
// tls-<svc> listeners the chart ships by default (api, vm-exportproxy,
// cdi-uploadproxy all render <svc>.<apex>), which is the exact failure
// the check exists to prevent, reachable from stock values.
func hostnamesOverlap(a, b string) bool {
	if a == b {
		return true
	}
	return hostnameCovers(a, b) || hostnameCovers(b, a)
}

// isWildcardHostname reports whether h is a left-most-label wildcard,
// the one shape of wildcard the Gateway API hostname rule admits.
func isWildcardHostname(h string) bool {
	return strings.HasPrefix(h, "*.")
}

// hostnameCovers reports whether wildcard hostname w matches hostname x.
// Returns false when w is not a wildcard; the equality case is handled
// by the caller.
func hostnameCovers(w, x string) bool {
	suffix, ok := strings.CutPrefix(w, "*.")
	if !ok {
		return false
	}
	// One suffix test answers x whether or not x is itself a wildcard:
	// "*.<inner>" ends with ".<suffix>" exactly when <inner> equals or
	// sits under <suffix>, the "*." prefix being inert to the test. A
	// separate wildcard branch computed the same answer twice.
	return strings.HasSuffix(x, "."+suffix)
}

// validatePassthroughHostname accepts an exact RFC 1123 hostname or a
// left-most-label wildcard ("*.example.com"), matching the shape the
// Gateway API allows for a listener hostname.
func validatePassthroughHostname(hostname string) []string {
	if strings.HasPrefix(hostname, "*.") {
		return validation.IsWildcardDNS1123Subdomain(hostname)
	}
	return validation.IsDNS1123Subdomain(hostname)
}

// hostnameWithinApex reports whether an exact or wildcard listener
// hostname falls within the tenant apex: it must equal the apex or be a
// subdomain of it. This mirrors the cozystack-gateway-hostname-policy
// ValidatingAdmissionPolicy (packages/system/cozystack-basics), whose
// CEL allows a listener hostname iff it equals the namespace host label
// or ends with "." + that label, with both operands lowercased first and
// with an absent or empty label allowing everything. Neither leg is
// modelled here: this comparison is byte-exact, and an apex no listener
// hostname can sit within is refused by validateTLSPassthroughListeners
// before anything reaches this test. A wildcard such as "*.db.<apex>"
// satisfies the suffix test and is accepted, exactly as the VAP accepts
// it. Rejecting an out-of-apex hostname here converts a wholesale Gateway
// rejection (the VAP denies the whole object on the first reconcile,
// taking every listener down) into a clear per-field error on the
// TenantGateway status. The leading "." in the suffix prevents a
// sibling-domain false match ("evilfoo.example.com" is not under
// "foo.example.com").
//
// It mirrors the VAP's shape, not its input: the VAP reads the
// namespace's namespace.cozystack.io/host label, this reads
// tgw.Spec.Apex. They are expected to be the same value — the tenant
// chart writes both from the same computed host, and layers 4 and 5 of
// the security model (packages/extra/gateway/README.md) restrict who
// may change either — but nothing in this function enforces it. If they
// ever diverge, this pre-check passes and the VAP still denies the
// whole Gateway, which is the outcome the pre-check exists to convert
// into a clean per-field status error.
func hostnameWithinApex(hostname, apex string) bool {
	return hostname == apex || strings.HasSuffix(hostname, "."+apex)
}

// perListenerName produces the Gateway listener name for a per-app
// HTTPS listener: "https-<first-label>-<8-hex>". The hex suffix is a
// 32-bit prefix of sha256(hostname), which makes collision between
// two distinct hostnames a 1-in-2^32 event — well below any
// realistic chart load. The first-label prefix is kept for
// human readability when reading Gateway.spec.listeners.
//
// Do not truncate. Listener.name is a SectionName, capped at 253, not at
// the 63 of a DNS label: gateway-api v1.4.1 declares MaxLength=253 on the
// type, and the CRD bundle this repo ships carries maxLength: 253 on
// spec.listeners[].name. The longest name the builders here produce is a
// 12-character prefix plus a DNS label (≤63) plus a dash and 8 hex, so
// ≤84 — already inside the cap. Truncating would shorten names that are
// valid today, and renaming a listener on a live Gateway is a delete plus
// a create.
func perListenerName(hostname string) string {
	return "https-" + hostnameFirstLabel(hostname) + "-" + hostnameSuffix(hostname)
}

// childListenerName produces the Gateway listener name for the
// per-child-apex wildcard listener rendered in DNS-01 mode. Same
// shape as perListenerName but with a "child-" infix so the
// listener role is readable at a glance in Gateway.spec.listeners
// and so a child apex can never collide with a per-app HTTPS
// listener whose first-label happens to be "alice".
func childListenerName(childApex string) gatewayv1.SectionName {
	return gatewayv1.SectionName("https-child-" + hostnameFirstLabel(childApex) + "-" + hostnameSuffix(childApex))
}

// edgeChildListenerName is childListenerName's counterpart for the
// plain-HTTP per-child-apex listener rendered in edge mode.
func edgeChildListenerName(childApex string) gatewayv1.SectionName {
	return gatewayv1.SectionName("edge-child-" + hostnameFirstLabel(childApex) + "-" + hostnameSuffix(childApex))
}

// acmeChildListenerName is childListenerName's counterpart for the
// per-child-apex listener of the ACME ListenerSet.
func acmeChildListenerName(childApex string) gatewayv1.SectionName {
	return gatewayv1.SectionName("acme-child-" + hostnameFirstLabel(childApex) + "-" + hostnameSuffix(childApex))
}

// perListenerCertName produces the cert-manager Certificate name for
// a per-listener cert: "<tgw>-<first-label>-<8-hex>-tls".
func perListenerCertName(tgw *gatewayv1alpha1.TenantGateway, hostname string) string {
	return tgw.Name + "-" + hostnameFirstLabel(hostname) + "-" + hostnameSuffix(hostname) + "-tls"
}

// renderIssuer builds the per-tenant ACME Issuer. The solver block
// is selected by certMode: HTTP-01 with a gatewayHTTPRoute solver
// pointing back at the tenant's own Gateway/http listener and at the
// ACME ListenerSet that answers the names under the apex, or DNS-01
// with the operator-supplied provider config. The ACME server URL is
// selected by spec.issuerName.
func (r *Reconciler) renderIssuer(tgw *gatewayv1alpha1.TenantGateway) (*cmv1.Issuer, error) {
	solver, err := buildSolver(tgw)
	if err != nil {
		return nil, err
	}
	if solvesHTTP01(tgw) {
		// Port 80 sends every name under the apex to the ACME
		// ListenerSet, and the bare apex to the http listener.
		refs := &solver.HTTP01.GatewayHTTPRoute.ParentRefs
		*refs = append(*refs, acmeListenerSetParentRef(tgw))
	}
	config, err := acmeIssuerConfig(tgw, tgw.Name+"-acme-account", solver)
	if err != nil {
		return nil, err
	}

	issuer := &cmv1.Issuer{
		ObjectMeta: metav1.ObjectMeta{
			Name:      gatewayIssuerName(tgw),
			Namespace: tgw.Namespace,
			Labels: map[string]string{
				cozystackManagedByLabel: cozystackManagedByValue,
			},
		},
		Spec: cmv1.IssuerSpec{IssuerConfig: config},
	}
	if err := controllerutil.SetControllerReference(tgw, issuer, r.Scheme); err != nil {
		return nil, err
	}
	return issuer, nil
}

// acmeIssuerConfig is the ACME configuration the per-tenant Issuer and
// its cluster-scoped twin share, differing in the Secret the account
// key is kept in and in where the solver publishes the challenge.
func acmeIssuerConfig(tgw *gatewayv1alpha1.TenantGateway, accountSecret string, solver *cmacmev1.ACMEChallengeSolver) (cmv1.IssuerConfig, error) {
	server, err := acmeServerForIssuer(tgw.Spec.IssuerName)
	if err != nil {
		return cmv1.IssuerConfig{}, err
	}
	return cmv1.IssuerConfig{
		ACME: &cmacmev1.ACMEIssuer{
			Server: server,
			PrivateKey: cmmetav1.SecretKeySelector{
				LocalObjectReference: cmmetav1.LocalObjectReference{
					Name: accountSecret,
				},
			},
			Solvers: []cmacmev1.ACMEChallengeSolver{*solver},
		},
	}, nil
}

// clusterIssuerName returns the name of the ClusterIssuer published for
// the tenant Gateway in namespace. It is derived from the namespace
// alone because that is all an application chart knows about the
// Gateway it publishes on; cozy-lib.gateway.certificate builds the same
// name, so the two have to agree.
func clusterIssuerName(namespace string) string {
	return "tenant-gateway-" + namespace
}

// renderClusterIssuer builds the cluster-scoped twin of renderIssuer.
// An application that publishes through a ListenerSet keeps the
// Certificate in its own namespace, where the namespaced Issuer cannot
// be referenced.
//
// The account key Secret of a ClusterIssuer lives in cert-manager's
// cluster resource namespace, shared by every tenant, so its name
// carries the tenant namespace where the Issuer's does not have to.
//
// cert-manager creates the solver route in the Certificate's namespace,
// which the Gateway's port-80 listener does not admit. The solver names
// the ACME ListenerSet instead; see renderACMEListenerSet.
//
// No owner reference: a cluster-scoped object cannot be owned by a
// namespaced one, and the garbage collector deletes a dependent that
// claims it is. The labels name the TenantGateway instead; see
// clusterIssuerBelongsTo.
func renderClusterIssuer(tgw *gatewayv1alpha1.TenantGateway) (*cmv1.ClusterIssuer, error) {
	name := clusterIssuerName(tgw.Namespace)
	config, err := acmeIssuerConfig(tgw, name+"-acme-account", http01Solver(acmeListenerSetParentRef(tgw)))
	if err != nil {
		return nil, err
	}
	return &cmv1.ClusterIssuer{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
			Labels: map[string]string{
				cozystackManagedByLabel:   cozystackManagedByValue,
				cozystackGatewayKey:       tgw.Namespace,
				cozystackTenantGatewayKey: tgw.Name,
			},
		},
		Spec: cmv1.IssuerSpec{IssuerConfig: config},
	}, nil
}

// renderACMEListenerSet builds the port-80 listeners that HTTP-01
// challenges for Certificates outside the Gateway's own namespace are
// answered on.
//
// They are not a wider allowedRoutes on the Gateway's http listener
// because an app route that names the Gateway without a sectionName
// attaches to every listener that admits its namespace, and would then
// serve plaintext on port 80. A route attaches to a ListenerSet only by
// naming it as its parent, so the same namespaces are admitted here and
// the routes parented to the Gateway stay where they were.
//
// A child apex outside this Gateway's own gets no listener.
// cozystack-listenerset-hostname-policy refuses a set carrying one
// whole, which would take the challenges of every other name with it.
func (r *Reconciler) renderACMEListenerSet(tgw *gatewayv1alpha1.TenantGateway, childApexes []string) (*gatewayv1.ListenerSet, error) {
	allowedRoutes := buildAllowedRoutes(tgw)
	allowedRoutes.Kinds = []gatewayv1.RouteGroupKind{{
		Group: ptrGroup(gatewayv1.GroupName),
		Kind:  "HTTPRoute",
	}}
	listener := func(name gatewayv1.SectionName, apex string) gatewayv1.ListenerEntry {
		hostname := gatewayv1.Hostname("*." + apex)
		return gatewayv1.ListenerEntry{
			Name:          name,
			Hostname:      &hostname,
			Port:          httpListenerPort,
			Protocol:      gatewayv1.HTTPProtocolType,
			AllowedRoutes: allowedRoutes.DeepCopy(),
		}
	}

	listeners := []gatewayv1.ListenerEntry{listener("acme", tgw.Spec.Apex)}
	for _, apex := range childApexes {
		// The wildcard of the Gateway's apex spans any number of labels,
		// so a child past the cap is still answered by the first
		// listener. Rendering it would have the whole set refused.
		if len(listeners) == maxListenerSetListeners {
			break
		}
		if hostnameWithinApex(apex, tgw.Spec.Apex) {
			listeners = append(listeners, listener(acmeChildListenerName(apex), apex))
		}
	}

	set := &gatewayv1.ListenerSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      acmeListenerSetName(tgw),
			Namespace: tgw.Namespace,
			Labels: map[string]string{
				cozystackManagedByLabel:   cozystackManagedByValue,
				cozystackTenantGatewayKey: tgw.Name,
			},
		},
		Spec: gatewayv1.ListenerSetSpec{
			ParentRef: gatewayv1.ParentGatewayReference{
				Group: ptrGroup(gatewayv1.GroupName),
				Kind:  ptrKind("Gateway"),
				Name:  gatewayv1.ObjectName(tgw.Name),
			},
			Listeners: listeners,
		},
	}
	if err := controllerutil.SetControllerReference(tgw, set, r.Scheme); err != nil {
		return nil, err
	}
	return set, nil
}

// acmeListenerSetParentRef names the ACME ListenerSet from any namespace.
func acmeListenerSetParentRef(tgw *gatewayv1alpha1.TenantGateway) gatewayv1.ParentReference {
	ns := gatewayv1.Namespace(tgw.Namespace)
	return gatewayv1.ParentReference{
		Group:     ptrGroup(gatewayv1.GroupName),
		Kind:      ptrKind("ListenerSet"),
		Name:      gatewayv1.ObjectName(acmeListenerSetName(tgw)),
		Namespace: &ns,
	}
}

// http01Solver publishes the challenge route on parent.
func http01Solver(parent gatewayv1.ParentReference) *cmacmev1.ACMEChallengeSolver {
	return &cmacmev1.ACMEChallengeSolver{
		HTTP01: &cmacmev1.ACMEChallengeSolverHTTP01{
			GatewayHTTPRoute: &cmacmev1.ACMEChallengeSolverHTTP01GatewayHTTPRoute{
				ParentRefs: []gatewayv1.ParentReference{parent},
			},
		},
	}
}

func buildSolver(tgw *gatewayv1alpha1.TenantGateway) (*cmacmev1.ACMEChallengeSolver, error) {
	switch tgw.Spec.CertMode {
	case gatewayv1alpha1.CertModeHTTP01, "":
		// HTTP-01 with gatewayHTTPRoute solver pointing at the tenant's
		// own Gateway. cert-manager publishes a transient HTTPRoute
		// attached to sectionName=http on this Gateway; the local Cilium
		// data plane forwards the ACME challenge HTTP request.
		section := gatewayv1.SectionName("http")
		ns := gatewayv1.Namespace(tgw.Namespace)
		return http01Solver(gatewayv1.ParentReference{
			Group:       ptrGroup(gatewayv1.GroupName),
			Kind:        ptrKind("Gateway"),
			Name:        gatewayv1.ObjectName(tgw.Name),
			Namespace:   &ns,
			SectionName: &section,
		}), nil

	case gatewayv1alpha1.CertModeDNS01:
		if tgw.Spec.DNS01 == nil {
			return nil, fmt.Errorf("certMode=dns01 requires spec.dns01 to be set")
		}
		switch tgw.Spec.DNS01.Provider {
		case "cloudflare":
			if tgw.Spec.DNS01.Cloudflare == nil {
				return nil, fmt.Errorf("dns01.provider=cloudflare requires dns01.cloudflare to be set")
			}
			return &cmacmev1.ACMEChallengeSolver{
				DNS01: &cmacmev1.ACMEChallengeSolverDNS01{
					Cloudflare: &cmacmev1.ACMEIssuerDNS01ProviderCloudflare{
						APIToken: &cmmetav1.SecretKeySelector{
							LocalObjectReference: cmmetav1.LocalObjectReference{
								Name: tgw.Spec.DNS01.Cloudflare.APITokenSecretRef.Name,
							},
							Key: tgw.Spec.DNS01.Cloudflare.APITokenSecretRef.Key,
						},
					},
				},
			}, nil
		case "route53":
			if tgw.Spec.DNS01.Route53 == nil {
				return nil, fmt.Errorf("dns01.provider=route53 requires dns01.route53 to be set")
			}
			cfg := tgw.Spec.DNS01.Route53
			r53 := &cmacmev1.ACMEIssuerDNS01ProviderRoute53{
				Region:      cfg.Region,
				AccessKeyID: cfg.AccessKeyID,
			}
			if cfg.SecretAccessKeySecretRef != nil {
				r53.SecretAccessKey = cmmetav1.SecretKeySelector{
					LocalObjectReference: cmmetav1.LocalObjectReference{Name: cfg.SecretAccessKeySecretRef.Name},
					Key:                  cfg.SecretAccessKeySecretRef.Key,
				}
			}
			return &cmacmev1.ACMEChallengeSolver{
				DNS01: &cmacmev1.ACMEChallengeSolverDNS01{Route53: r53},
			}, nil
		case "digitalocean":
			if tgw.Spec.DNS01.DigitalOcean == nil {
				return nil, fmt.Errorf("dns01.provider=digitalocean requires dns01.digitalocean to be set")
			}
			return &cmacmev1.ACMEChallengeSolver{
				DNS01: &cmacmev1.ACMEChallengeSolverDNS01{
					DigitalOcean: &cmacmev1.ACMEIssuerDNS01ProviderDigitalOcean{
						Token: cmmetav1.SecretKeySelector{
							LocalObjectReference: cmmetav1.LocalObjectReference{Name: tgw.Spec.DNS01.DigitalOcean.TokenSecretRef.Name},
							Key:                  tgw.Spec.DNS01.DigitalOcean.TokenSecretRef.Key,
						},
					},
				},
			}, nil
		case "rfc2136":
			if tgw.Spec.DNS01.RFC2136 == nil {
				return nil, fmt.Errorf("dns01.provider=rfc2136 requires dns01.rfc2136 to be set")
			}
			cfg := tgw.Spec.DNS01.RFC2136
			alg := cfg.TSIGAlgorithm
			if alg == "" {
				alg = "HMACSHA256"
			}
			return &cmacmev1.ACMEChallengeSolver{
				DNS01: &cmacmev1.ACMEChallengeSolverDNS01{
					RFC2136: &cmacmev1.ACMEIssuerDNS01ProviderRFC2136{
						Nameserver:    cfg.Nameserver,
						TSIGKeyName:   cfg.TSIGKeyName,
						TSIGAlgorithm: alg,
						TSIGSecret: cmmetav1.SecretKeySelector{
							LocalObjectReference: cmmetav1.LocalObjectReference{Name: cfg.TSIGSecretSecretRef.Name},
							Key:                  cfg.TSIGSecretSecretRef.Key,
						},
					},
				},
			}, nil
		default:
			return nil, fmt.Errorf("unsupported dns01.provider=%q (supported: cloudflare, route53, digitalocean, rfc2136)", tgw.Spec.DNS01.Provider)
		}

	case gatewayv1alpha1.CertModeExistingSecret, gatewayv1alpha1.CertModeEdge:
		// Neither mode mints an Issuer, so reconcileIssuer never calls
		// buildSolver for them. Guard defensively so a future caller
		// gets a clear contract error instead of silently falling
		// through to the unknown-certMode default below.
		return nil, fmt.Errorf("certMode=%s does not use an ACME solver", tgw.Spec.CertMode)

	default:
		return nil, fmt.Errorf("unknown certMode=%q", tgw.Spec.CertMode)
	}
}

// renderWildcardCertificate builds the cert-manager Certificate that
// covers <apex> and *.<apex>, plus per-child-apex SANs for every
// tenant inheriting through this Gateway, leaving out any apex that
// another apex's wildcard already covers. Only used in DNS-01 mode;
// the listeners rendered by renderGateway reference its secretName.
//
// childApexes is the deduplicated, sorted list of apex hostnames
// inherited by child tenants whose namespace carries
// namespace.cozystack.io/gateway = tgw.Namespace. Caller collects
// them via collectInheritingChildApexes. Without these SANs the
// parent's single-level wildcard (*.<apex>) cannot match a child
// route's hostname (harbor.alice.example.com is two labels deeper
// than the wildcard accepts).
func (r *Reconciler) renderWildcardCertificate(tgw *gatewayv1alpha1.TenantGateway, childApexes []string) (*cmv1.Certificate, error) {
	apexes := append([]string{tgw.Spec.Apex}, childApexes...)
	// A child can use a custom domain whose wildcard covers the gateway apex.
	wildcards := make(map[string]struct{}, len(apexes))
	for _, apex := range apexes {
		if apex != "" {
			wildcards["*."+apex] = struct{}{}
		}
	}
	var dnsNames []string
	seen := make(map[string]bool, len(apexes))
	for _, apex := range apexes {
		if apex == "" || seen[apex] {
			continue
		}
		seen[apex] = true
		// Let's Encrypt refuses the whole order when it lists a name
		// that a wildcard in the same order already covers.
		if !coveredByWildcard(wildcards, apex) {
			dnsNames = append(dnsNames, apex)
		}
		dnsNames = append(dnsNames, "*."+apex)
	}
	cert := &cmv1.Certificate{
		ObjectMeta: metav1.ObjectMeta{
			Name:      gatewayCertificateName(tgw),
			Namespace: tgw.Namespace,
			Labels: map[string]string{
				cozystackManagedByLabel: cozystackManagedByValue,
			},
		},
		Spec: cmv1.CertificateSpec{
			SecretName: gatewayCertificateName(tgw),
			IssuerRef: cmmetav1.IssuerReference{
				Kind: "Issuer",
				Name: gatewayIssuerName(tgw),
			},
			DNSNames: dnsNames,
		},
	}
	if err := controllerutil.SetControllerReference(tgw, cert, r.Scheme); err != nil {
		return nil, err
	}
	return cert, nil
}

// coveredByWildcard mirrors Boulder's wildcardOverlap check. Unlike
// hostnameCovers, a certificate wildcard spans exactly one label.
func coveredByWildcard(wildcards map[string]struct{}, host string) bool {
	_, parent, ok := strings.Cut(host, ".")
	if !ok {
		return false
	}
	_, covered := wildcards["*."+parent]
	return covered
}

func ptrGroup(g string) *gatewayv1.Group {
	gg := gatewayv1.Group(g)
	return &gg
}

func ptrKind(k string) *gatewayv1.Kind {
	kk := gatewayv1.Kind(k)
	return &kk
}

// renderHTTPRedirect builds the HTTPRoute that catches the tenant apex
// and its subdomains on the Gateway's HTTP listener and 301-redirects
// them to HTTPS. Without this, app-owned HTTPRoutes that attach to the
// Gateway by hostname (no sectionName) silently serve plaintext on port
// 80 — the legacy nginx Ingress flow had ssl-redirect: "true" enabled by
// default; the new TenantGateway path replicates that contract here.
func (r *Reconciler) renderHTTPRedirect(tgw *gatewayv1alpha1.TenantGateway) (*gatewayv1.HTTPRoute, error) {
	// Spec.Apex carries MinLength=1, so admission normally rejects an
	// empty value before it reaches here. Check anyway: the CRD and this
	// binary are rolled out separately, and against an older CRD an empty
	// apex would render hostnames "" and "*.", both of which fail the
	// HTTPRoute schema. That surfaces as an apiserver validation error
	// naming the route rather than the field, which is a poor thing to
	// hand an operator.
	//
	// This wins the race in HTTP-01 without tlsPassthroughServices: the
	// listener set is built from route hostnames alone there, so however
	// many routes are attached, reconcileGateway never reads the apex
	// ahead of this point. DNS-01 and existingSecret render an apex
	// listener, and any tlsPassthroughServices entry builds
	// "<service>.<apex>", so in those the operator meets the equivalent
	// schema error against the Gateway first.
	if tgw.Spec.Apex == "" {
		return nil, fmt.Errorf("spec.apex is empty on TenantGateway %s/%s: the http-to-https redirect route derives its hostnames from the apex and cannot be rendered without one", tgw.Namespace, tgw.Name)
	}
	section := gatewayv1.SectionName("http")
	scheme := "https"
	statusCode := 301
	parents := []gatewayv1.ParentReference{{
		Group:       ptrGroup(gatewayv1.GroupName),
		Kind:        ptrKind("Gateway"),
		Name:        gatewayv1.ObjectName(tgw.Name),
		SectionName: &section,
	}}
	if solvesHTTP01(tgw) {
		// A request goes to the listener with the most specific hostname
		// and to no other, so every name under the apex lands on the ACME
		// ListenerSet rather than on the http listener, and has to find
		// the redirect there. The bare apex still lands on http.
		parents = append(parents, gatewayv1.ParentReference{
			Group: ptrGroup(gatewayv1.GroupName),
			Kind:  ptrKind("ListenerSet"),
			Name:  gatewayv1.ObjectName(acmeListenerSetName(tgw)),
		})
	}
	route := &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{
			Name:      httpRedirectRouteName(tgw),
			Namespace: tgw.Namespace,
			Labels: map[string]string{
				cozystackManagedByLabel:   cozystackManagedByValue,
				cozystackTenantGatewayKey: tgw.Name,
			},
		},
		Spec: gatewayv1.HTTPRouteSpec{
			// The apex and its wildcard, rather than no hostnames at
			// all. This route lives in a tenant-* namespace, where
			// cozystack-route-hostname-policy requires spec.hostnames
			// to be present, non-empty and inside the namespace apex;
			// a hostname-less route is denied at admission and takes
			// this whole reconcile down with it.
			//
			// Both entries are load-bearing. A wildcard hostname is a
			// suffix match spanning any number of labels, so
			// "*.<apex>" covers every subdomain at every depth, but it
			// does not cover the bare "<apex>", hence the plain apex
			// first.
			//
			// Naming them costs no coverage, and the other half of
			// this change is why: the port-80 listener admits routes
			// only from this namespace and cert-manager's, and the
			// tightened cozystack-route-hostname-policy requires every
			// route here to declare hostnames inside the apex. So any
			// host published from this namespace is already one of
			// these two.
			//
			// An inheriting child cannot widen that set either.
			// cozystack-gateway-hostname-policy compares every listener
			// against the host label of the Gateway's own namespace, so
			// a child apex outside it never gets its listener: the
			// Gateway write carrying it is refused at admission whole,
			// in reconcileGateway and before this route is rendered. A
			// child apex under this one passes that check, and the
			// wildcard above already covers it. The ACME ListenerSet
			// holds to the same bound; see renderACMEListenerSet.
			Hostnames: []gatewayv1.Hostname{
				gatewayv1.Hostname(tgw.Spec.Apex),
				gatewayv1.Hostname("*." + tgw.Spec.Apex),
			},
			CommonRouteSpec: gatewayv1.CommonRouteSpec{
				ParentRefs: parents,
			},
			Rules: []gatewayv1.HTTPRouteRule{
				{
					Filters: []gatewayv1.HTTPRouteFilter{
						{
							Type: gatewayv1.HTTPRouteFilterRequestRedirect,
							RequestRedirect: &gatewayv1.HTTPRequestRedirectFilter{
								Scheme:     &scheme,
								StatusCode: &statusCode,
							},
						},
					},
				},
			},
		},
	}
	if err := controllerutil.SetControllerReference(tgw, route, r.Scheme); err != nil {
		return nil, fmt.Errorf("set controller reference on redirect HTTPRoute: %w", err)
	}
	return route, nil
}

// perListenerCertLabels marks a per-listener Certificate and, through its
// secretTemplate, the Secret issued for it.
func perListenerCertLabels(tenantGateway string) map[string]string {
	return map[string]string{
		cozystackManagedByLabel:   cozystackManagedByValue,
		cozystackTenantGatewayKey: tenantGateway,
		cozystackPerListenerCert:  "true",
	}
}

// renderPerListenerCertificate builds a cert-manager Certificate for a
// single hostname (HTTP-01 mode). Each per-app listener references
// this cert via its TLS configuration. Returns an error if the
// scheme can't establish the controllerRef back to the
// TenantGateway — without it, deleting the TenantGateway leaves
// orphan Certificates behind.
func (r *Reconciler) renderPerListenerCertificate(tgw *gatewayv1alpha1.TenantGateway, hostname string) (*cmv1.Certificate, error) {
	name := perListenerCertName(tgw, hostname)
	cert := &cmv1.Certificate{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: tgw.Namespace,
			Labels:    perListenerCertLabels(tgw.Name),
		},
		Spec: cmv1.CertificateSpec{
			SecretName: name,
			SecretTemplate: &cmv1.CertificateSecretTemplate{
				Labels: perListenerCertLabels(tgw.Name),
			},
			IssuerRef: cmmetav1.IssuerReference{
				Kind: "Issuer",
				Name: gatewayIssuerName(tgw),
			},
			DNSNames: []string{hostname},
		},
	}
	if err := controllerutil.SetControllerReference(tgw, cert, r.Scheme); err != nil {
		return nil, fmt.Errorf("set controller reference on Certificate %s: %w", name, err)
	}
	return cert, nil
}
