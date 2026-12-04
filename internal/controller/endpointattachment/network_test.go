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
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"

	cozyv1alpha1 "github.com/cozystack/cozystack/api/localsdn/v1alpha1"
)

const (
	// secondNetwork is the VMInstance network a VM lists second; its VPC is
	// secondVPC, and its interface is the one endpoint.network selects.
	secondNetwork = "backend"
	secondVPC     = "virtualprivatecloud-backend"
	secondIP      = "10.20.0.7"
)

// kubevirtNetworks is the multus annotation KubeVirt writes on a launcher pod
// for the secondary networks of the VM chart.
func kubevirtNetworks(vpcs ...string) string {
	parts := make([]string, 0, len(vpcs))
	for _, v := range vpcs {
		parts = append(parts, `{"interface":"pod`+v+`","name":"`+v+`","namespace":"`+ns+`"}`)
	}
	return "[" + strings.Join(parts, ",") + "]"
}

// twoNetworkLauncher is the launcher pod of a VM in two VPCs: its primary
// interface in vpcName and a secondary one in secondVPC. vpcIPs is the per-VPC
// address map cozyplane stamps, empty for a cozyplane that predates it.
func twoNetworkLauncher(name, vpcIPs string) *corev1.Pod {
	ann := map[string]string{multusNetworksAnnotation: kubevirtNetworks(secondVPC)}
	if vpcIPs != "" {
		ann[vpcIPsAnnotation] = vpcIPs
	}
	return launcherPod(name, vpcName, vpcIP, ann)
}

const bothAddresses = `{"` + vpcName + `":"` + vpcIP + `","` + secondVPC + `":"` + secondIP + `"}`

func networkVM(network string, method cozyv1alpha1.ExposureMethod) (*cozyv1alpha1.EndpointAttachment, []client.Object) {
	ea, objs := wholeIPVM(method)
	ea.Spec.Endpoint.Network = network
	return ea, objs
}

func fipBinding(t *testing.T, fip *unstructured.Unstructured) (vpc, target string) {
	t.Helper()
	vpc, _, _ = unstructured.NestedString(fip.Object, "spec", "vpcRef", "name")
	target, _, _ = unstructured.NestedString(fip.Object, "spec", "target")
	return vpc, target
}

// TestNetworkBindsSecondaryInterface: endpoint.network binds the FloatingIP to
// the address of the VM's interface in that network's VPC, read from the map
// cozyplane stamps on the pod, and records the network on the FloatingIP.
func TestNetworkBindsSecondaryInterface(t *testing.T) {
	ea, objs := networkVM(secondNetwork, cozyv1alpha1.ExposureMethodWholeIP)
	c := newCozyplaneClient(t, append(objs,
		twoNetworkLauncher("virt-launcher-box", bothAddresses),
		endpointSlice("vm-instance-box-1", "vm-instance-box", true, "virt-launcher-box"))...)

	got := run(t, c, nil, ea)
	fip := onlyFloatingIP(t, c, ea)
	if vpc, target := fipBinding(t, fip); vpc != secondVPC || target != secondIP {
		t.Fatalf("FloatingIP binds %s in %s, want %s in %s", target, vpc, secondIP, secondVPC)
	}
	if v := fip.GetAnnotations()[networkAnnotation]; v != secondNetwork {
		t.Fatalf("network record = %q, want %q", v, secondNetwork)
	}
	expectCondition(t, got, cozyv1alpha1.ConditionProvisioned, metav1.ConditionFalse, cozyv1alpha1.ReasonFloatingIPNotReady)
}

// TestNetworkSelectsPrimaryInterface: naming the primary network binds the
// primary address, and a cozyplane that writes only vpc-ip still serves it.
func TestNetworkSelectsPrimaryInterface(t *testing.T) {
	for _, tc := range []struct{ name, vpcIPs string }{
		{name: "from the map", vpcIPs: bothAddresses},
		{name: "from vpc-ip without the map", vpcIPs: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ea, objs := networkVM(strings.TrimPrefix(vpcName, vpcNamePrefix), cozyv1alpha1.ExposureMethodWholeIP)
			c := newCozyplaneClient(t, append(objs,
				twoNetworkLauncher("virt-launcher-box", tc.vpcIPs),
				endpointSlice("vm-instance-box-1", "vm-instance-box", true, "virt-launcher-box"))...)
			run(t, c, nil, ea)
			if vpc, target := fipBinding(t, onlyFloatingIP(t, c, ea)); vpc != vpcName || target != vpcIP {
				t.Fatalf("FloatingIP binds %s in %s, want %s in %s", target, vpc, vpcIP, vpcName)
			}
		})
	}
}

