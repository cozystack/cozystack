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
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	cozyv1alpha1 "github.com/cozystack/cozystack/api/localsdn/v1alpha1"
)

// newPortClaimClient builds a client on a cluster that serves cozyplane's
// FloatingIP and PortClaim.
func newPortClaimClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	m := meta.NewDefaultRESTMapper(nil)
	m.Add(floatingIPGVK, meta.RESTScopeNamespace)
	m.Add(portClaimGVK, meta.RESTScopeNamespace)
	return fake.NewClientBuilder().
		WithScheme(newScheme(t)).
		WithRESTMapper(m).
		WithStatusSubresource(&cozyv1alpha1.EndpointAttachment{}).
		WithObjects(objs...).
		Build()
}

// portClaim is a PortClaim the way the VM chart renders it for application
// app: lineage labels, the VPC it sits in (none for the default network) and
// the addresses cozyplane has pinned to it.
func portClaim(name, app, vpc string, ips ...string) *unstructured.Unstructured {
	u := newPortClaim()
	u.SetNamespace(ns)
	u.SetName(name)
	u.SetLabels(appLabels("VMInstance", app))
	spec := map[string]interface{}{}
	if vpc != "" {
		spec["vpcRef"] = map[string]interface{}{"name": vpc}
	}
	u.Object["spec"] = spec
	if len(ips) > 0 {
		list := make([]interface{}, 0, len(ips))
		for _, ip := range ips {
			list = append(list, ip)
		}
		u.Object["status"] = map[string]interface{}{"ip": ips[0], "ips": list}
	}
	return u
}

// claimAttachment attaches the held address to a PortClaim of VM box.
func claimAttachment(name, uid, portClaimName string) *cozyv1alpha1.EndpointAttachment {
	ea := attachment(name, uid, "VMInstance", "box", "", cozyv1alpha1.LoadBalancerAttachment{
		ClaimName: "held", Method: cozyv1alpha1.ExposureMethodWholeIP,
	})
	ea.Spec.Endpoint.PortClaimRef = &cozyv1alpha1.LocalPortClaimReference{Name: portClaimName}
	return ea
}

func portClaimFixture(ea *cozyv1alpha1.EndpointAttachment, extra ...client.Object) []client.Object {
	return append([]client.Object{
		helmRelease("vm-instance-box", "hr-1", "VMInstance", "box"),
		claimObject("held", "public", "IPv4", true, "203.0.113.7"),
		classObject("public", ""),
		ea,
	}, extra...)
}

