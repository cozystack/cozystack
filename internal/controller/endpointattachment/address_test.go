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
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	cozyv1alpha1 "github.com/cozystack/cozystack/api/localsdn/v1alpha1"
)

const (
	interfaceClaim = "vm-instance-box"
	secondaryIP    = "10.10.0.21"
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
		WithObjects(withBackendPods(objs)...).
		Build()
}

// childClaim is a further address the vm-instance chart renders: a
// PortClaim labelled with the address name, whose parentRef is the
// interface's claim. An empty address leaves the label off. ip is what
// cozyplane binds when the VM starts.
func childClaim(name, parent, address, ip string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(portClaimGVK)
	u.SetNamespace(ns)
	u.SetName(name)
	if address != "" {
		u.SetLabels(map[string]string{addressLabel: address})
	}
	u.Object["spec"] = map[string]interface{}{
		"vpcRef":    map[string]interface{}{"namespace": ns, "name": vpcName},
		"parentRef": map[string]interface{}{"name": parent},
	}
	if ip != "" {
		u.Object["status"] = map[string]interface{}{"ip": ip}
	}
	return u
}

// addressVM is a whole-IP VM whose attachment selects the further address
// named address on its primary interface.
func addressVM(t *testing.T, address string, extra ...client.Object) (client.Client, *cozyv1alpha1.EndpointAttachment) {
	t.Helper()
	ea, objs := wholeIPVM(cozyv1alpha1.ExposureMethodWholeIP)
	ea.Spec.Endpoint.Address = address
	objs = append(objs,
		launcherPod("virt-launcher-box", vpcName, vpcIP, map[string]string{portClaimAnnotation: interfaceClaim}),
		endpointSlice("vm-instance-box-1", "vm-instance-box", true, "virt-launcher-box"))
	return newPortClaimClient(t, append(objs, extra...)...), ea
}

func TestAddressBindsTheChildClaim(t *testing.T) {
	c, ea := addressVM(t, "web", childClaim("vm-instance-box-8e9de4e3a7", interfaceClaim, "web", secondaryIP))
	run(t, c, nil, ea)
	fip := onlyFloatingIP(t, c, ea)
	if v, _, _ := unstructured.NestedString(fip.Object, "spec", "target"); v != secondaryIP {
		t.Fatalf("target = %q, want the secondary address %q", v, secondaryIP)
	}
	if v, _, _ := unstructured.NestedString(fip.Object, "spec", "vpcRef", "name"); v != vpcName {
		t.Fatalf("vpcRef = %q, want %q", v, vpcName)
	}
	if got := fip.GetAnnotations()[addressAnnotation]; got != "web" {
		t.Fatalf("address record = %q, want web", got)
	}
}

func TestAddressRepointsABindingInPlace(t *testing.T) {
	ea, _ := wholeIPVM(cozyv1alpha1.ExposureMethodWholeIP)
	c, ea := addressVM(t, "web", childClaim("vm-instance-box-8e9de4e3a7", interfaceClaim, "web", secondaryIP), existingFloatingIP(ea, vpcIP))
	run(t, c, nil, ea)
	fip := onlyFloatingIP(t, c, ea)
	if fip.GetName() != "box-ip-fip01" {
		t.Fatalf("the FloatingIP must be updated in place, got %q", fip.GetName())
	}
	if v, _, _ := unstructured.NestedString(fip.Object, "spec", "target"); v != secondaryIP {
		t.Fatalf("target = %q, want %q", v, secondaryIP)
	}
}

func TestAddressRefusals(t *testing.T) {
	cases := []struct {
		name   string
		claims []client.Object
		reason string
	}{
		{"no such address", nil, cozyv1alpha1.ReasonAddressNotFound},
		{"a claim of another interface", []client.Object{childClaim("vm-instance-box-8e9de4e3a7", "vm-instance-other", "web", secondaryIP)}, cozyv1alpha1.ReasonAddressNotFound},
		{"an address not bound yet", []client.Object{childClaim("vm-instance-box-8e9de4e3a7", interfaceClaim, "web", "")}, cozyv1alpha1.ReasonWaitingForVPCAddress},
		// The name alone does not make a claim an address of this interface.
		{"a claim named like the address but not labelled", []client.Object{childClaim(interfaceClaim+"-web", interfaceClaim, "", secondaryIP)}, cozyv1alpha1.ReasonAddressNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, ea := addressVM(t, "web", tc.claims...)
			got := run(t, c, nil, ea)
			expectCondition(t, got, cozyv1alpha1.ConditionProvisioned, metav1.ConditionFalse, tc.reason)
			if n := len(ownedFloatingIPs(t, c, ea)); n != 0 {
				t.Fatalf("nothing must be bound, got %d FloatingIPs", n)
			}
		})
	}
}

func TestAddressNeedsWholeIP(t *testing.T) {
	ea, objs := wholeIPVM(cozyv1alpha1.ExposureMethodPortList)
	ea.Spec.Endpoint.Address = "web"
	c := newPortClaimClient(t, append(objs,
		launcherPod("virt-launcher-box", vpcName, vpcIP, map[string]string{portClaimAnnotation: interfaceClaim}),
		endpointSlice("vm-instance-box-1", "vm-instance-box", true, "virt-launcher-box"),
		childClaim("vm-instance-box-8e9de4e3a7", interfaceClaim, "web", secondaryIP))...)
	got := run(t, c, nil, ea)
	expectCondition(t, got, cozyv1alpha1.ConditionProvisioned, metav1.ConditionFalse, cozyv1alpha1.ReasonAddressUnsupported)
}

func TestAddressStoppedVMKeepsOnlyItsOwnBinding(t *testing.T) {
	ea, objs := wholeIPVM(cozyv1alpha1.ExposureMethodWholeIP)
	fip := existingFloatingIP(ea, vpcIP)
	ea.Spec.Endpoint.Address = "web"
	c := newPortClaimClient(t, append(objs, fip)...)
	run(t, c, &Reconciler{CozyProxyContractImplemented: true}, ea)
	if n := len(ownedFloatingIPs(t, c, ea)); n != 0 {
		t.Fatalf("a binding made for the interface's own address must not be kept for another, got %d", n)
	}
}