// TestNetworkRefusals: every way endpoint.network cannot be honoured leaves no
// FloatingIP and no Service, and says why.
func TestNetworkRefusals(t *testing.T) {
	tests := []struct {
		name       string
		network    string
		method     cozyv1alpha1.ExposureMethod
		pod        *corev1.Pod
		wantReason string
		wantInMsg  string
	}{
		{name: "secondary address not recorded yet", network: secondNetwork, method: cozyv1alpha1.ExposureMethodWholeIP,
			pod: twoNetworkLauncher("virt-launcher-box", `{"`+vpcName+`":"`+vpcIP+`"}`), wantReason: cozyv1alpha1.ReasonWaitingForVPCAddress, wantInMsg: vpcIPsAnnotation},
		{name: "cozyplane without the map", network: secondNetwork, method: cozyv1alpha1.ExposureMethodWholeIP,
			pod: twoNetworkLauncher("virt-launcher-box", ""), wantReason: cozyv1alpha1.ReasonWaitingForVPCAddress, wantInMsg: secondVPC},
		{name: "network the VM does not join", network: "elsewhere", method: cozyv1alpha1.ExposureMethodWholeIP,
			pod: twoNetworkLauncher("virt-launcher-box", bothAddresses), wantReason: cozyv1alpha1.ReasonNetworkNotAttached, wantInMsg: "virtualprivatecloud-elsewhere"},
		{name: "network attached in another namespace", network: secondNetwork, method: cozyv1alpha1.ExposureMethodWholeIP,
			pod: launcherPod("virt-launcher-box", vpcName, vpcIP, map[string]string{
				multusNetworksAnnotation: `[{"name":"` + secondVPC + `","namespace":"tenant-other"}]`,
				vpcIPsAnnotation:         bothAddresses,
			}), wantReason: cozyv1alpha1.ReasonNetworkNotAttached},
		{name: "PortList", network: secondNetwork, method: cozyv1alpha1.ExposureMethodPortList,
			pod: twoNetworkLauncher("virt-launcher-box", bothAddresses), wantReason: cozyv1alpha1.ReasonNetworkUnsupported, wantInMsg: "PortList"},
		{name: "no method", network: secondNetwork, method: "",
			pod: twoNetworkLauncher("virt-launcher-box", bothAddresses), wantReason: cozyv1alpha1.ReasonNetworkUnsupported, wantInMsg: "unset"},
		{name: "backend outside a VPC", network: secondNetwork, method: cozyv1alpha1.ExposureMethodWholeIP,
			pod: launcherPod("virt-launcher-box", "", "", nil), wantReason: cozyv1alpha1.ReasonNetworkUnsupported, wantInMsg: "not in a cozyplane VPC"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ea, objs := networkVM(tt.network, tt.method)
			// A binding left from before: a refusal must withdraw it, and a
			// wait for a different network's address must not keep it.
			c := newCozyplaneClient(t, append(objs, existingFloatingIP(ea, vpcIP), tt.pod,
				endpointSlice("vm-instance-box-1", "vm-instance-box", true, tt.pod.Name))...)
			got := run(t, c, &Reconciler{CozyProxyContractImplemented: true}, ea)
			expectCondition(t, got, cozyv1alpha1.ConditionProvisioned, metav1.ConditionFalse, tt.wantReason)
			if msg := meta.FindStatusCondition(got.Status.Conditions, cozyv1alpha1.ConditionProvisioned).Message; !strings.Contains(msg, tt.wantInMsg) {
				t.Fatalf("message %q does not mention %q", msg, tt.wantInMsg)
			}
			if n := len(ownedFloatingIPs(t, c, ea)); n != 0 {
				t.Fatalf("no FloatingIP may stand on a refusal, got %d", n)
			}
			if n := len(renderedServices(t, c, ea)); n != 0 {
				t.Fatalf("no Service may be rendered for endpoint.network, got %d", n)
			}
		})
	}
}