// TestPortClaimEndpointRefusals: nothing is bound for a PortClaim that does
// not exist, is not the application's, or that a FloatingIP cannot target.
func TestPortClaimEndpointRefusals(t *testing.T) {
	foreign := portClaim("box-foreign", "box", vpcName, vpcIP)
	_ = unstructured.SetNestedField(foreign.Object, "tenant-other", "spec", "vpcRef", "namespace")
	otherApp := portClaim("other", "other", vpcName, vpcIP)
	unlabelled := portClaim("bare", "box", vpcName, vpcIP)
	unlabelled.SetLabels(nil)

	tests := []struct {
		name     string
		ref      string
		claims   []client.Object
		noKind   bool
		condType string
		reason   string
		message  string
	}{
		{name: "the cluster serves no PortClaim", ref: "box", noKind: true,
			condType: cozyv1alpha1.ConditionResolved, reason: cozyv1alpha1.ReasonEndpointNotFound, message: "sdn.cozystack.io"},
		{name: "the PortClaim does not exist", ref: "box",
			condType: cozyv1alpha1.ConditionResolved, reason: cozyv1alpha1.ReasonEndpointNotFound, message: "PortClaim box not found"},
		{name: "the PortClaim belongs to another application", ref: "other", claims: []client.Object{otherApp},
			condType: cozyv1alpha1.ConditionResolved, reason: cozyv1alpha1.ReasonEndpointLineageMismatch, message: "PortClaim other"},
		{name: "the PortClaim carries no lineage labels", ref: "bare", claims: []client.Object{unlabelled},
			condType: cozyv1alpha1.ConditionResolved, reason: cozyv1alpha1.ReasonEndpointLineageMismatch, message: "PortClaim bare"},
		{name: "the PortClaim is on the default network", ref: "box", claims: []client.Object{portClaim("box", "box", "", "10.244.1.5")},
			condType: cozyv1alpha1.ConditionProvisioned, reason: cozyv1alpha1.ReasonPortClaimNotInVPC, message: "default network"},
		{name: "the PortClaim is in another namespace's VPC", ref: "box-foreign", claims: []client.Object{foreign},
			condType: cozyv1alpha1.ConditionProvisioned, reason: cozyv1alpha1.ReasonVPCNotInNamespace, message: "tenant-other/" + vpcName},
		{name: "the PortClaim has no address yet", ref: "box", claims: []client.Object{portClaim("box", "box", vpcName)},
			condType: cozyv1alpha1.ConditionProvisioned, reason: cozyv1alpha1.ReasonWaitingForVPCAddress, message: "PortClaim box"},
		{name: "the PortClaim has no address of the public address's family", ref: "box", claims: []client.Object{portClaim("box", "box", vpcName, "fd00::5")},
			condType: cozyv1alpha1.ConditionProvisioned, reason: cozyv1alpha1.ReasonWaitingForVPCAddress, message: "IPv4"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ea := claimAttachment("box-ip", "ea-1", tt.ref)
			objs := portClaimFixture(ea, tt.claims...)
			c := newPortClaimClient(t, objs...)
			if tt.noKind {
				c = newCozyplaneClient(t, objs...)
			}
			got := run(t, c, nil, ea)
			expectCondition(t, got, tt.condType, metav1.ConditionFalse, tt.reason)
			if msg := meta.FindStatusCondition(got.Status.Conditions, tt.condType).Message; !strings.Contains(msg, tt.message) {
				t.Fatalf("message %q does not name %q", msg, tt.message)
			}
			if n := len(ownedFloatingIPs(t, c, ea)); n != 0 {
				t.Fatalf("nothing may be bound, got %d FloatingIPs", n)
			}
			if n := len(renderedServices(t, c, ea)); n != 0 {
				t.Fatalf("no Service may be rendered, got %d", n)
			}
		})
	}
}

// TestPortClaimEndpointBindsFloatingIP: the claim says which VPC address the
// public one goes to, with no Service and no pod to read it from, so a VM
// that has not started yet is bound the same way.
func TestPortClaimEndpointBindsFloatingIP(t *testing.T) {
	ea := claimAttachment("box-ip", "ea-1", "box")
	c := newPortClaimClient(t, portClaimFixture(ea, portClaim("box", "box", vpcName, vpcIP))...)

	got := run(t, c, nil, ea)
	expectCondition(t, got, cozyv1alpha1.ConditionResolved, metav1.ConditionTrue, cozyv1alpha1.ReasonResolved)
	if n := len(renderedServices(t, c, ea)); n != 0 {
		t.Fatalf("a PortClaim endpoint must not get a Service, got %d", n)
	}
	fip := onlyFloatingIP(t, c, ea)
	if v, _, _ := unstructured.NestedString(fip.Object, "spec", "vpcRef", "name"); v != vpcName {
		t.Fatalf("vpcRef = %q, want %q", v, vpcName)
	}
	if v, _, _ := unstructured.NestedString(fip.Object, "spec", "target"); v != vpcIP {
		t.Fatalf("target = %q, want %q", v, vpcIP)
	}
	if v, _, _ := unstructured.NestedString(fip.Object, "spec", "addressClaimName"); v != "held" {
		t.Fatalf("addressClaimName = %q, want the attachment's claim", v)
	}
	expectCondition(t, got, cozyv1alpha1.ConditionProvisioned, metav1.ConditionFalse, cozyv1alpha1.ReasonFloatingIPNotReady)

	setFloatingIPStatus(t, c, fip, "Ready", "203.0.113.7")
	got = run(t, c, nil, ea)
	expectCondition(t, got, cozyv1alpha1.ConditionProvisioned, metav1.ConditionTrue, cozyv1alpha1.ReasonProvisioned)
	if got.Status.Phase != cozyv1alpha1.EndpointAttachmentAttached {
		t.Fatalf("phase = %s, want Attached", got.Status.Phase)
	}
}

