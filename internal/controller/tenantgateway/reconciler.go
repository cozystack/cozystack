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

// Package tenantgateway hosts the controller that reconciles
// gateway.cozystack.io/v1alpha1 TenantGateway resources into the actual
// Gateway API resources (Gateway, HTTPRoute, TLSRoute) and cert-manager
// Certificate objects required to publish a tenant's apps.
//
// The chart at packages/extra/gateway renders TenantGateway CRs; this
// controller owns everything downstream so that Helm-vs-controller
// races on Gateway.spec.listeners do not happen.
package tenantgateway

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"time"

	cmv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	gatewayv1alpha1 "github.com/cozystack/cozystack/api/gateway/v1alpha1"
)

// gatewayCertificateName returns the cert-manager Certificate name for
// the tenant Gateway's wildcard cert (DNS-01 mode only). Per-listener
// certs in HTTP-01 mode are named separately (Commit 11).
func gatewayCertificateName(tgw *gatewayv1alpha1.TenantGateway) string {
	return tgw.Name + "-gateway-tls"
}

// wildcardListenerCertName returns the Secret name the wildcard, apex,
// and per-child-apex HTTPS listeners reference. In DNS-01 mode this is
// the controller-minted cert (gatewayCertificateName); in
// existingSecret mode it is the operator-supplied Secret named in
// Spec.WildcardSecretRef. Returns an error when existingSecret mode is
// missing the reference — a misconfiguration that must surface as a
// failed reconcile rather than a Gateway pointing at a nonexistent
// Secret.
func wildcardListenerCertName(tgw *gatewayv1alpha1.TenantGateway) (string, error) {
	if tgw.Spec.CertMode == gatewayv1alpha1.CertModeExistingSecret {
		if tgw.Spec.WildcardSecretRef == nil || tgw.Spec.WildcardSecretRef.Name == "" {
			return "", fmt.Errorf("certMode=existingSecret requires spec.wildcardSecretRef.name to be set")
		}
		return tgw.Spec.WildcardSecretRef.Name, nil
	}
	return gatewayCertificateName(tgw), nil
}

// servesWholeApex reports whether the mode publishes the apex and every
// subdomain off apex-wide listeners (wildcard cert or edge-terminated
// HTTP), as opposed to HTTP-01's one listener per attached hostname.
func servesWholeApex(tgw *gatewayv1alpha1.TenantGateway) bool {
	switch tgw.Spec.CertMode {
	case gatewayv1alpha1.CertModeDNS01, gatewayv1alpha1.CertModeExistingSecret, gatewayv1alpha1.CertModeEdge:
		return true
	}
	return false
}

// rendersTLSPassthrough reports whether the mode can carry
// TLS-passthrough listeners at all. Edge ends TLS at the class
// provider, so its Gateway is HTTP-only and neither a passthrough
// listener nor a TLSRoute has anything to bind to on it.
func rendersTLSPassthrough(tgw *gatewayv1alpha1.TenantGateway) bool {
	return tgw.Spec.CertMode != gatewayv1alpha1.CertModeEdge
}

// renderedPassthroughServices returns the tlsPassthroughServices
// entries this mode actually turns into tls-<svc> listeners, which is
// none under edge: TLS ends at the class provider, so the Gateway is
// HTTP-only and carries no passthrough listener to name.
//
// Read by the renderer and by the cross-field checks alike, so a check
// cannot refuse a spec over a listener the renderer was never going to
// emit, and say the entry renders one twice while saying so.
func renderedPassthroughServices(tgw *gatewayv1alpha1.TenantGateway) []string {
	if !rendersTLSPassthrough(tgw) {
		return nil
	}
	return tgw.Spec.TLSPassthroughServices
}

func gatewayClassName(tgw *gatewayv1alpha1.TenantGateway) string {
	if tgw.Spec.GatewayClassName == "" {
		return "cilium"
	}
	return tgw.Spec.GatewayClassName
}

// gatewayIssuerName returns the per-tenant ACME Issuer name. The
// Issuer lives in the same namespace as the TenantGateway and is
// referenced by every Certificate this controller renders.
func gatewayIssuerName(tgw *gatewayv1alpha1.TenantGateway) string {
	return tgw.Name + "-gateway"
}

const (
	letsencryptProdServer  = "https://acme-v02.api.letsencrypt.org/directory"
	letsencryptStageServer = "https://acme-staging-v02.api.letsencrypt.org/directory"
)

// +kubebuilder:rbac:groups=gateway.cozystack.io,resources=tenantgateways,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=gateway.cozystack.io,resources=tenantgateways/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=gateway.cozystack.io,resources=tenantgateways/finalizers,verbs=update
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=gateways;listenersets;httproutes;tlsroutes,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=gateways/status;httproutes/status;tlsroutes/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=gatewayclasses,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;delete
// +kubebuilder:rbac:groups="",resources=services/status,verbs=update;patch
// +kubebuilder:rbac:groups=cert-manager.io,resources=certificates;issuers;clusterissuers,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;patch;delete

// Reconciler reconciles TenantGateway resources, owning the downstream
// Gateway and Certificate state.
type Reconciler struct {
	client.Client
	Scheme *runtime.Scheme

	// Reader reads past the cache. The Secrets of Certificates have to be read
	// through it: the manager's Secret cache holds only the copies of the
	// wildcard Secret and the platform values, so through Client every other
	// Secret looks absent. Falls back to Client.
	Reader client.Reader
}

// routeStatusRetryDelay backs the retry of a retryably-failed route
// status write. The write that won the race lands an event on the route
// watch and usually re-triggers the pass long before this fires; the
// delay is the backstop for the event path failing, not the mechanism,
// and its size only bounds how long a stale condition can outlive a
// lost event.
const routeStatusRetryDelay = 10 * time.Second

// Reconcile renders the desired Gateway from a TenantGateway spec.
// HTTP-01 mode: static `http` listener on port 80 (for ACME), per-app
// HTTPS listeners are added by route-driven reconciliation in later
// commits. DNS-01 mode: `http` plus the wildcard `https` and apex
// `https-apex` HTTPS listeners that the chart used to render directly.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	tgw := &gatewayv1alpha1.TenantGateway{}
	if err := r.Get(ctx, req.NamespacedName, tgw); err != nil {
		if apierrors.IsNotFound(err) {
			// Everything else rendered for a TenantGateway goes with it
			// by owner reference. The Secrets of its Certificates and the
			// ClusterIssuer cannot carry one, so they are collected here;
			// the watch on ClusterIssuers brings the key back after a
			// restart, which covers a TenantGateway deleted while the
			// controller was down.
			return ctrl.Result{}, errors.Join(
				r.sweepPerListenerSecrets(ctx, req.NamespacedName, nil, ""),
				r.sweepListenerSetSecrets(ctx, req.NamespacedName, ""),
				r.deleteClusterIssuer(ctx, req.NamespacedName),
			)
		}
		return ctrl.Result{}, err
	}

	err := r.runReconcileSteps(ctx, tgw)
	var routeWrite routeStatusWriteError
	var again bool
	var certErr error
	if err == nil || errors.As(err, &routeWrite) {
		// Not one of the steps, whose failure is written on the
		// TenantGateway: the Certificates here are objects of the
		// applications, and one tenant's Certificate quota must not mark a
		// Gateway others share as failed. The error is still retried.
		again, certErr = r.reconcileListenerSetCertificates(ctx, tgw)
	}
	if err != nil {
		// A route-status write that failed retryably cost the pass
		// nothing else: every desired-state step already ran, so the
		// failure is not surfaced on the TenantGateway and the requeue
		// alone retries the write. Surfacing it would pin Ready=False on
		// the tenant for a race between two status writers, and on a
		// fresh install could withhold the http-to-https redirect for as
		// long as the race runs.
		if routeWrite.err != nil && retryableRouteWrite(routeWrite.err) {
			// Logged because the requeue is the only thing that acts on
			// this and it says nothing: the tenant keeps reading Ready,
			// no event is recorded, and returning a nil error opts out
			// of the backoff that would otherwise widen the interval,
			// so a write that fails on every pass retries at a fixed
			// period forever with nothing anywhere to show for it. The
			// decision above not to pin Ready=False stands; what it
			// gives up is the condition, not the record.
			log.FromContext(ctx).V(1).Info("route status write failed retryably, requeueing",
				"error", routeWrite.err, "requeueAfter", routeStatusRetryDelay)
			if certErr != nil {
				return ctrl.Result{}, certErr
			}
			return ctrl.Result{RequeueAfter: routeStatusRetryDelay}, nil
		}
		// Surface the failure on the TenantGateway status so
		// operators see something in `kubectl get tgw` rather than
		// a silent stale Ready condition while the controller
		// hot-loops in logs.
		if statusErr := r.markFailed(ctx, tgw, err); statusErr != nil {
			return ctrl.Result{}, fmt.Errorf("reconcile failed: %w (status update also failed: %v)", err, statusErr)
		}
		return ctrl.Result{}, errors.Join(err, certErr)
	}
	if certErr != nil {
		return ctrl.Result{}, certErr
	}
	if again {
		return ctrl.Result{RequeueAfter: secretHandOverDelay}, nil
	}
	return ctrl.Result{}, nil
}