// TestNetworkChangeRepointsBinding: setting endpoint.network on an attachment
// bound to the primary interface re-points its FloatingIP in place, so the
// claim and its address are never released.
func TestNetworkChangeRepointsBinding(t *testing.T) {
	ea, objs := networkVM(secondNetwork, cozyv1alpha1.ExposureMethodWholeIP)
	c := newCozyplaneClient(t, append(objs, existingFloatingIP(ea, vpcIP),
		twoNetworkLauncher("virt-launcher-box", bothAddresses),
		endpointSlice("vm-instance-box-1", "vm-instance-box", true, "virt-launcher-box"))...)
	run(t, c, nil, ea)
	fip := onlyFloatingIP(t, c, ea)
	if fip.GetName() != "box-ip-fip01" {
		t.Fatalf("the FloatingIP must be updated in place, got %q", fip.GetName())
	}
	if vpc, target := fipBinding(t, fip); vpc != secondVPC || target != secondIP {
		t.Fatalf("FloatingIP binds %s in %s, want %s in %s", target, vpc, secondIP, secondVPC)
	}
	if fip.GetAnnotations()[networkAnnotation] != secondNetwork {
		t.Fatalf("annotations = %v", fip.GetAnnotations())
	}

	// And back: clearing the network drops the record with the retarget.
	ea = run(t, c, nil, ea)
	ea.Spec.Endpoint.Network = ""
	if err := c.Update(t.Context(), ea); err != nil {
		t.Fatalf("clear network: %v", err)
	}
	run(t, c, nil, ea)
	fip = onlyFloatingIP(t, c, ea)
	if vpc, target := fipBinding(t, fip); vpc != vpcName || target != vpcIP {
		t.Fatalf("FloatingIP binds %s in %s, want %s in %s", target, vpc, vpcIP, vpcName)
	}
	if _, has := fip.GetAnnotations()[networkAnnotation]; has {
		t.Fatalf("a primary binding must carry no network record, got %v", fip.GetAnnotations())
	}
}

// TestStoppedVMKeepsOnlyItsNetworksBinding: a stopped VM has no pod to say
// which interface a binding serves, so the network recorded on the FloatingIP
// decides whether it stays.
func TestStoppedVMKeepsOnlyItsNetworksBinding(t *testing.T) {
	for _, tc := range []struct {
		name     string
		recorded string
		keep     bool
	}{
		{name: "bound for this network", recorded: secondNetwork, keep: true},
		{name: "bound for the primary interface", recorded: "", keep: false},
		{name: "bound for another network", recorded: "elsewhere", keep: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ea, objs := networkVM(secondNetwork, cozyv1alpha1.ExposureMethodWholeIP)
			fip := existingFloatingIP(ea, secondIP)
			bindingAnnotations(fip, ea.Spec.Endpoint.ServiceName, tc.recorded)
			c := newCozyplaneClient(t, append(objs, fip)...)
			run(t, c, &Reconciler{CozyProxyContractImplemented: true}, ea)
			if n := len(ownedFloatingIPs(t, c, ea)); (n == 1) != tc.keep {
				t.Fatalf("FloatingIPs left = %d, want kept=%v", n, tc.keep)
			}
			if n := len(renderedServices(t, c, ea)); n != 0 {
				t.Fatalf("a stopped VPC VM must not get a cozy-proxy Service, got %d", n)
			}
		})
	}
}

func TestMultusAttaches(t *testing.T) {
	tests := []struct {
		name, value string
		want        bool
	}{
		{name: "KubeVirt JSON list", value: kubevirtNetworks("virtualprivatecloud-a", secondVPC), want: true},
		{name: "JSON list without a namespace", value: `[{"name":"` + secondVPC + `"}]`, want: true},
		{name: "JSON list in another namespace", value: `[{"name":"` + secondVPC + `","namespace":"tenant-other"}]`},
		{name: "JSON list of other networks", value: kubevirtNetworks("virtualprivatecloud-a")},
		{name: "unreadable JSON", value: `[{"name":`},
		{name: "shorthand", value: "virtualprivatecloud-a, " + secondVPC, want: true},
		{name: "shorthand with namespace and interface", value: ns + "/" + secondVPC + "@net1", want: true},
		{name: "shorthand in another namespace", value: "tenant-other/" + secondVPC},
		{name: "absent", value: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pod := launcherPod("p", vpcName, vpcIP, map[string]string{multusNetworksAnnotation: tt.value})
			if got := multusAttaches(pod, secondVPC); got != tt.want {
				t.Fatalf("multusAttaches(%q) = %v, want %v", tt.value, got, tt.want)
			}
		})
	}
}

// TestPodWatchSeesNetworkChanges: the per-VPC address map and the multus
// list both change a secondary network's target without touching the
// EndpointSlice, so either must enqueue the attachments.
func TestPodWatchSeesNetworkChanges(t *testing.T) {
	p := vpcAnnotationsChanged()
	for _, key := range []string{vpcIPsAnnotation, multusNetworksAnnotation, vpcIPAnnotation, vpcAnnotation} {
		old := launcherPod("p", vpcName, vpcIP, nil)
		updated := old.DeepCopy()
		updated.Annotations[key] = "changed"
		if !p.Update(event.UpdateEvent{ObjectOld: old, ObjectNew: updated}) {
			t.Fatalf("a change of %s must enqueue", key)
		}
	}
	old := launcherPod("p", vpcName, vpcIP, nil)
	updated := old.DeepCopy()
	updated.Annotations["unrelated"] = "x"
	if p.Update(event.UpdateEvent{ObjectOld: old, ObjectNew: updated}) {
		t.Fatal("an unrelated annotation must not enqueue")
	}
}