// TestPortClaimEndpointsShareOneVM: a further address is a claim of its own,
// so each attachment of one VM binds a different VPC address and neither
// refuses the other.
func TestPortClaimEndpointsShareOneVM(t *testing.T) {
	first := claimAttachment("box-ip", "ea-1", "box")
	second := claimAttachment("box-ip-web", "ea-2", "box-web")
	second.Spec.LoadBalancer.ClaimName = "held-web"
	further := portClaim("box-web", "box", vpcName, "10.10.0.9")
	_ = unstructured.SetNestedField(further.Object, "box", "spec", "parentRef", "name")
	c := newPortClaimClient(t, portClaimFixture(first, second,
		claimObject("held-web", "public", "IPv4", true, "203.0.113.8"),
		portClaim("box", "box", vpcName, vpcIP), further)...)

	run(t, c, nil, first)
	run(t, c, nil, second)
	targets := map[string]string{}
	for _, ea := range []*cozyv1alpha1.EndpointAttachment{first, second} {
		fip := onlyFloatingIP(t, c, ea)
		targets[ea.Name], _, _ = unstructured.NestedString(fip.Object, "spec", "target")
	}
	if targets["box-ip"] != vpcIP || targets["box-ip-web"] != "10.10.0.9" {
		t.Fatalf("targets = %v, want each attachment on its own claim's address", targets)
	}
}

// TestPortClaimEndpointPicksTheFamily: a claim in a dual-stack VPC pins one
// address per family, and a FloatingIP wears one public address.
func TestPortClaimEndpointPicksTheFamily(t *testing.T) {
	ea := claimAttachment("box-ip", "ea-1", "box")
	c := newPortClaimClient(t,
		helmRelease("vm-instance-box", "hr-1", "VMInstance", "box"),
		claimObject("held", "public6", "IPv6", true, "2001:db8::7"),
		classObject("public6", ""),
		portClaim("box", "box", vpcName, vpcIP, "fd00::5"),
		ea)

	run(t, c, nil, ea)
	fip := onlyFloatingIP(t, c, ea)
	if v, _, _ := unstructured.NestedString(fip.Object, "spec", "target"); v != "fd00::5" {
		t.Fatalf("target = %q, want the claim's IPv6 address for an IPv6 public address", v)
	}
}

// TestPortClaimEndpointRepoints: naming another claim moves the binding and
// keeps the FloatingIP, so the public address is not released on the way.
func TestPortClaimEndpointRepoints(t *testing.T) {
	ea := claimAttachment("box-ip", "ea-1", "box")
	further := portClaim("box-web", "box", vpcName, "10.10.0.9")
	c := newPortClaimClient(t, portClaimFixture(ea, portClaim("box", "box", vpcName, vpcIP), further)...)
	run(t, c, nil, ea)
	before := onlyFloatingIP(t, c, ea)

	live := &cozyv1alpha1.EndpointAttachment{}
	if err := c.Get(context.TODO(), client.ObjectKeyFromObject(ea), live); err != nil {
		t.Fatal(err)
	}
	live.Spec.Endpoint.PortClaimRef.Name = "box-web"
	if err := c.Update(context.TODO(), live); err != nil {
		t.Fatal(err)
	}
	run(t, c, nil, ea)
	after := onlyFloatingIP(t, c, ea)
	if after.GetName() != before.GetName() {
		t.Fatalf("the FloatingIP was replaced (%s -> %s); the address must stay bound to one object", before.GetName(), after.GetName())
	}
	if v, _, _ := unstructured.NestedString(after.Object, "spec", "target"); v != "10.10.0.9" {
		t.Fatalf("target = %q, want the new claim's address", v)
	}
}

// TestPortClaimEndpointDetach: a claim that goes away after the address was
// bound takes the binding with it and leaves the address held.
func TestPortClaimEndpointDetach(t *testing.T) {
	ea := claimAttachment("box-ip", "ea-1", "box")
	pc := portClaim("box", "box", vpcName, vpcIP)
	c := newPortClaimClient(t, portClaimFixture(ea, pc)...)
	run(t, c, nil, ea)
	onlyFloatingIP(t, c, ea)

	if err := c.Delete(context.TODO(), pc); err != nil {
		t.Fatal(err)
	}
	got := run(t, c, nil, ea)
	if n := len(ownedFloatingIPs(t, c, ea)); n != 0 {
		t.Fatalf("the FloatingIP must be withdrawn with its claim, got %d", n)
	}
	if got.Status.Phase != cozyv1alpha1.EndpointAttachmentDetached {
		t.Fatalf("phase = %s, want Detached", got.Status.Phase)
	}
	if got.Status.ClaimName != "held" {
		t.Fatalf("the address must stay held by its IPAddressClaim, status = %+v", got.Status)
	}
}