// runReconcileSteps executes the desired-state work in order. Splitting
// out from Reconcile keeps the error-handling/status-update wrapper
// in one place.
func (r *Reconciler) runReconcileSteps(ctx context.Context, tgw *gatewayv1alpha1.TenantGateway) error {
	// Judged before anything reads the passthrough lists. The
	// enumeration below keys listeners by hostname, so two entries
	// answering one name would have one of them silently dropped by a
	// spec that is rejected only afterwards. Nothing observable depends
	// on that ordering today, because the render fails before any route
	// status is written; the point is that it should not have to.
	//
	// The controller keeps its own copy of these rules because it and
	// the CRD roll out separately, so it cannot assume CEL was applied
	// to what it reads.
	if err := validatePassthroughListenerCertMode(tgw.Spec.TLSPassthroughListeners, tgw.Spec.CertMode); err != nil {
		return err
	}
	if err := validateTLSPassthroughListeners(tgw.Spec.TLSPassthroughListeners, renderedPassthroughServices(tgw), tgw.Spec.Apex); err != nil {
		return err
	}

	claims, attached, err := r.collectHostnameClaims(ctx, tgw)
	if err != nil {
		return fmt.Errorf("collect attached hostnames: %w", err)
	}
	losers := resolveHostnameOwners(claims)

	// A hostname earns an HTTPS-terminate listener and a Gateway-issued
	// certificate when an HTTPRoute claims it and no passthrough
	// listener answers it. Both forms of passthrough count, the
	// port-443 tlsPassthroughServices entry and the native-port
	// tlsPassthroughListeners one. On 443 a terminate listener for the
	// entry's own hostname is a pair Cilium conflicts, so rendering it
	// would take both listeners down. On a native port Gateway API would
	// serve the pair, and the rule holds as a policy: a name a passthrough
	// listener serves is reserved to it, so an app cannot take a platform
	// name on 443. A TLSRoute never needed the
	// terminate listener either: its backend presents its own
	// certificate.
	//
	// Asking whether any claimant is an HTTPRoute, rather than whether
	// the winner is one, keeps a TLSRoute from starving an HTTPRoute of
	// its listener: resolveHostnameOwners ranks by namespace and name
	// with no notion of kind, and records same-namespace losers nowhere,
	// so a TLSRoute that merely sorted first would take the hostname
	// while the HTTPRoute still reported Accepted=True.
	//
	// Ownership still decides who is Accepted between routes: claims and
	// the tuple sets built from them carry TLSRoutes untouched, so
	// conflict resolution is unaffected. Their RouteParentStatus is not
	// untouched, though: a TLSRoute is told below when no route of any
	// kind can be served on its hostname. An HTTPRoute claiming a name no
	// passthrough listener answers puts a terminate listener there, which
	// the TLSRoute cannot attach to either.
	//
	// Two views of the listeners the spec renders, taken from one
	// enumeration so a passthrough source added later reaches both or
	// neither. Native-port listeners admit only the tenant's own
	// namespace, while claims are collected from every attached
	// namespace, so a route elsewhere can claim a name it could never
	// attach to. The port-443 entries do not have this gap: their
	// allowedRoutes select on the gateway label, which every attached
	// namespace carries. byHostname is keyed by rendered hostname,
	// sections by rendered listener name, because a route pins itself to
	// a listener by name while a claim overlaps hostnames. Both are
	// needed to answer whether one route can be served on one hostname.
	// byHostname doubles as the reserved-hostname set: its keys are
	// exactly the hostnames a passthrough listener answers.
	rendered := passthroughListeners(tgw)
	byHostname := make(map[string]passthroughListener, len(rendered))
	sections := make(map[string]string, len(rendered))
	for _, l := range rendered {
		byHostname[l.hostname] = l
		sections[l.section] = l.hostname
	}
	dynHostnames := make([]string, 0, len(claims))
	withdrawn := map[routeRef][]withdrawnHostname{}
	shadowed := map[routeRef][]string{}
	for h, refs := range claims {
		// A TLS-passthrough listener terminates nothing: it forwards
		// the stream it matched by SNI, so an HTTPRoute pinning one by
		// sectionName selects a listener that cannot serve it, whatever
		// answers its hostname, and the terminate listener rendered for
		// the same hostname carries a content-addressed name of its
		// own. Gateway API derives the kinds a TLS listener takes from
		// the protocol and that is TLSRoute alone. The port-443
		// passthrough listeners name HTTPRoute in allowedRoutes.kinds
		// all the same, to keep every port-443 set uniform
		// (cilium#45559), and the Gateway reports that entry back on the
		// listener as ResolvedRefs=False/InvalidRouteKinds rather than
		// as a grant.
		//
		// Nothing else is bound to tell the route. The listener lists
		// HTTPRoute among its kinds, so whether the Gateway controller
		// refuses the route is left to the implementation, and this
		// condition is the refusal that does not depend on it.
		//
		// Such a ref then leaves the hostname before anything else is
		// decided about it, the way a refused TLSRoute leaves the
		// eligibility race below: ownership ranks by namespace with no
		// notion of who can attach, so a ref this pass refused could
		// otherwise sort first and the route that can be served is told
		// it lost to it. A hostname whose every claimant is refused
		// earns no terminate listener and no certificate either, which
		// is what collectHostnameClaims filters attachable routes for.
		// The route itself keeps whatever the race recorded, for the
		// reason withdrawnNoSuchSection keeps it: the listener this ref
		// named says nothing about who holds the name.
		//
		// Two more verdicts are reached in the same place, because each
		// is a property of the claim itself rather than of what else
		// claims or answers the name, so each is settled before the
		// race and the overlap are consulted: a wildcard, which HTTP-01
		// can terminate for nobody, and a parentRef port the terminate
		// listener is not published on. judgeHTTPRouteClaim carries
		// the three and says which of them keeps a loss.
		refused := map[routeRef]struct{}{}
		claimants := refs[:0:0]
		// plain holds the HTTPRoutes served on the port-80 listener as
		// they asked. They earn no terminate listener and are refused
		// nothing, so they stay out of claimants, which is what decides
		// both; they publish the name from their namespace all the
		// same, so every recount below ranks them with whatever field
		// it recounts, or a recount crowns a namespace that lost to
		// them in the first count and drops a loss that stands.
		plain := refs[:0:0]
		for _, ref := range refs {
			if ref.kind != routeKindHTTP {
				claimants = append(claimants, ref)
				continue
			}
			w, verdict := judgeHTTPRouteClaim(ref, h, tgw, sections)
			switch verdict {
			case httpClaimTerminates:
				claimants = append(claimants, ref)
			case httpClaimServedPlain:
				plain = append(plain, ref)
				if answeredByACMEListenerSet(h, tgw) {
					shadowed[ref] = append(shadowed[ref], h)
				}
			case httpClaimRefused:
				refused[ref] = struct{}{}
				withdrawn[ref] = append(withdrawn[ref], w)
				if !keepsLoss(w.cause) {
					dropLostHostname(losers, ref, h)
				}
			}
		}
		// recount re-decides ownership of h over field plus the plain
		// routes and clears the losses of the namespace that wins, the
		// one statement of a rule three branches below apply: ownership
		// was ranked once over every claimant, and each time the field
		// shrinks, a refused claimant or the TLSRoutes an entry turned
		// away, whoever now ranks first must not be carrying a loss to
		// a route that is out of the race.
		recount := func(field []routeRef) {
			contenders := append(plain[:0:0], plain...)
			contenders = append(contenders, field...)
			if len(contenders) == 0 {
				return
			}
			rankRouteRefs(contenders)
			for _, ref := range contenders {
				if ref.namespace == contenders[0].namespace {
					dropLostHostname(losers, ref, h)
				}
			}
		}
		// Run only where a ref was refused, so an ordinary race is
		// decided once; the branches below each recount over the field
		// they serve, and the hostname nothing answers reaches none of
		// them.
		if len(refused) > 0 {
			recount(claimants)
		}
		// Matched by hostname overlap rather than by string equality,
		// because a "*.db.<apex>" entry answers every name beneath it,
		// so each of those names is reserved to it as well.
		//
		// Several entries can match one claim. Reserved hostnames are
		// pairwise non-overlapping, so a concrete claim matches at most
		// one, but a claimed hostname is not always concrete: a route
		// publishing "*.<apex>" covers every tlsPassthroughServices
		// entry at once, and the shipped default carries three. An
		// HTTPRoute's wildcard was refused above, so a wildcard reaching
		// this point is a TLSRoute's. For the message it does not matter
		// which match is named, only that the same one is named every
		// pass: a name that changes between passes is a status write
		// that requeues this object through the route watch.
		// Lexicographic order is the cheapest total order to hand, and
		// carries no claim that the name it picks is the most specific
		// one.
		//
		// Which name is kept is a stability choice and must not decide
		// anything else. A concrete claim overlaps exactly one reserved
		// entry, but a wildcard claim overlaps several, and the two
		// kinds differ in who may attach: a port-443 entry takes routes
		// from every attached namespace, a native-port one only from
		// the tenant. So whether a TLSRoute can attach is read off the
		// whole overlap set below, not off the name picked here.
		var answeredBy string
		for rh := range byHostname {
			if !hostnamesOverlap(rh, h) {
				continue
			}
			if answeredBy == "" || rh < answeredBy {
				answeredBy = rh
			}
		}
		if answeredBy != "" {
			// The name is reserved to the passthrough listener by the
			// spec alone, so the HTTPRoute that expected termination
			// gets no listener whether or not a TLSRoute is attached
			// there and whatever its backends resolve to. Keying it on
			// the routes instead would make the route's status follow
			// how one implementation builds its filter chains.
			//
			// For that HTTPRoute the hostname also leaves the ownership
			// race: losing it to another route is true and beside the
			// point once nothing terminates it, and leaving the entry
			// in would name one hostname under both causes in a single
			// condition, sending the loser to look at a route that is
			// not served either.
			for _, ref := range claimants {
				if ref.kind != routeKindHTTP {
					continue
				}
				withdrawn[ref] = append(withdrawn[ref], withdrawnHostname{hostname: h, answeredBy: answeredBy, cause: withdrawnAnswered})
				dropLostHostname(losers, ref, h)
			}
			// A TLSRoute pinned to another listener, refused for its
			// namespace, or naming a port the listener does not publish
			// attaches to nothing, and is told so here. The refused
			// routes leave before a winner is picked, not while it is
			// being applied: ownership ranks by namespace with no
			// notion of eligibility, so a route this pass just refused
			// can sort first and the one route that can attach is then
			// told it lost to it.
			eligible := claimants[:0:0]
			for _, ref := range claimants {
				if ref.kind == routeKindHTTP {
					continue
				}
				servable, cause, refusedBy := servableOn(ref, h, tgw.Namespace, byHostname, sections)
				if servable {
					eligible = append(eligible, ref)
					continue
				}
				if cause == withdrawnNone {
					// Out of the race, but with no cause to write: this
					// route is unserved for a reason the refusals here
					// do not model, and inventing one would send its
					// owner to the wrong field. Any loss the race
					// already recorded stays: the route did claim a
					// hostname another route holds, which is true
					// whatever its sectionName says, and dropping it
					// here would leave the route in neither map and
					// falling through to Accepted=True.
					continue
				}
				// answeredBy is the name this pass reports for the
				// hostname as a whole; a refusal has to name the
				// listener that actually turned this route away, which
				// on a claim overlapping several reserved names is a
				// different one.
				w := withdrawnHostname{hostname: h, answeredBy: answeredBy, cause: cause}
				switch cause {
				case withdrawnNoSuchSection:
					// answeredBy is cleared rather than left naming the
					// listener that holds the hostname: the field says
					// what the named section answers, and a section
					// that does not exist answers nothing.
					w.section = string(*ref.parentRef.SectionName)
					w.answeredBy = ""
				case withdrawnSectionMismatch:
					w.section = string(*ref.parentRef.SectionName)
					w.answeredBy = sections[w.section]
				case withdrawnPortMismatch:
					w.port = int32(*ref.parentRef.Port)
				case withdrawnForeignNamespace:
					w.answeredBy = refusedBy
				}
				withdrawn[ref] = append(withdrawn[ref], w)
				// The hostname leaves this route's race with every
				// cause reachable here but one. A section that names no
				// listener says nothing about who holds the name: the
				// listener the route asked for does not exist, so it
				// took nothing from anyone, and the loss to whoever did
				// claim it is as true as before. The other causes each
				// describe a listener that answers the name, which is
				// what makes the race beside the point there. keepsLoss
				// is the one statement of that rule.
				if !keepsLoss(cause) {
					dropLostHostname(losers, ref, h)
				}
			}
			// The race was decided with no notion of kind, so its
			// winner may be one of the HTTPRoutes just withdrawn, and
			// a TLSRoute would then hold a conflict naming a route
			// this same pass declined to serve. Recount over the
			// TLSRoutes the listener can serve, and clear what the
			// mixed count produced.
			recount(eligible)
			continue
		}
		if !slices.ContainsFunc(claimants, func(ref routeRef) bool { return ref.kind == routeKindHTTP }) {
			// Claimed only by TLSRoutes, and no passthrough listener
			// answers it. No terminate listener is rendered, and a
			// TLSRoute could not attach to one anyway, so nothing on
			// the Gateway serves this name and nothing on the Gateway
			// says so either. An empty answeredBy marks that shape.
			for _, ref := range claimants {
				w := withdrawnHostname{hostname: h, cause: withdrawnUnanswered}
				// A route that named a listener gets told about that
				// listener instead. Nothing answers the hostname either
				// way, but "this Gateway declares no passthrough
				// listener" is false to a reader who named one that is
				// rendered, and it hides the half they can fix.
				if ref.parentRef.SectionName != nil {
					if answers, exists := sections[string(*ref.parentRef.SectionName)]; exists {
						w.cause = withdrawnSectionMismatch
						w.section = string(*ref.parentRef.SectionName)
						w.answeredBy = answers
					}
				}
				withdrawn[ref] = append(withdrawn[ref], w)
				// Dropped for every claimant here, where the branch
				// above keeps it for a TLSRoute that lost to another
				// TLSRoute. The difference is whether anything is on
				// the other side of the race: there a passthrough
				// listener exists and carries exactly one of them, so
				// losing means something; here nothing answers the
				// name and every claimant is unserved for the one
				// reason worth printing.
				dropLostHostname(losers, ref, h)
			}
			continue
		}
		dynHostnames = append(dynHostnames, h)
	}
	sort.Strings(dynHostnames)
	acceptPartlyReserved(claims, losers, withdrawn)

	// claimed is the subset of the attached (route, parentRef) tuples
	// that carried at least one hostname into this pass, which is the
	// subset there is a verdict to write for. Each tuple owns its own
	// RouteParentStatus entry per Gateway API's per-(parentRef,
	// controllerName) status contract, so duplicate parentRefs from one
	// route are counted apart. The rest of attached is what the status
	// pass retracts.
	claimed := map[routeRef]struct{}{}
	for _, refs := range claims {
		for _, ref := range refs {
			claimed[ref] = struct{}{}
		}
	}

	// Label every expected namespace BEFORE rendering the Gateway —
	// the Gateway's allowedRoutes selector is label-based, so any
	// route reconcile that races with this run must already see the
	// label in place to satisfy the attach contract. Garbage-collect
	// stale labels in the same pass so a dropped AttachedNamespaces
	// entry stops attracting routes on the next reconcile.
	if err := r.ensureNamespaceLabels(ctx, tgw); err != nil {
		return err
	}

	nodeAddresses, err := r.reconcileGateway(ctx, tgw, dynHostnames)
	if err != nil {
		return err
	}
	if err := r.reconcileIssuer(ctx, tgw); err != nil {
		return err
	}
	if err := r.reconcileWildcardCertificate(ctx, tgw); err != nil {
		return err
	}
	if err := r.reconcilePerListenerCertificates(ctx, tgw, dynHostnames); err != nil {
		return err
	}
	// The route-status pass runs after every desired-state step that
	// does not depend on it, the redirect first among them: the redirect
	// is the object the whole-apex guard exists to provide, and a route
	// status the apiserver refuses — two writers racing one route, or a
	// status object over the parents cap — must not withhold it. The
	// failures are collected rather than returned on the spot so the
	// remaining steps still run, and handed back tagged so the wrapper
	// can tell them apart from a desired-state failure.
	if err := r.reconcileHTTPToHTTPSRedirect(ctx, tgw); err != nil {
		return err
	}
	var routeStatusErrs []error
	if err := r.updateRouteStatuses(ctx, tgw, attached, claimed, losers, withdrawn, shadowed); err != nil {
		routeStatusErrs = append(routeStatusErrs, err)
	}
	if err := r.reconcileWholeApexRouteStatuses(ctx, tgw); err != nil {
		routeStatusErrs = append(routeStatusErrs, err)
	}
	// Late on purpose: the ACME ListenerSet and the ClusterIssuer serve
	// Certificates outside this namespace, so a refusal to take over a
	// foreign one must not hold back the listeners, certificates and
	// redirect of the routes attached to the Gateway itself.
	if err := r.reconcileACMEListenerSet(ctx, tgw); err != nil {
		return err
	}
	if err := r.reconcileClusterIssuer(ctx, tgw); err != nil {
		return err
	}
	nodeAddressesCond, err := r.reconcileNodeAddresses(ctx, tgw, nodeAddresses)
	if err != nil {
		return err
	}
	if err := r.reconcileStatus(ctx, tgw, nodeAddressesCond, nodeAddresses.unknown); err != nil {
		return err
	}
	if err := errors.Join(routeStatusErrs...); err != nil {
		return routeStatusWriteError{err: err}
	}
	return nil
}

// acceptPartlyReserved drops the refusal of a route whose only cause is
// the reservation and that claims a hostname outside it, so the route
// reads Accepted the way Gateway API accepts one whose hostnames
// intersect at least one listener: it is served on the free names, and
// the reserved ones get no listener.
func acceptPartlyReserved(claims map[string][]routeRef, losers map[routeRef][]string, withdrawn map[routeRef][]withdrawnHostname) {
	names := map[routeRef]map[string]struct{}{}
	for h, refs := range claims {
		for _, ref := range refs {
			if names[ref] == nil {
				names[ref] = map[string]struct{}{}
			}
			names[ref][h] = struct{}{}
		}
	}
	for ref, ws := range withdrawn {
		if _, lost := losers[ref]; lost {
			continue
		}
		reserved := map[string]struct{}{}
		for _, w := range ws {
			if w.cause != withdrawnAnswered {
				reserved = nil
				break
			}
			reserved[w.hostname] = struct{}{}
		}
		if reserved != nil && len(reserved) < len(names[ref]) {
			delete(withdrawn, ref)
		}
	}
}

// markFailed writes a Ready=False condition with Reason=ReconcileError
// and the underlying error message. controller-runtime will requeue
// from the returned error so the next reconcile attempts to clear
// the failure.
func (r *Reconciler) markFailed(ctx context.Context, tgw *gatewayv1alpha1.TenantGateway, cause error) error {
	cond := metav1.Condition{
		Type:               "Ready",
		Status:             metav1.ConditionFalse,
		ObservedGeneration: tgw.Generation,
		Reason:             "ReconcileError",
		Message:            cause.Error(),
	}
	stale := tgw.DeepCopy()
	stale.Status.ObservedGeneration = tgw.Generation
	apimeta.SetStatusCondition(&stale.Status.Conditions, cond)
	if statusEqual(tgw.Status, stale.Status) {
		return nil
	}
	tgw.Status = stale.Status
	return r.Status().Update(ctx, tgw)
}

// reconcileHTTPToHTTPSRedirect ensures a controller-owned HTTPRoute
// named "<tgw>-http-redirect" attached to sectionName=http on the
// tenant Gateway. The route carries a single RequestRedirect filter
// (scheme=https, status=301) so plaintext requests landing on port
// 80 do not silently reach app backends. App-owned HTTPRoutes
// attaching by hostname without sectionName otherwise pick up the
// HTTP listener too — Harbor / dashboard / keycloak credentials in
// the clear. The redirect HTTPRoute matches the tenant apex and its
// subdomains on path /; it names them rather than matching every host
// because a route in a tenant-* namespace has to declare hostnames
// inside its own apex to pass cozystack-route-hostname-policy.
//
// certMode=edge is the deliberate exception: there is no https listener
// to redirect to (TLS ends at the class provider's edge, which does that
// redirect itself) and no narrow port-80 listener either, so the function
// DELETES an owned redirect route instead of ensuring one. The
// plaintext-credentials guard described above therefore does not exist in
// that mode — the protection belongs to the edge, not to this Gateway.
func (r *Reconciler) reconcileHTTPToHTTPSRedirect(ctx context.Context, tgw *gatewayv1alpha1.TenantGateway) error {
	logger := log.FromContext(ctx)
	desired, err := r.renderHTTPRedirect(tgw)
	if err != nil {
		return fmt.Errorf("render redirect HTTPRoute: %w", err)
	}

	existing := &gatewayv1.HTTPRoute{}
	getErr := r.Get(ctx, types.NamespacedName{Namespace: desired.Namespace, Name: desired.Name}, existing)
	if tgw.Spec.CertMode == gatewayv1alpha1.CertModeEdge {
		// Nothing listens on https here, so the redirect has nowhere
		// to send anyone; the edge does that redirect itself. Remove
		// an owned route left from a previous mode. A route of that
		// name this controller does not own is left alone WITHOUT an
		// error, unlike the takeover refusal below: edge has nothing
		// it wants to put in its place, so there is no conflict to
		// report.
		switch {
		case apierrors.IsNotFound(getErr):
			return nil
		case getErr != nil:
			return fmt.Errorf("get redirect HTTPRoute for cleanup: %w", getErr)
		case !ownedByTenantGateway(existing.OwnerReferences, tgw):
			return nil
		}
		if err := r.Delete(ctx, existing); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("delete stale redirect HTTPRoute %s: %w", existing.Name, err)
		}
		logger.V(1).Info("deleted redirect HTTPRoute after switch to edge", "name", existing.Name, "namespace", existing.Namespace)
		return nil
	}
	switch {
	case apierrors.IsNotFound(getErr):
		if err := r.Create(ctx, desired); err != nil {
			return fmt.Errorf("create redirect HTTPRoute: %w", err)
		}
		logger.V(1).Info("created redirect HTTPRoute", "name", desired.Name, "namespace", desired.Namespace)
	case getErr != nil:
		return fmt.Errorf("get redirect HTTPRoute: %w", getErr)
	default:
		// Refuse to silently take over a pre-existing HTTPRoute that
		// shares our derived name but is not owned by this
		// TenantGateway. Without this guard, an operator who
		// hand-crafted a `<tgw>-http-redirect` route loses their
		// configuration on the first reconcile (we'd overwrite
		// `existing.Spec` and never set the OwnerReference, so
		// `kubectl delete tenantgateway` later wouldn't cascade
		// the route either — leaving it orphaned with mutated
		// content). Surface the conflict instead.
		if !ownedByTenantGateway(existing.OwnerReferences, tgw) {
			return fmt.Errorf("httproute %s/%s exists but is not owned by TenantGateway %s; refusing to take over (delete it manually if you want the controller to manage this route)", desired.Namespace, desired.Name, tgw.Name)
		}
		if equality.Semantic.DeepEqual(existing.Spec, desired.Spec) {
			return nil
		}
		existing.Spec = desired.Spec
		if err := r.Update(ctx, existing); err != nil {
			return fmt.Errorf("update redirect HTTPRoute: %w", err)
		}
	}
	return nil
}

// allowedAttachNamespaces returns the namespaces whose routes this
// TenantGateway judges: its own, the static admin-configured
// Spec.AttachedNamespaces list of cozy-* system namespaces, and every
// namespace carrying namespace.cozystack.io/gateway pointing at this
// Gateway's namespace. The label is what makes inheritance work — the
// apps/tenant chart writes it on every tenant namespace, inherited or
// self-owning, so child tenants reach the parent Gateway — and it is
// the same label the Gateway's allowedRoutes selector reads, so the
// two paths agree on which namespaces can attach.
func (r *Reconciler) allowedAttachNamespaces(ctx context.Context, tgw *gatewayv1alpha1.TenantGateway) (map[string]struct{}, error) {
	allowed := map[string]struct{}{tgw.Namespace: {}}
	for _, ns := range tgw.Spec.AttachedNamespaces {
		if ns == "" {
			continue
		}
		allowed[ns] = struct{}{}
	}
	nsList := &corev1.NamespaceList{}
	selector := labels.SelectorFromSet(labels.Set{namespaceGatewayLabel: tgw.Namespace})
	if err := r.List(ctx, nsList, client.MatchingLabelsSelector{Selector: selector}); err != nil {
		return nil, fmt.Errorf("list namespaces by gateway label: %w", err)
	}
	for i := range nsList.Items {
		allowed[nsList.Items[i].Name] = struct{}{}
	}
	return allowed, nil
}