// TestPortClaimEnqueuesItsAttachments: the claim's address appears when the
// VM first starts, and nothing else carries that to the attachment.
func TestPortClaimEnqueuesItsAttachments(t *testing.T) {
	ea := claimAttachment("box-ip", "ea-1", "box")
	other := claimAttachment("box-ip-web", "ea-2", "box-web")
	byService := attachment("db", "ea-3", "Postgres", "db", "postgres-db-rw", cozyv1alpha1.LoadBalancerAttachment{})
	c := fake.NewClientBuilder().WithScheme(newScheme(t)).
		WithIndex(&cozyv1alpha1.EndpointAttachment{}, indexPortClaim, portClaimIndexer).
		WithObjects(ea, other, byService).Build()
	r := &Reconciler{Client: c}

	reqs := r.mapPortClaim(context.TODO(), portClaim("box", "box", vpcName, vpcIP))
	if len(reqs) != 1 || reqs[0].Name != "box-ip" {
		t.Fatalf("requests = %v, want only the attachment naming the claim", reqs)
	}
}

// TestPortClaimWithoutAddressDropsItsBinding: a claim recreated under the
// same name holds no address until a pod binds it, and the one the old claim
// held is back in the VPC's pool. The binding to it must go, or the public
// address follows whichever VM is given that address next.
func TestPortClaimWithoutAddressDropsItsBinding(t *testing.T) {
	ea := claimAttachment("box-ip", "ea-1", "box")
	pc := portClaim("box", "box", vpcName, vpcIP)
	c := newPortClaimClient(t, portClaimFixture(ea, pc)...)
	run(t, c, nil, ea)
	setFloatingIPStatus(t, c, onlyFloatingIP(t, c, ea), "Ready", "203.0.113.7")

	if err := c.Delete(context.TODO(), pc); err != nil {
		t.Fatal(err)
	}
	if err := c.Create(context.TODO(), portClaim("box", "box", vpcName)); err != nil {
		t.Fatal(err)
	}
	got := run(t, c, nil, ea)
	if n := len(ownedFloatingIPs(t, c, ea)); n != 0 {
		t.Fatalf("the FloatingIP still binds the address the old claim held, got %d", n)
	}
	expectCondition(t, got, cozyv1alpha1.ConditionProvisioned, metav1.ConditionFalse, cozyv1alpha1.ReasonWaitingForVPCAddress)
}

// TestPortClaimEndpointPollsWithoutAWatch: when PortClaim could not be
// watched at startup, nothing enqueues the attachment on a claim's changes.
func TestPortClaimEndpointPollsWithoutAWatch(t *testing.T) {
	for _, watched := range []bool{false, true} {
		ea := claimAttachment("box-ip", "ea-1", "box")
		c := newPortClaimClient(t, portClaimFixture(ea, portClaim("box", "box", vpcName, vpcIP))...)
		r := &Reconciler{Client: c, claimWatched: true, floatingIPWatched: true, portClaimWatched: watched}
		run(t, c, r, ea)
		setFloatingIPStatus(t, c, onlyFloatingIP(t, c, ea), "Ready", "203.0.113.7")
		res, err := reconcileOnce(r, ea)
		if err != nil {
			t.Fatal(err)
		}
		expectCondition(t, getAttachment(t, c, ea), cozyv1alpha1.ConditionProvisioned, metav1.ConditionTrue, cozyv1alpha1.ReasonProvisioned)
		if watched != (res.RequeueAfter == 0) {
			t.Fatalf("bound, portClaimWatched=%v: RequeueAfter = %s", watched, res.RequeueAfter)
		}

		missing := claimAttachment("gone-ip", "ea-2", "gone")
		if err := c.Create(context.TODO(), missing); err != nil {
			t.Fatal(err)
		}
		res, err = reconcileOnce(r, missing)
		if err != nil {
			t.Fatal(err)
		}
		if watched != (res.RequeueAfter == 0) {
			t.Fatalf("missing claim, portClaimWatched=%v: RequeueAfter = %s", watched, res.RequeueAfter)
		}
	}
}