// collectHostnameClaims lists HTTPRoutes and TLSRoutes cluster-wide
// and returns a map of hostname -> []routeRef of routes claiming
// it via parentRefs targeting this TenantGateway's Gateway. Routes
// whose namespace is not allowed to attach to this Gateway are
// filtered out — Gateway listener allowedRoutes selectors reject
// those routes at runtime, but the reconciler must not provision
// certs / listeners for them either (each unused cert eats LE rate
// limits and leaks the operator's reachable hostname set). Empty
// map in DNS-01 mode (wildcard handles everything).
//
// The attach set comes from allowedAttachNamespaces, and its label
// source is what makes HTTP-01 inheritance work end-to-end: without
// it, a child tenant's HTTPRoute would be silently dropped here and no
// per-listener Certificate would be issued — the Gateway's label-based
// allowedRoutes selector would let the route through at runtime but no
// listener would accept it (no matching hostname), so Accepted stays
// False indefinitely.
func (r *Reconciler) collectHostnameClaims(ctx context.Context, tgw *gatewayv1alpha1.TenantGateway) (map[string][]routeRef, map[routeRef]struct{}, error) {
	// DNS-01, existingSecret and edge all serve every hostname off
	// apex-wide listeners, so none needs per-host listeners or claims.
	if servesWholeApex(tgw) {
		return nil, nil, nil
	}

	allowed, err := r.allowedAttachNamespaces(ctx, tgw)
	if err != nil {
		return nil, nil, err
	}

	out := map[string][]routeRef{}
	attached := map[routeRef]struct{}{}

	httpRoutes := &gatewayv1.HTTPRouteList{}
	if err := r.List(ctx, httpRoutes); err != nil {
		return nil, nil, fmt.Errorf("list HTTPRoutes: %w", err)
	}
	for i := range httpRoutes.Items {
		route := &httpRoutes.Items[i]
		if _, ok := allowed[route.Namespace]; !ok {
			continue
		}
		// The redirect route this controller renders is infrastructure,
		// not a hostname publication, so it must not drive listener or
		// Certificate provisioning. It names the apex and its wildcard
		// (see renderHTTPRedirect) to satisfy the route-hostname policy.
		//
		// Before this route carried hostnames it contributed nothing to
		// the claim set; skipping it here restores exactly that. Letting
		// its hostnames through instead provisions listeners and
		// certificates for them, which fails.
		if isHTTPRedirectRoute(route, tgw) {
			continue
		}
		matchingRefs := allAttachingParentRefs(route.Spec.ParentRefs, route.Namespace, tgw)
		if len(matchingRefs) == 0 {
			continue
		}
		// One routeRef per matching parentRef so each attachment point
		// owns its own RouteParentStatus entry (Gateway API's
		// per-(parentRef, controllerName) status contract). Hostname
		// claims accumulate across refs — the same hostname declared
		// once on the route claims via every matching parent.
		for _, matchingRef := range matchingRefs {
			ref := routeRef{
				kind:      routeKindHTTP,
				namespace: route.Namespace,
				name:      route.Name,
				parentRef: matchingRef,
			}
			attached[ref] = struct{}{}
			for _, h := range route.Spec.Hostnames {
				out[string(h)] = append(out[string(h)], ref)
			}
		}
	}

	tlsRoutes := &gatewayv1.TLSRouteList{}
	if err := r.List(ctx, tlsRoutes); err != nil {
		return nil, nil, fmt.Errorf("list TLSRoutes: %w", err)
	}
	// No isHTTPRedirectRoute filter here, unlike the HTTPRoute loop
	// above: this controller renders no TLSRoute, so there is nothing of
	// its own to exclude. Add the equivalent guard here alongside the
	// first controller-rendered TLSRoute, should one ever appear.
	//
	// The rendered passthrough listeners are what a route declaring no
	// hostnames is served on, so they decide its claims. Same
	// enumeration the reservation reads, for the reason it is one
	// function: a passthrough source added later has to reach both.
	rendered := passthroughListeners(tgw)
	for i := range tlsRoutes.Items {
		route := &tlsRoutes.Items[i]
		if _, ok := allowed[route.Namespace]; !ok {
			continue
		}
		matchingRefs := allAttachingParentRefs(route.Spec.ParentRefs, route.Namespace, tgw)
		if len(matchingRefs) == 0 {
			continue
		}
		for _, matchingRef := range matchingRefs {
			ref := routeRef{
				kind:      routeKindTLS,
				namespace: route.Namespace,
				name:      route.Name,
				parentRef: matchingRef,
			}
			attached[ref] = struct{}{}
			for _, h := range tlsRouteClaims(route, matchingRef, rendered, tgw.Namespace) {
				out[h] = append(out[h], ref)
			}
		}
	}
	return out, attached, nil
}

// tlsRouteClaims returns the hostnames route claims through ref.
//
// A route that declares spec.hostnames claims those. A route that
// declares none claims the hostname of every rendered passthrough
// listener ref selects, because Gateway API serves a route with no
// hostnames on its listener's hostname (TLSRoute spec.hostnames).
// Reading spec.hostnames alone would leave such a route out of the
// hostname race and of every verdict keyed to a hostname. TLSRoute
// v1alpha2 sets no minItems on the field,
// and a route that pins its listener by sectionName has no use for it.
// The route-hostname policy requires hostnames of a route in a tenant
// namespace, so the shape arrives from the attached system namespaces,
// where this platform's own routes live, or from an administrator.
//
// Selection follows the same function: toTLSRoutes takes a route whose
// sectionName is absent onto every TLS listener it may attach to, and
// one that names a listener onto that listener alone. A sectionName
// naming no rendered passthrough listener therefore yields no claim,
// and the route hears nothing from this controller: every refusal it
// writes is keyed to a hostname, and neither the route nor the listener
// it asked for supplies one.
//
// "May attach to" is why the unnamed case reads tenantNamespace. A
// native-port listener admits the publishing tenant alone, so Cilium
// never puts a route from elsewhere on it and never serves that route
// on its hostname; lending it anyway hands the route a name its own
// object does not carry, and the pass then refuses it for the namespace
// while the same route is being served on a name it borrowed
// legitimately. A route that names the listener is a different
// question and keeps the borrow: it asked for that listener, so the
// refusal is the answer to what it asked, and dropping the claim would
// leave it with no verdict at all.
//
// parentRef.port is not read here. It does not decide which hostname a
// route is served on, only whether the route attaches at all, which
// servableOn answers for a substituted hostname exactly as it does for
// a declared one.
func tlsRouteClaims(route *gatewayv1.TLSRoute, ref gatewayv1.ParentReference, rendered []passthroughListener, tenantNamespace string) []string {
	if len(route.Spec.Hostnames) > 0 {
		out := make([]string, 0, len(route.Spec.Hostnames))
		for _, h := range route.Spec.Hostnames {
			out = append(out, string(h))
		}
		return out
	}
	named := ref.SectionName != nil
	var out []string
	for _, l := range rendered {
		if named && string(*ref.SectionName) != l.section {
			continue
		}
		if !named && l.tenantOnly && route.Namespace != tenantNamespace {
			continue
		}
		out = append(out, l.hostname)
	}
	return out
}

// pickAttachingParentRef returns the first ParentRef in refs that
// attaches to tgw's Gateway, plus a boolean ok. Used by the mapper
// for cheap "does this route attach at all?" queries; for hostname
// collection and status updates, callers should use
// allAttachingParentRefs to handle multi-parentRef routes correctly.
func pickAttachingParentRef(refs []gatewayv1.ParentReference, routeNs string, tgw *gatewayv1alpha1.TenantGateway) (gatewayv1.ParentReference, bool) {
	for _, ref := range refs {
		if parentRefAttachesTo(ref, routeNs, tgw) {
			return ref, true
		}
	}
	return gatewayv1.ParentReference{}, false
}

// allAttachingParentRefs returns every ParentRef in refs that attaches
// to tgw's Gateway. Per Gateway API, a route may carry multiple
// parentRefs to the same Gateway (e.g. one per sectionName) and each
// (parentRef, controllerName) pair owns its own RouteParentStatus
// entry. Returning the full set lets the reconciler write per-ref
// status and aggregate hostname claims correctly across all
// attachment points instead of arbitrarily picking the first.
func allAttachingParentRefs(refs []gatewayv1.ParentReference, routeNs string, tgw *gatewayv1alpha1.TenantGateway) []gatewayv1.ParentReference {
	var out []gatewayv1.ParentReference
	for _, ref := range refs {
		if parentRefAttachesTo(ref, routeNs, tgw) {
			out = append(out, ref)
		}
	}
	return out
}

// parentRefAttachesTo answers the identity question alone — does this
// parentRef name this Gateway — and deliberately does not read ref.Port,
// though Gateway API counts the port when both it and a sectionName are
// given. Matching it here would say less than the function's name
// promises: whether a port pin selects a listener this Gateway actually
// publishes is a serving verdict, and it lives with the other serving
// verdicts in judgeHTTPRouteClaim, which refuses a route pinned to a
// port the Gateway does not publish before the claim can reach
// dynHostnames. A caller that needs the port answered must read that
// verdict, not this one.
func parentRefAttachesTo(ref gatewayv1.ParentReference, routeNs string, tgw *gatewayv1alpha1.TenantGateway) bool {
	group := ""
	if ref.Group != nil {
		group = string(*ref.Group)
	}
	kind := "Gateway"
	if ref.Kind != nil {
		kind = string(*ref.Kind)
	}
	ns := routeNs
	if ref.Namespace != nil {
		ns = string(*ref.Namespace)
	}
	return (group == gatewayv1.GroupName || group == "") &&
		kind == "Gateway" &&
		ns == tgw.Namespace &&
		string(ref.Name) == tgw.Name
}

// reconcilePerListenerCertificates creates a Certificate for each
// dynamic hostname (HTTP-01 mode only) and deletes Certificates owned
// by this TenantGateway that no longer correspond to a live HTTPRoute
// hostname OR were left behind by a switch from HTTP-01 to DNS-01
// mode. The garbage-collect loop runs unconditionally so per-listener
// certs do not leak across mode transitions.
func (r *Reconciler) reconcilePerListenerCertificates(ctx context.Context, tgw *gatewayv1alpha1.TenantGateway, hostnames []string) error {
	logger := log.FromContext(ctx)

	desiredNames := map[string]struct{}{}
	// Provision per-listener certs only in HTTP-01 mode (wildcard
	// cert in DNS-01 mode covers everything). DNS-01 mode falls
	// through to the GC loop below with an empty desired set, which
	// then deletes any stale per-listener certs from a previous
	// HTTP-01 reconcile.
	if tgw.Spec.CertMode == gatewayv1alpha1.CertModeHTTP01 || tgw.Spec.CertMode == "" {
		for _, h := range hostnames {
			desired, err := r.renderPerListenerCertificate(tgw, h)
			if err != nil {
				return fmt.Errorf("render per-listener Certificate for %s: %w", h, err)
			}
			desiredNames[desired.Name] = struct{}{}

			existing := &cmv1.Certificate{}
			getErr := r.Get(ctx, types.NamespacedName{Namespace: tgw.Namespace, Name: desired.Name}, existing)
			switch {
			case apierrors.IsNotFound(getErr):
				if err := r.Create(ctx, desired); err != nil {
					return fmt.Errorf("create per-listener Certificate %s: %w", desired.Name, err)
				}
				logger.V(1).Info("created per-listener Certificate", "namespace", tgw.Namespace, "name", desired.Name)
			case getErr != nil:
				return fmt.Errorf("get per-listener Certificate %s: %w", desired.Name, getErr)
			default:
				// Same takeover-guard contract as elsewhere in
				// this file: an operator-pinned Certificate whose
				// name happens to collide with our derived
				// per-listener cert name must not be silently
				// rewritten and re-issued. The garbage-collect
				// loop below already gates Delete on ownership;
				// the create-or-update path here would otherwise
				// be the only asymmetric case.
				if !ownedByTenantGateway(existing.OwnerReferences, tgw) {
					return fmt.Errorf("certificate %s/%s exists but is not owned by TenantGateway %s; refusing to take over (delete it manually if you want the controller to manage this per-listener Certificate)", tgw.Namespace, desired.Name, tgw.Name)
				}
				if equality.Semantic.DeepEqual(existing.Spec, desired.Spec) {
					continue
				}
				existing.Spec = desired.Spec
				if err := r.Update(ctx, existing); err != nil {
					return fmt.Errorf("update per-listener Certificate %s: %w", desired.Name, err)
				}
			}
		}
	}

	// Garbage-collect: delete owned Certificates whose name no longer
	// matches a desired per-listener cert. Runs in both HTTP-01 and
	// DNS-01 modes — the empty desiredNames set in DNS-01 mode means
	// every per-listener cert from a previous HTTP-01 phase is
	// reclaimed.
	owned := &cmv1.CertificateList{}
	if err := r.List(ctx, owned, client.InNamespace(tgw.Namespace), client.MatchingLabels{cozystackManagedByLabel: cozystackManagedByValue}); err != nil {
		return fmt.Errorf("list owned Certificates: %w", err)
	}
	var retired []string
	for i := range owned.Items {
		c := &owned.Items[i]
		if c.Name == gatewayCertificateName(tgw) {
			// Wildcard cert lifecycle is owned by
			// reconcileWildcardCertificate (which now also handles
			// the DNS-01→HTTP-01 transition cleanup).
			continue
		}
		if _, keep := desiredNames[c.Name]; keep {
			continue
		}
		if !ownedByTenantGateway(c.OwnerReferences, tgw) {
			continue
		}
		if err := r.Delete(ctx, c); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("delete orphan Certificate %s: %w", c.Name, err)
		}
		logger.V(1).Info("deleted orphan Certificate", "namespace", tgw.Namespace, "name", c.Name)
		retired = append(retired, c.Spec.SecretName)
	}
	inUse := ""
	if tgw.Spec.WildcardSecretRef != nil {
		inUse = tgw.Spec.WildcardSecretRef.Name
	}
	return r.sweepPerListenerSecrets(ctx, client.ObjectKeyFromObject(tgw), retired, inUse)
}

// sweepPerListenerSecrets deletes the Secrets of per-listener Certificates
// that no longer exist. cert-manager keeps the Secret of a deleted Certificate,
// and the private key in it with nothing left to use it.
//
// Secrets are found by the labels the Certificate's secretTemplate puts on
// them, so one left by an interrupted pass is found again without its
// Certificate. retired names the Secrets of the Certificates deleted in this
// pass, for those issued before the template existed. inUse is left alone: an
// operator may have pointed wildcardSecretRef at a Secret issued here.
//
// A candidate goes only if cert-manager wrote it for a Certificate of its own
// name, which is how renderPerListenerCertificate names both. A Secret put in
// place by hand carries no such annotation, or the one of the Certificate it
// was copied from, until cert-manager takes it over.
func (r *Reconciler) sweepPerListenerSecrets(ctx context.Context, gateway types.NamespacedName, retired []string, inUse string) error {
	reader := r.uncached()
	secretKind := corev1.SchemeGroupVersion.WithKind("Secret")
	// Metadata alone, so that no private key is read.
	list := &metav1.PartialObjectMetadataList{}
	list.SetGroupVersionKind(secretKind.GroupVersion().WithKind("SecretList"))
	if err := reader.List(ctx, list, client.InNamespace(gateway.Namespace), client.MatchingLabels(perListenerCertLabels(gateway.Name))); err != nil {
		return fmt.Errorf("list per-listener Secrets: %w", err)
	}
	candidates := list.Items
	for _, name := range retired {
		if slices.ContainsFunc(candidates, func(s metav1.PartialObjectMetadata) bool { return s.Name == name }) {
			continue
		}
		secret := metav1.PartialObjectMetadata{}
		secret.SetGroupVersionKind(secretKind)
		err := reader.Get(ctx, types.NamespacedName{Namespace: gateway.Namespace, Name: name}, &secret)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("get per-listener Secret %s: %w", name, err)
		}
		candidates = append(candidates, secret)
	}
	for i := range candidates {
		secret := &candidates[i]
		if secret.Name == inUse || secret.Annotations[cmv1.CertificateNameKey] != secret.Name {
			continue
		}
		// An application in the Gateway's own namespace: its Secret is for
		// sweepListenerSetSecrets to judge.
		if secret.Labels[cozystackGatewayKey] != "" {
			continue
		}
		// While the Certificate exists cert-manager would issue the Secret
		// anew. Its deletion brings the TenantGateway back here.
		err := reader.Get(ctx, client.ObjectKeyFromObject(secret), &cmv1.Certificate{})
		if err == nil {
			continue
		}
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("get Certificate of Secret %s: %w", secret.Name, err)
		}
		if err := r.deleteOrphanSecret(ctx, secret); err != nil {
			return err
		}
	}
	return nil
}

// deleteOrphanSecret deletes a Secret a sweep has judged. The preconditions
// spare one replaced since.
func (r *Reconciler) deleteOrphanSecret(ctx context.Context, secret *metav1.PartialObjectMetadata) error {
	orphan := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: secret.Namespace, Name: secret.Name}}
	if err := r.Delete(ctx, orphan, client.Preconditions{UID: &secret.UID, ResourceVersion: &secret.ResourceVersion}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete orphan Secret %s: %w", secret.Name, err)
	}
	log.FromContext(ctx).V(1).Info("deleted orphan Secret", "namespace", secret.Namespace, "name", secret.Name)
	return nil
}

// isHTTPRedirectRoute reports whether a route is the http→https redirect
// this controller renders for this TenantGateway. Used by
// collectHostnameClaims to keep that one route out of the hostname-claim
// set; see the comment at that call site for what it would otherwise
// provision.
//
// Name and ownership are both required and each is pinned by its own
// test: ownership alone would exclude any other controller-owned route
// as well, and name alone would extend the exception to a route planted
// under that name by someone else. The labels renderHTTPRedirect stamps
// are deliberately not used, being writable by anyone who can create a
// route. Requiring the owner reference is safe for the real route
// because renderHTTPRedirect sets it before the route is first written.
func isHTTPRedirectRoute(route *gatewayv1.HTTPRoute, tgw *gatewayv1alpha1.TenantGateway) bool {
	return route.Namespace == tgw.Namespace &&
		route.Name == httpRedirectRouteName(tgw) &&
		ownedByTenantGateway(route.OwnerReferences, tgw)
}

func ownedByTenantGateway(refs []metav1.OwnerReference, tgw *gatewayv1alpha1.TenantGateway) bool {
	for _, ref := range refs {
		if ref.UID == tgw.UID && ref.Controller != nil && *ref.Controller {
			return true
		}
	}
	return false
}

// reconcileGateway renders the Gateway and returns what the pass has left to
// do about node addresses, which is decided here because it picks the
// GatewayClass.
func (r *Reconciler) reconcileGateway(ctx context.Context, tgw *gatewayv1alpha1.TenantGateway, dynHostnames []string) (nodeAddressPlan, error) {
	logger := log.FromContext(ctx)
	childApexes, err := r.collectInheritingChildApexes(ctx, tgw)
	if err != nil {
		return nodeAddressPlan{}, fmt.Errorf("collect inheriting child apexes: %w", err)
	}
	desired, err := r.renderGateway(tgw, dynHostnames, childApexes)
	if err != nil {
		return nodeAddressPlan{}, fmt.Errorf("render Gateway: %w", err)
	}

	existing := &gatewayv1.Gateway{}
	getErr := r.Get(ctx, types.NamespacedName{Namespace: tgw.Namespace, Name: tgw.Name}, existing)
	live := existing
	if getErr != nil {
		live = nil
	}
	plan, err := r.planNodeAddresses(ctx, tgw, live, desired)
	if err != nil {
		return nodeAddressPlan{}, fmt.Errorf("plan node addresses: %w", err)
	}
	if plan.onClass {
		desired.Spec.GatewayClassName = nodeAddressesClass
	}

	switch {
	case apierrors.IsNotFound(getErr):
		if err := r.Create(ctx, desired); err != nil {
			return nodeAddressPlan{}, fmt.Errorf("create Gateway: %w", err)
		}
		logger.V(1).Info("created Gateway", "namespace", tgw.Namespace, "name", tgw.Name)
	case getErr != nil:
		return nodeAddressPlan{}, fmt.Errorf("get Gateway: %w", getErr)
	default:
		// Refuse to silently take over a Gateway that shares our
		// derived name but is not owned by this TenantGateway. An
		// operator (or another controller) may have created a
		// Gateway in this namespace with the same name; absent
		// this guard we'd overwrite its spec on first reconcile
		// and never establish the OwnerReference, leaving an
		// orphan that doesn't cascade-delete with the
		// TenantGateway.
		if !ownedByTenantGateway(existing.OwnerReferences, tgw) {
			return nodeAddressPlan{}, fmt.Errorf("gateway %s/%s exists but is not owned by TenantGateway %s; refusing to take over (delete it manually if you want the controller to manage this Gateway)", tgw.Namespace, tgw.Name, tgw.Name)
		}
		// Merge labels: keep keys other actors (Cilium operator,
		// kubectl label, future controllers) wrote, only add /
		// overwrite the keys this controller owns. Wholesale
		// replacement would clobber a Gateway's accumulated label
		// set on every reconcile.
		mergedLabels := mergeLabels(existing.Labels, desired.Labels)
		// Idempotency guard: skip Update when nothing changed.
		// Without this, every reconcile bumps ResourceVersion,
		// the Owns(Gateway) watch fires, the parent re-enqueues,
		// and the controller hot-loops indefinitely.
		if equality.Semantic.DeepEqual(existing.Spec, desired.Spec) &&
			labelsEqual(existing.Labels, mergedLabels) {
			return plan, nil
		}
		existing.Spec = desired.Spec
		existing.Labels = mergedLabels
		if err := r.Update(ctx, existing); err != nil {
			return nodeAddressPlan{}, fmt.Errorf("update Gateway: %w", err)
		}
		logger.V(1).Info("updated Gateway", "namespace", tgw.Namespace, "name", tgw.Name)
	}
	return plan, nil
}

// mergeLabels overlays controller-owned labels onto the existing set,
// preserving foreign keys.
func mergeLabels(existing, desired map[string]string) map[string]string {
	out := make(map[string]string, len(existing)+len(desired))
	maps.Copy(out, existing)
	maps.Copy(out, desired)
	return out
}

func labelsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		if vb, ok := b[k]; !ok || va != vb {
			return false
		}
	}
	return true
}

func (r *Reconciler) reconcileIssuer(ctx context.Context, tgw *gatewayv1alpha1.TenantGateway) error {
	logger := log.FromContext(ctx)

	if tgw.Spec.CertMode == gatewayv1alpha1.CertModeExistingSecret || tgw.Spec.CertMode == gatewayv1alpha1.CertModeEdge {
		// existingSecret references an operator-supplied Secret and edge
		// has TLS terminated upstream; neither mints an ACME Issuer.
		// Delete any owned Issuer left from a previous http01/dns01
		// phase so the mode switch doesn't leak ACME machinery. Same
		// ownership-guarded cleanup contract as
		// reconcileWildcardCertificate's HTTP-01 branch.
		stale := &cmv1.Issuer{}
		err := r.Get(ctx, types.NamespacedName{Namespace: tgw.Namespace, Name: gatewayIssuerName(tgw)}, stale)
		if apierrors.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("get Issuer for cleanup: %w", err)
		}
		if !ownedByTenantGateway(stale.OwnerReferences, tgw) {
			return nil
		}
		if err := r.Delete(ctx, stale); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("delete stale Issuer %s: %w", stale.Name, err)
		}
		logger.V(1).Info("deleted stale Issuer after switch to a mode without ACME", "name", stale.Name)
		return nil
	}

	desired, err := r.renderIssuer(tgw)
	if err != nil {
		return fmt.Errorf("render Issuer: %w", err)
	}

	existing := &cmv1.Issuer{}
	getErr := r.Get(ctx, types.NamespacedName{Namespace: tgw.Namespace, Name: gatewayIssuerName(tgw)}, existing)
	switch {
	case apierrors.IsNotFound(getErr):
		if err := r.Create(ctx, desired); err != nil {
			return fmt.Errorf("create Issuer: %w", err)
		}
		logger.V(1).Info("created Issuer", "namespace", tgw.Namespace, "name", desired.Name)
	case getErr != nil:
		return fmt.Errorf("get Issuer: %w", getErr)
	default:
		// Same takeover-guard contract as reconcileGateway /
		// reconcileHTTPToHTTPSRedirect: refuse to mutate a
		// pre-existing Issuer that shares our derived name but
		// carries no OwnerReference back to this TenantGateway.
		// Without this, an operator-pinned Issuer (e.g. for a
		// private CA) gets silently re-issued from our ACME
		// account on the next reconcile.
		if !ownedByTenantGateway(existing.OwnerReferences, tgw) {
			return fmt.Errorf("issuer %s/%s exists but is not owned by TenantGateway %s; refusing to take over (delete it manually if you want the controller to manage this Issuer)", tgw.Namespace, desired.Name, tgw.Name)
		}
		if equality.Semantic.DeepEqual(existing.Spec, desired.Spec) {
			return nil
		}
		existing.Spec = desired.Spec
		if err := r.Update(ctx, existing); err != nil {
			return fmt.Errorf("update Issuer: %w", err)
		}
		logger.V(1).Info("updated Issuer", "namespace", tgw.Namespace, "name", desired.Name)
	}
	return nil
}

// reconcileACMEListenerSet keeps the ListenerSet the ClusterIssuer's
// solver publishes challenges on, for as long as there is a
// ClusterIssuer: in http01 only.
func (r *Reconciler) reconcileACMEListenerSet(ctx context.Context, tgw *gatewayv1alpha1.TenantGateway) error {
	logger := log.FromContext(ctx)
	key := types.NamespacedName{Namespace: tgw.Namespace, Name: acmeListenerSetName(tgw)}
	existing := &gatewayv1.ListenerSet{}
	getErr := r.Get(ctx, key, existing)
	if getErr != nil && !apierrors.IsNotFound(getErr) {
		return fmt.Errorf("get ACME ListenerSet: %w", getErr)
	}
	found := getErr == nil
	owned := found && ownedByTenantGateway(existing.OwnerReferences, tgw)

	if !solvesHTTP01(tgw) {
		if !owned {
			return nil
		}
		if err := r.Delete(ctx, existing); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("delete stale ACME ListenerSet %s: %w", key, err)
		}
		logger.V(1).Info("deleted stale ACME ListenerSet", "namespace", key.Namespace, "name", key.Name)
		return nil
	}

	childApexes, err := r.collectInheritingChildApexes(ctx, tgw)
	if err != nil {
		return fmt.Errorf("collect inheriting child apexes: %w", err)
	}
	desired, err := r.renderACMEListenerSet(tgw, childApexes)
	if err != nil {
		return fmt.Errorf("render ACME ListenerSet: %w", err)
	}
	if !found {
		if err := r.Create(ctx, desired); err != nil {
			return fmt.Errorf("create ACME ListenerSet: %w", err)
		}
		logger.V(1).Info("created ACME ListenerSet", "namespace", key.Namespace, "name", key.Name)
		return nil
	}
	// Same takeover guard as reconcileGateway.
	if !owned {
		return fmt.Errorf("listenerset %s exists but is not owned by TenantGateway %s; refusing to take over (delete it manually if you want the controller to manage this ListenerSet)", key, tgw.Name)
	}
	if equality.Semantic.DeepEqual(existing.Spec, desired.Spec) {
		return nil
	}
	existing.Spec = desired.Spec
	if err := r.Update(ctx, existing); err != nil {
		return fmt.Errorf("update ACME ListenerSet: %w", err)
	}
	logger.V(1).Info("updated ACME ListenerSet", "namespace", key.Namespace, "name", key.Name)
	return nil
}

// clusterIssuerBelongsTo reports whether issuer was rendered for the
// TenantGateway key names. The labels stand in for the owner reference
// a cluster-scoped object cannot have.
func clusterIssuerBelongsTo(issuer *cmv1.ClusterIssuer, key types.NamespacedName) bool {
	return issuer.Labels[cozystackManagedByLabel] == cozystackManagedByValue &&
		issuer.Labels[cozystackGatewayKey] == key.Namespace &&
		issuer.Labels[cozystackTenantGatewayKey] == key.Name
}

// reconcileClusterIssuer keeps the ClusterIssuer that Certificates in
// the namespaces attached to this Gateway are issued from.
//
// HTTP-01 only. In dns01 the solver reads its provider credentials from
// a Secret, which a ClusterIssuer looks up in cert-manager's cluster
// resource namespace rather than in the tenant's, and the other modes
// issue nothing.
func (r *Reconciler) reconcileClusterIssuer(ctx context.Context, tgw *gatewayv1alpha1.TenantGateway) error {
	logger := log.FromContext(ctx)
	key := client.ObjectKeyFromObject(tgw)
	if !solvesHTTP01(tgw) {
		return r.deleteClusterIssuer(ctx, key)
	}

	desired, err := renderClusterIssuer(tgw)
	if err != nil {
		return fmt.Errorf("render ClusterIssuer: %w", err)
	}
	existing := &cmv1.ClusterIssuer{}
	getErr := r.Get(ctx, types.NamespacedName{Name: desired.Name}, existing)
	switch {
	case apierrors.IsNotFound(getErr):
		if err := r.Create(ctx, desired); err != nil {
			return fmt.Errorf("create ClusterIssuer: %w", err)
		}
		logger.V(1).Info("created ClusterIssuer", "name", desired.Name)
	case getErr != nil:
		return fmt.Errorf("get ClusterIssuer: %w", getErr)
	default:
		// Same takeover guard as reconcileIssuer. It is also what a
		// second TenantGateway in one namespace meets, since the name
		// is derived from the namespace alone.
		if !clusterIssuerBelongsTo(existing, key) {
			return fmt.Errorf("clusterissuer %s exists but does not belong to TenantGateway %s; refusing to take over (delete it manually if you want the controller to manage this ClusterIssuer)", desired.Name, key)
		}
		if equality.Semantic.DeepEqual(existing.Spec, desired.Spec) {
			return nil
		}
		existing.Spec = desired.Spec
		if err := r.Update(ctx, existing); err != nil {
			return fmt.Errorf("update ClusterIssuer: %w", err)
		}
		logger.V(1).Info("updated ClusterIssuer", "name", desired.Name)
	}
	return nil
}

// deleteClusterIssuer removes the ClusterIssuer rendered for the
// TenantGateway key names, and leaves one of that name that belongs to
// anything else.
func (r *Reconciler) deleteClusterIssuer(ctx context.Context, key types.NamespacedName) error {
	stale := &cmv1.ClusterIssuer{}
	if err := r.Get(ctx, types.NamespacedName{Name: clusterIssuerName(key.Namespace)}, stale); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("get ClusterIssuer for cleanup: %w", err)
	}
	if !clusterIssuerBelongsTo(stale, key) {
		return nil
	}
	if err := r.Delete(ctx, stale); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete stale ClusterIssuer %s: %w", stale.Name, err)
	}
	log.FromContext(ctx).V(1).Info("deleted stale ClusterIssuer", "name", stale.Name)
	return nil
}

func (r *Reconciler) reconcileWildcardCertificate(ctx context.Context, tgw *gatewayv1alpha1.TenantGateway) error {
	logger := log.FromContext(ctx)

	if tgw.Spec.CertMode != gatewayv1alpha1.CertModeDNS01 {
		// Only DNS-01 mints a wildcard Certificate, so in every other
		// mode that object must not exist — existingSecret references
		// an operator-supplied Secret without one. Delete a stale
		// Certificate left over from a previous DNS-01 reconcile so a
		// mode toggle doesn't leak them.
		stale := &cmv1.Certificate{}
		err := r.Get(ctx, types.NamespacedName{Namespace: tgw.Namespace, Name: gatewayCertificateName(tgw)}, stale)
		if apierrors.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("get wildcard Certificate for cleanup: %w", err)
		}
		if !ownedByTenantGateway(stale.OwnerReferences, tgw) {
			return nil
		}
		if err := r.Delete(ctx, stale); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("delete stale wildcard Certificate %s: %w", stale.Name, err)
		}
		logger.V(1).Info("deleted stale wildcard Certificate after switch away from DNS-01", "name", stale.Name)
		return nil
	}
	childApexes, err := r.collectInheritingChildApexes(ctx, tgw)
	if err != nil {
		return fmt.Errorf("collect inheriting child apexes: %w", err)
	}
	desired, err := r.renderWildcardCertificate(tgw, childApexes)
	if err != nil {
		return fmt.Errorf("render Certificate: %w", err)
	}

	existing := &cmv1.Certificate{}
	getErr := r.Get(ctx, types.NamespacedName{Namespace: tgw.Namespace, Name: desired.Name}, existing)
	switch {
	case apierrors.IsNotFound(getErr):
		if err := r.Create(ctx, desired); err != nil {
			return fmt.Errorf("create Certificate: %w", err)
		}
		logger.V(1).Info("created Certificate", "namespace", tgw.Namespace, "name", desired.Name)
	case getErr != nil:
		return fmt.Errorf("get Certificate: %w", getErr)
	default:
		// Same takeover-guard as reconcileIssuer: refuse to mutate
		// a pre-existing wildcard Certificate that shares our
		// derived name but is not owned. Operator-pinned certs
		// (e.g. wildcards from an internal CA) would otherwise get
		// silently re-issued from our Issuer on the next reconcile.
		if !ownedByTenantGateway(existing.OwnerReferences, tgw) {
			return fmt.Errorf("certificate %s/%s exists but is not owned by TenantGateway %s; refusing to take over (delete it manually if you want the controller to manage this Certificate)", tgw.Namespace, desired.Name, tgw.Name)
		}
		if equality.Semantic.DeepEqual(existing.Spec, desired.Spec) {
			return nil
		}
		existing.Spec = desired.Spec
		if err := r.Update(ctx, existing); err != nil {
			return fmt.Errorf("update Certificate: %w", err)
		}
		logger.V(1).Info("updated Certificate", "namespace", tgw.Namespace, "name", desired.Name)
	}
	return nil
}

// renderGateway builds the Gateway resource that should exist for the
// given TenantGateway. The result is owned by the TenantGateway via
// controllerutil.SetControllerReference so cascade delete works.
//
// dynHostnames is the deduplicated list of hostnames owned by an
// HTTPRoute attached to this Gateway. In HTTP-01 mode each becomes an
// HTTPS listener with its own per-listener cert. In DNS-01 mode
// dynHostnames is expected to be empty (collector returns nothing) —
// the wildcard listener handles all subdomains. Hostnames owned by a
// TLSRoute are excluded upstream in runReconcileSteps: they belong to a
// passthrough listener, which terminates nothing and needs no cert.
//
// Every listener is gated by a namespace selector, but not the same
// one. The port-80 listener pins an unspoofable
// kubernetes.io/metadata.name In [...] list naming the tenant
// namespace and the ACME challenge namespace, and the native-port
// listeners from tlsPassthroughListeners pin the same label naming the
// tenant namespace alone. The HTTPS-terminate and port-443 passthrough
// listeners select on namespace.cozystack.io/gateway, which the controller
// stamps on the tenant namespace and on each
// TenantGateway.Spec.AttachedNamespaces entry (cozy-* platform
// namespaces), and which the tenant chart also stamps on every
// inheriting child tenant namespace — so the attach set is the whole
// inheriting subtree, not just the tenant plus the admin list. This is
// Layer 1 of the security model documented in
// packages/extra/gateway/README.md.
func (r *Reconciler) renderGateway(tgw *gatewayv1alpha1.TenantGateway, dynHostnames []string, childApexes []string) (*gatewayv1.Gateway, error) {
	// This function does not render from a spec it has not judged, which
	// is a property of the function rather than of any one caller: the
	// object it produces is refused wholesale by the apiserver when a
	// single composed value is malformed, so returning a Gateway built
	// from an unchecked spec has no safe reading. The reconcile path
	// judges the same spec earlier, for a different reason given there.
	// Cert mode first, because it refuses the field outright and a
	// hostname or port error inside it then decides nothing.
	if err := validatePassthroughListenerCertMode(tgw.Spec.TLSPassthroughListeners, tgw.Spec.CertMode); err != nil {
		return nil, err
	}
	if err := validateTLSPassthroughListeners(tgw.Spec.TLSPassthroughListeners, renderedPassthroughServices(tgw), tgw.Spec.Apex); err != nil {
		return nil, err
	}
	allowedRoutes := buildAllowedRoutes(tgw)
	httpAllowedRoutes := buildHTTPListenerAllowedRoutes(tgw)
	listeners := []gatewayv1.Listener{}
	// The hostname-less :80 listener carries the ACME HTTP-01 challenge
	// route and the http->https redirect, neither of which exists in edge
	// mode, where it would only be a catch-all admitting any hostname.
	// Leaving it out also keeps a hostname-pinned listener at index 0,
	// which is what Cilium's first-listener-wins namespace check read
	// before 1.19.6 (cilium#42159, fixed by cilium#45693): with the narrow
	// :80 selector first, an inheriting tenant's route attached to no
	// listener at all.
	if tgw.Spec.CertMode != gatewayv1alpha1.CertModeEdge {
		listeners = append(listeners, gatewayv1.Listener{
			Name:          httpListenerName,
			Port:          httpListenerPort,
			Protocol:      gatewayv1.HTTPProtocolType,
			AllowedRoutes: httpAllowedRoutes,
		})
	}

	// All port-443 listeners (HTTPS-terminate and TLS-passthrough) share
	// the same kinds set so that Cilium does not collapse them into a
	// single listener (cilium#45559: divergent allowedRoutes.kinds on the
	// same port triggers listener merging that drops HTTPRoutes). That
	// constraint governs only that the sets match each other, so the
	// contents are a least-privilege choice: nothing the platform ships
	// needs gRPC, TCP or UDP routing on port 443, so those three kinds
	// stay out of the set.
	//
	// Built per listener rather than cloned from one value. A clone
	// gives each listener its own slice header while the elements go on
	// sharing one *Group each, so narrowing a single listener's kinds
	// later would still reach across all of them — the same hazard the
	// clone was added to remove, one level down.
	port443Kinds := func() []gatewayv1.RouteGroupKind {
		return []gatewayv1.RouteGroupKind{
			{Group: ptrGroup(gatewayv1.GroupName), Kind: "HTTPRoute"},
			{Group: ptrGroup(gatewayv1.GroupName), Kind: "TLSRoute"},
		}
	}
	httpsAllowedRoutes := allowedRoutes.DeepCopy()
	httpsAllowedRoutes.Kinds = port443Kinds()

	switch tgw.Spec.CertMode {
	case gatewayv1alpha1.CertModeEdge:
		// TLS ends at the class provider's edge, so the apex, its
		// wildcard and every inheriting child apex are plain HTTP
		// listeners: same hostnames and the same label-based
		// allowedRoutes as the HTTPS listeners of the other modes, so
		// app HTTPRoutes attach by hostname unchanged, but no
		// certificateRefs. HTTPRoute only: TLSRoute has nothing to
		// carry it, and GRPCRoute stays out for parity with the HTTPS
		// listeners. TLS-passthrough listeners are skipped below for
		// the same reason.
		edgeAllowedRoutes := allowedRoutes.DeepCopy()
		edgeAllowedRoutes.Kinds = []gatewayv1.RouteGroupKind{
			{Group: ptrGroup(gatewayv1.GroupName), Kind: "HTTPRoute"},
		}
		wildcardHost := gatewayv1.Hostname("*." + tgw.Spec.Apex)
		apexHost := gatewayv1.Hostname(tgw.Spec.Apex)
		listeners = append(listeners,
			gatewayv1.Listener{
				Name:          "edge",
				Port:          80,
				Protocol:      gatewayv1.HTTPProtocolType,
				Hostname:      &wildcardHost,
				AllowedRoutes: edgeAllowedRoutes.DeepCopy(),
			},
			gatewayv1.Listener{
				Name:          "edge-apex",
				Port:          80,
				Protocol:      gatewayv1.HTTPProtocolType,
				Hostname:      &apexHost,
				AllowedRoutes: edgeAllowedRoutes.DeepCopy(),
			},
		)
		// Same 2+N fan-out as the DNS-01 branch below, and the same
		// 64-listener Gateway API cap applies: an operator whose child
		// fan-out approaches it moves that subtree onto its own Gateway
		// with tenant.spec.gateway=true.
		for _, apex := range childApexes {
			childWildcard := gatewayv1.Hostname("*." + apex)
			listeners = append(listeners, gatewayv1.Listener{
				Name:          edgeChildListenerName(apex),
				Port:          80,
				Protocol:      gatewayv1.HTTPProtocolType,
				Hostname:      &childWildcard,
				AllowedRoutes: edgeAllowedRoutes.DeepCopy(),
			})
		}
	case gatewayv1alpha1.CertModeDNS01, gatewayv1alpha1.CertModeExistingSecret:
		// Both modes serve the apex and every subdomain off a single
		// wildcard cert. The only difference is the Secret name: DNS-01
		// mints it; existingSecret references the operator-supplied one.
		certName, err := wildcardListenerCertName(tgw)
		if err != nil {
			return nil, err
		}
		wildcardHost := gatewayv1.Hostname("*." + tgw.Spec.Apex)
		apexHost := gatewayv1.Hostname(tgw.Spec.Apex)
		listeners = append(listeners,
			gatewayv1.Listener{
				Name:     "https",
				Port:     443,
				Protocol: gatewayv1.HTTPSProtocolType,
				Hostname: &wildcardHost,
				TLS: &gatewayv1.ListenerTLSConfig{
					Mode: new(gatewayv1.TLSModeTerminate),
					CertificateRefs: []gatewayv1.SecretObjectReference{
						{Name: gatewayv1.ObjectName(certName)},
					},
				},
				AllowedRoutes: httpsAllowedRoutes.DeepCopy(),
			},
			gatewayv1.Listener{
				Name:     "https-apex",
				Port:     443,
				Protocol: gatewayv1.HTTPSProtocolType,
				Hostname: &apexHost,
				TLS: &gatewayv1.ListenerTLSConfig{
					Mode: new(gatewayv1.TLSModeTerminate),
					CertificateRefs: []gatewayv1.SecretObjectReference{
						{Name: gatewayv1.ObjectName(certName)},
					},
				},
				AllowedRoutes: httpsAllowedRoutes.DeepCopy(),
			},
		)
		// Per-child-apex wildcard listeners — every inheriting
		// tenant gets a `*.<child-apex>` listener so routes deeper
		// than the parent's single-label wildcard can attach. The
		// parent wildcard Certificate's SAN list (see
		// renderWildcardCertificate) covers the child apex too, so
		// these listeners reuse the same certName.
		//
		// One listener per child = up to 64 (Gateway API hard cap on
		// spec.listeners minus the http/https/https-apex slots) —
		// well past typical tenant fan-out. Operators near that limit
		// should switch their high-fanout subtree to its own Gateway
		// via tenant.spec.gateway=true.
		for _, apex := range childApexes {
			childWildcard := gatewayv1.Hostname("*." + apex)
			listeners = append(listeners, gatewayv1.Listener{
				Name:     childListenerName(apex),
				Port:     443,
				Protocol: gatewayv1.HTTPSProtocolType,
				Hostname: &childWildcard,
				TLS: &gatewayv1.ListenerTLSConfig{
					Mode: new(gatewayv1.TLSModeTerminate),
					CertificateRefs: []gatewayv1.SecretObjectReference{
						{Name: gatewayv1.ObjectName(certName)},
					},
				},
				AllowedRoutes: httpsAllowedRoutes.DeepCopy(),
			})
		}
	default:
		// HTTP-01 (default): per-app HTTPS listener per attached
		// HTTPRoute / TLSRoute hostname. Names + cert refs are
		// derived from the hostname's first label.
		for _, h := range dynHostnames {
			hostnameVal := gatewayv1.Hostname(h)
			listenerName := perListenerName(h)
			certName := perListenerCertName(tgw, h)
			listeners = append(listeners, gatewayv1.Listener{
				Name:     gatewayv1.SectionName(listenerName),
				Port:     httpsListenerPort,
				Protocol: gatewayv1.HTTPSProtocolType,
				Hostname: &hostnameVal,
				TLS: &gatewayv1.ListenerTLSConfig{
					Mode: new(gatewayv1.TLSModeTerminate),
					CertificateRefs: []gatewayv1.SecretObjectReference{
						{Name: gatewayv1.ObjectName(certName)},
					},
				},
				AllowedRoutes: httpsAllowedRoutes.DeepCopy(),
			})
		}
	}

	// TLS-passthrough listeners. One per service in
	// Spec.TLSPassthroughServices, named "tls-<service>", hostname
	// "<service>.<apex>", port 443, mode Passthrough. AllowedRoutes use
	// the same port443Kinds set as the HTTPS-terminate listeners above so
	// that Cilium does not collapse all port-443 listeners together
	// (cilium#45559). In practice only TLSRoute attaches to a Passthrough
	// listener, but listing HTTPRoute here is harmless — Gateway API
	// rejects any HTTPRoute that references a Passthrough sectionName.
	// NOTE: each tls-<svc> listener surfaces
	// ResolvedRefs=False/InvalidRouteKinds on the raw Gateway object,
	// because it lists a kind its own protocol does not support
	// (cosmetic — Accepted, Programmed, traffic, and TenantGateway
	// readiness are all unaffected). That condition is set by
	// setListenerStatus, a different path from the route-side check
	// cilium#45693 fixes, and that fix lands in v1.19.6 rather than
	// waiting for 1.20. So the bump does not clear this one: it goes
	// when the uniform-kinds workaround on port 443 goes, which is a
	// separate cleanup.
	// The corresponding TLSRoute templates (cozystack-api, vm-exportproxy,
	// cdi-uploadproxy) attach to these listeners by sectionName.
	for _, svc := range renderedPassthroughServices(tgw) {
		host := gatewayv1.Hostname(svc + "." + tgw.Spec.Apex)
		passthroughAllowed := allowedRoutes.DeepCopy()
		passthroughAllowed.Kinds = port443Kinds()
		listeners = append(listeners, gatewayv1.Listener{
			Name:     gatewayv1.SectionName(passthroughListenerPrefix + svc),
			Port:     443,
			Protocol: gatewayv1.TLSProtocolType,
			Hostname: &host,
			TLS: &gatewayv1.ListenerTLSConfig{
				Mode: new(gatewayv1.TLSModePassthrough),
			},
			AllowedRoutes: passthroughAllowed,
		})
	}

	// Layer-4 TLS-passthrough listeners. One
	// "tls-<name>" listener per entry in Spec.TLSPassthroughListeners,
	// on the entry's native Port, mode Passthrough, matching the
	// entry's per-engine SNI Hostname, rendered alongside the port-443
	// terminate listeners. What may attach is left to the protocol
	// rather than declared, for the reason on Kinds below. A dedicated
	// (port, SNI) pair still yields exactly one Envoy filter chain that
	// SNI-routes to the attaching TLSRoute's backend. No engine is wired here: the
	// TLSRoute, certificate, and CA plumbing land in later phases.
	for _, pl := range tgw.Spec.TLSPassthroughListeners {
		host := gatewayv1.Hostname(pl.Hostname)
		// Own namespace only, by the label kube-apiserver writes, and
		// not the gateway label the :443 listeners select on. That
		// label is stamped on every inheriting child tenant namespace,
		// so reusing it would put a native database port within reach
		// of the whole subtree. Narrowing costs nothing while no chart
		// value exposes this field; once something depends on the wide
		// form, narrowing becomes a behaviour change instead.
		// Kinds is left unset because the protocol already says
		// TLSRoute. Before v1.19.6, CheckGatewayRouteKindAllowed applied
		// a listener's declared kinds to every route on the Gateway, so
		// declaring TLSRoute here would have rejected every HTTPRoute.
		// From that release it judges a route against the listener its
		// sectionName or port names alone.
		// What an unset Kinds opens is bounded by the implementation
		// rather than by the spec: Gateway API leaves the
		// protocol-to-kind mapping to it, and the conventional table
		// pairs TLS with TCPRoute as well as TLSRoute. Cilium maps the
		// TLS protocol to TLSRoute alone (getSupportedRouteKinds in
		// operator/pkg/gateway-api/helpers.go, v1.20.2), so TLSRoute is
		// what a TLS listener admits, and the listener pins
		// kubernetes.io/metadata.name to the publishing tenant
		// regardless.
		passthroughAllowed := allowedRoutesFromValues([]string{tgw.Namespace})
		listeners = append(listeners, gatewayv1.Listener{
			Name:     gatewayv1.SectionName(passthroughListenerPrefix + pl.Name),
			Port:     gatewayv1.PortNumber(pl.Port),
			Protocol: gatewayv1.TLSProtocolType,
			Hostname: &host,
			TLS: &gatewayv1.ListenerTLSConfig{
				Mode: new(gatewayv1.TLSModePassthrough),
			},
			AllowedRoutes: passthroughAllowed,
		})
	}

	applyTLSOptions(listeners, tgw.Spec.TLSOptions)

	className := gatewayClassName(tgw)

	// Gateway API caps spec.listeners at 64 and rejects the object
	// wholesale past that — every app's HTTPS listener included. No
	// single field can prevent it, because the total is the sum of
	// published hostnames, passthrough services and passthrough
	// listeners, and each is bounded on its own. Catch the sum here so
	// the tenant gets a named budget on TenantGateway status instead of
	// an admission error on a Gateway they do not manage.
	if len(listeners) > maxGatewayListeners {
		return nil, fmt.Errorf(
			"gateway would have %d listeners, over the Gateway API cap of %d: reduce published hostnames, tlsPassthroughServices, or tlsPassthroughListeners (dns01 cert mode collapses per-hostname listeners into one wildcard listener)",
			len(listeners), maxGatewayListeners)
	}

	gw := &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{
			Name:      tgw.Name,
			Namespace: tgw.Namespace,
			Labels: map[string]string{
				cozystackGatewayKey:     tgw.Namespace,
				cozystackManagedByLabel: cozystackManagedByValue,
			},
		},
		Spec: gatewayv1.GatewaySpec{
			GatewayClassName: gatewayv1.ObjectName(className),
			Listeners:        listeners,
			AllowedListeners: buildAllowedListeners(tgw),
		},
	}
	if err := controllerutil.SetControllerReference(tgw, gw, r.Scheme); err != nil {
		return nil, err
	}
	return gw, nil
}

// collectInheritingChildApexes returns the deduplicated, sorted
// list of apex hostnames from tenant namespaces that inherit this
// Gateway's publishing layer. A namespace counts as inheriting when
// it carries namespace.cozystack.io/gateway = <tgw.Namespace> AND
// is not the Gateway's own namespace AND has a non-empty
// namespace.cozystack.io/host label.
//
// Used by reconcileWildcardCertificate to add child apex SANs to
// the parent's DNS-01 wildcard Certificate (parent's *.<apex>
// covers a single label, so harbor.alice.example.com — two labels
// past alice.example.org — needs its own *.alice.example.org SAN).
//
// Apexes equal to tgw.Spec.Apex are filtered (defensive against a
// mis-labelled namespace duplicating the parent apex in the SAN
// list — cert-manager rejects duplicates).
func (r *Reconciler) collectInheritingChildApexes(ctx context.Context, tgw *gatewayv1alpha1.TenantGateway) ([]string, error) {
	list := &corev1.NamespaceList{}
	selector := labels.SelectorFromSet(labels.Set{namespaceGatewayLabel: tgw.Namespace})
	if err := r.List(ctx, list, client.MatchingLabelsSelector{Selector: selector}); err != nil {
		return nil, fmt.Errorf("list namespaces by gateway label: %w", err)
	}
	seen := map[string]struct{}{tgw.Spec.Apex: {}}
	apexes := []string{}
	for i := range list.Items {
		nsObj := &list.Items[i]
		if nsObj.Name == tgw.Namespace {
			continue
		}
		host := nsObj.Labels[namespaceHostLabel]
		if host == "" {
			continue
		}
		if _, dup := seen[host]; dup {
			continue
		}
		seen[host] = struct{}{}
		apexes = append(apexes, host)
	}
	sort.Strings(apexes)
	return apexes, nil
}

// ensureNamespaceLabels reconciles namespace.cozystack.io/gateway
// labels on every namespace that should attach to this Gateway:
// the TenantGateway's own namespace plus tgw.Spec.AttachedNamespaces.
// Tracks its writes via the cozystack.io/gateway-attached-by
// annotation so Helm-owned labels on tenant namespaces (written by
// apps/tenant chart's namespace.yaml during inheritance) are never
// stripped.
//
// GC: every reconcile lists namespaces carrying the annotation
// pointing at this TGW and removes both label and annotation from
// those no longer in the expected set. This keeps an admin-side
// revoke of a Package's gateway.attachedNamespaces effective
// without a separate cleanup step.
func (r *Reconciler) ensureNamespaceLabels(ctx context.Context, tgw *gatewayv1alpha1.TenantGateway) error {
	expected := map[string]struct{}{tgw.Namespace: {}}
	for _, ns := range tgw.Spec.AttachedNamespaces {
		if ns != "" {
			expected[ns] = struct{}{}
		}
	}

	for ns := range expected {
		if err := r.patchNamespaceGatewayLabel(ctx, ns, tgw.Namespace); err != nil {
			return fmt.Errorf("label namespace %s: %w", ns, err)
		}
	}

	// GC pass.
	list := &corev1.NamespaceList{}
	if err := r.List(ctx, list); err != nil {
		return fmt.Errorf("list namespaces for label GC: %w", err)
	}
	for i := range list.Items {
		nsObj := &list.Items[i]
		if nsObj.Annotations[namespaceGatewayManagedByAnnotation] != tgw.Namespace {
			// Either un-annotated (Helm-owned label, leave alone)
			// or annotated by a different TGW (also leave alone).
			continue
		}
		if _, ok := expected[nsObj.Name]; ok {
			continue
		}
		if err := r.stripNamespaceGatewayLabel(ctx, nsObj.Name); err != nil {
			return fmt.Errorf("strip stale label from %s: %w", nsObj.Name, err)
		}
	}
	return nil
}

// patchNamespaceGatewayLabel sets the namespace.cozystack.io/gateway
// label and the controller-ownership annotation. Missing namespace
// is not fatal — Flux may not have created the cozy-* namespace yet,
// and the next reconcile will retry once it exists.
func (r *Reconciler) patchNamespaceGatewayLabel(ctx context.Context, name, ownerNamespace string) error {
	ns := &corev1.Namespace{}
	if err := r.Get(ctx, types.NamespacedName{Name: name}, ns); err != nil {
		return client.IgnoreNotFound(err)
	}
	before := ns.DeepCopy()
	if ns.Labels == nil {
		ns.Labels = map[string]string{}
	}
	ns.Labels[namespaceGatewayLabel] = ownerNamespace
	if ns.Annotations == nil {
		ns.Annotations = map[string]string{}
	}
	ns.Annotations[namespaceGatewayManagedByAnnotation] = ownerNamespace
	if equality.Semantic.DeepEqual(before.Labels, ns.Labels) && equality.Semantic.DeepEqual(before.Annotations, ns.Annotations) {
		return nil
	}
	return r.Patch(ctx, ns, client.MergeFrom(before))
}

// stripNamespaceGatewayLabel removes both the gateway-attach label
// and the ownership annotation. Used by the GC pass when a
// namespace falls out of tgw.Spec.AttachedNamespaces.
func (r *Reconciler) stripNamespaceGatewayLabel(ctx context.Context, name string) error {
	ns := &corev1.Namespace{}
	if err := r.Get(ctx, types.NamespacedName{Name: name}, ns); err != nil {
		return client.IgnoreNotFound(err)
	}
	before := ns.DeepCopy()
	delete(ns.Labels, namespaceGatewayLabel)
	delete(ns.Annotations, namespaceGatewayManagedByAnnotation)
	if equality.Semantic.DeepEqual(before.Labels, ns.Labels) && equality.Semantic.DeepEqual(before.Annotations, ns.Annotations) {
		return nil
	}
	return r.Patch(ctx, ns, client.MergeFrom(before))
}

// SetupWithManager wires the Reconciler into the controller manager
// with For (TenantGateway as primary), Owns (Gateway, ListenerSet,
// HTTPRoute, Certificate and Issuer as owned children), Watches against HTTPRoute
// and TLSRoute so route additions in attached namespaces re-trigger
// reconciliation of the parent TenantGateway, a Watch against
// GatewayClass so a class that changes its supportedFeatures re-judges
// the TenantGateways on it, a Watch against ClusterIssuer in place
// of the Owns its missing owner reference rules out, and Watches against
// the ListenerSets of applications and the Certificates in their
// namespaces, and against Service and the platform values Secret, which
// between them decide whether the publishing Gateway may have the node
// addresses. The status of a ListenerSet decides nothing here and is
// rewritten often, hence the predicate.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("tenantgateway-controller").
		For(&gatewayv1alpha1.TenantGateway{}).
		Owns(&gatewayv1.Gateway{}).
		Owns(&gatewayv1.ListenerSet{}).
		Owns(&gatewayv1.HTTPRoute{}).
		Owns(&cmv1.Certificate{}).
		Owns(&cmv1.Issuer{}).
		Watches(
			&gatewayv1.HTTPRoute{},
			r.routeToTenantGateway(),
		).
		Watches(
			&gatewayv1.TLSRoute{},
			r.routeToTenantGateway(),
		).
		Watches(
			&gatewayv1.GatewayClass{},
			handler.EnqueueRequestsFromMapFunc(r.mapGatewayClassToTenantGateways),
		).
		Watches(
			&cmv1.ClusterIssuer{},
			handler.EnqueueRequestsFromMapFunc(mapClusterIssuerToTenantGateway),
		).
		Watches(
			&gatewayv1.ListenerSet{},
			handler.EnqueueRequestsFromMapFunc(mapListenerSetToTenantGateway),
			builder.WithPredicates(predicate.Or(predicate.GenerationChangedPredicate{}, predicate.LabelChangedPredicate{})),
		).
		Watches(
			&cmv1.Certificate{},
			handler.EnqueueRequestsFromMapFunc(r.mapCertificateToTenantGateways),
		).
		Watches(
			&corev1.Service{},
			handler.EnqueueRequestsFromMapFunc(r.mapServiceToTenantGateways),
		).
		Watches(
			&corev1.Secret{},
			handler.EnqueueRequestsFromMapFunc(r.mapPlatformValuesToTenantGateways),
		).
		Complete(r)
}

// applyTLSOptions copies opts into tls.options of every TLS-terminate
// listener. Passthrough listeners are skipped: the Gateway does not
// terminate TLS there, so termination options have nothing to apply to.
func applyTLSOptions(listeners []gatewayv1.Listener, opts map[string]string) {
	if len(opts) == 0 {
		return
	}
	for i := range listeners {
		tls := listeners[i].TLS
		if tls == nil || tls.Mode == nil || *tls.Mode != gatewayv1.TLSModeTerminate {
			continue
		}
		tls.Options = make(map[gatewayv1.AnnotationKey]gatewayv1.AnnotationValue, len(opts))
		for k, v := range opts {
			tls.Options[gatewayv1.AnnotationKey(k)] = gatewayv1.AnnotationValue(v)
		}
	}
}
