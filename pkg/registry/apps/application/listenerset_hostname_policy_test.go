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

package application

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/admission"
	"k8s.io/apiserver/pkg/admission/plugin/policy/validating"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"k8s.io/apiserver/pkg/authentication/user"
)

const listenerSetHostnamePolicyPath = "../../../../packages/system/cozystack-basics/templates/listenerset-hostname-policy.yaml"

// ListenerSet is not a kind this registry serves. The test sits here for
// loadPolicy and compilePolicy, which evaluate a shipped policy the way the
// apiserver does.
func TestListenerSetHostnamePolicy_Decisions(t *testing.T) {
	policy, _ := loadPolicy(t, listenerSetHostnamePolicyPath)
	validator := compilePolicy(t, policy)

	const noHostname = "<absent>"
	const mustName = "must name a hostname"
	const mustEqual = "must equal foo.example.org"

	cases := []struct {
		name      string
		namespace string // defaults to tenant-foo
		host      string // host label value; empty leaves the label out
		hostnames []string
		protocol  string // defaults to HTTPS
		port      int64  // defaults to 443
		denied    string // a fragment of the denial, empty when admitted
	}{
		{name: "the apex", host: "foo.example.org", hostnames: []string{"foo.example.org"}},
		{name: "a name under the apex", host: "foo.example.org", hostnames: []string{"harbor.foo.example.org"}},
		{name: "a wildcard under the apex", host: "foo.example.org", hostnames: []string{"*.foo.example.org"}},
		// The shape the controller's own ACME set takes with an inheriting
		// child, and why it leaves out a child on a domain of its own.
		{name: "the wildcards of the apex and a child apex", host: "foo.example.org", hostnames: []string{"*.foo.example.org", "*.alice.foo.example.org"}},
		{name: "the wildcard of a child on another domain", host: "foo.example.org", hostnames: []string{"*.foo.example.org", "*.alice.example.com"}, denied: mustEqual},
		{name: "an apex label in upper case", host: "Foo.example.org", hostnames: []string{"foo.example.org", "harbor.foo.example.org"}},
		{name: "a name outside the apex", host: "foo.example.org", hostnames: []string{"dashboard.example.org"}, denied: mustEqual},
		{name: "a sibling sharing the suffix without the dot", host: "foo.example.org", hostnames: []string{"evilfoo.example.org"}, denied: mustEqual},
		{name: "a wildcard covering the apex", host: "foo.example.org", hostnames: []string{"*.example.org"}, denied: mustEqual},
		{name: "one foreign name among its own", host: "foo.example.org", hostnames: []string{"harbor.foo.example.org", "dashboard.example.org"}, denied: mustEqual},
		{name: "no hostname", host: "foo.example.org", hostnames: []string{noHostname}, denied: mustName},
		{name: "an empty hostname", host: "foo.example.org", hostnames: []string{""}, denied: mustName},
		{name: "one listener of two without a hostname", host: "foo.example.org", hostnames: []string{"harbor.foo.example.org", noHostname}, denied: mustName},
		// The Gateway policy's documented fail-open exception, and its limit.
		{name: "any name without the host label", hostnames: []string{"dashboard.example.org"}},
		{name: "no hostname without the host label", hostnames: []string{noHostname}, denied: mustName},
		{name: "HTTP without a hostname", host: "foo.example.org", hostnames: []string{noHostname}, protocol: "HTTP", port: 8080, denied: mustName},
		{name: "TLS without a hostname", host: "foo.example.org", hostnames: []string{noHostname}, protocol: "TLS", port: 5432, denied: mustName},
		{name: "TCP without a hostname", host: "foo.example.org", hostnames: []string{noHostname}, protocol: "TCP", port: 3306},
		{name: "TCP without a hostname or the host label", hostnames: []string{noHostname}, protocol: "TCP", port: 3306},
		{name: "TCP on the HTTPS port", host: "foo.example.org", hostnames: []string{noHostname}, protocol: "TCP", port: 443, denied: "refused: TCP/443 "},
		{name: "TCP on the HTTP port", host: "foo.example.org", hostnames: []string{noHostname}, protocol: "TCP", port: 80, denied: "refused: TCP/80 "},
		{name: "any listener in a platform namespace", namespace: "cozy-harbor", host: "foo.example.org", hostnames: []string{"dashboard.example.org", noHostname}},
	}

	gvk := schema.GroupVersionKind{Group: "gateway.networking.k8s.io", Version: "v1", Kind: "ListenerSet"}
	gvr := schema.GroupVersionResource{Group: gvk.Group, Version: gvk.Version, Resource: "listenersets"}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant-foo"}}
			if tc.namespace != "" {
				ns.Name = tc.namespace
			}
			if tc.host != "" {
				ns.Labels = map[string]string{"namespace.cozystack.io/host": tc.host}
			}
			protocol, port := tc.protocol, tc.port
			if protocol == "" {
				protocol = "HTTPS"
			}
			if port == 0 {
				port = 443
			}
			var listeners []any
			for _, h := range tc.hostnames {
				l := map[string]any{"name": "l", "port": port, "protocol": protocol}
				if h != noHostname {
					l["hostname"] = h
				}
				listeners = append(listeners, l)
			}
			denials := listenerSetDenials(t, validator, gvk, gvr, ns, listeners)
			switch {
			case tc.denied == "" && len(denials) > 0:
				t.Errorf("denied with %q, want admitted", denials)
			case tc.denied != "" && !strings.Contains(strings.Join(denials, "\n"), tc.denied):
				t.Errorf("denials = %q, want %q", denials, tc.denied)
			}
		})
	}
}

// A listener's port is opened on the shared Gateway address, which on an
// install publishing through node addresses is the node's own.
func TestListenerSetPortPolicy_Decisions(t *testing.T) {
	policy, _ := loadPolicy(t, listenerSetHostnamePolicyPath)
	validator := compilePolicy(t, policy)

	type listener struct {
		port     int64
		protocol string
	}
	cases := []struct {
		name      string
		namespace string // defaults to tenant-foo
		listeners []listener
		denied    string // a fragment of the denial, empty when admitted
	}{
		{name: "443 terminated", listeners: []listener{{443, "HTTPS"}}},
		{name: "443 passthrough", listeners: []listener{{443, "TLS"}}},
		{name: "80 as the ACME set uses it", listeners: []listener{{80, "HTTP"}}},
		{name: "80 with TLS", listeners: []listener{{80, "TLS"}}, denied: "refused: TLS/80 "},
		{name: "80 raw", listeners: []listener{{80, "TCP"}}, denied: "refused: TCP/80 "},
		{name: "443 raw", listeners: []listener{{443, "TCP"}}, denied: "refused: TCP/443 "},
		{name: "443 in plain HTTP", listeners: []listener{{443, "HTTP"}}, denied: "refused: HTTP/443 "},
		{name: "a database port", listeners: []listener{{5432, "TLS"}}},
		{name: "a database port raw", listeners: []listener{{3306, "TCP"}}},
		{name: "node ports raw", listeners: []listener{{2379, "TCP"}, {6443, "TCP"}, {7000, "TCP"}, {10250, "TCP"}, {20000, "TCP"}},
			denied: "refused: TCP/2379, TCP/6443, TCP/7000, TCP/10250, TCP/20000 "},
		{name: "the lowest open port", listeners: []listener{{1024, "TLS"}}},
		{name: "one below it", listeners: []listener{{1023, "TLS"}}, denied: "refused: TLS/1023 "},
		{name: "ssh", listeners: []listener{{22, "TCP"}}, denied: "refused: TCP/22 "},
		{name: "the highest open port", listeners: []listener{{29999, "TLS"}}},
		{name: "the first NodePort", listeners: []listener{{30000, "TLS"}}, denied: "refused: TLS/30000 "},
		{name: "etcd clients", listeners: []listener{{2379, "TLS"}}, denied: "refused: TLS/2379 "},
		{name: "etcd peers", listeners: []listener{{2380, "TLS"}}, denied: "refused: TLS/2380 "},
		{name: "etcd HTTP endpoints", listeners: []listener{{2383, "TLS"}}, denied: "refused: TLS/2383 "},
		{name: "LINSTOR", listeners: []listener{{3367, "TLS"}}, denied: "refused: TLS/3367 "},
		{name: "kube-apiserver", listeners: []listener{{6443, "TLS"}}, denied: "refused: TLS/6443 "},
		{name: "MetalLB gossip over UDP", listeners: []listener{{7946, "UDP"}}, denied: "refused: UDP/7946 "},
		{name: "assets server", listeners: []listener{{8123, "HTTP"}}, denied: "refused: HTTP/8123 "},
		{name: "MetalLB and frr-k8s", listeners: []listener{{9120, "TLS"}, {9121, "TLS"}, {9140, "TLS"}, {9141, "TLS"}, {19443, "TLS"}},
			denied: "refused: TLS/9120, TLS/9121, TLS/9140, TLS/9141, TLS/19443 "},
		{name: "etcd metrics proxy", listeners: []listener{{9443, "TLS"}}, denied: "refused: TLS/9443 "},
		{name: "kubelet, controller-manager, scheduler", listeners: []listener{{10250, "TLS"}, {10257, "TLS"}, {10259, "TLS"}},
			denied: "refused: TLS/10250, TLS/10257, TLS/10259 "},
		{name: "LINSTOR DRBD range", listeners: []listener{{7000, "TLS"}, {7500, "TLS"}, {7999, "TLS"}}, denied: "refused: TLS/7000, TLS/7500, TLS/7999 "},
		{name: "either side of the LINSTOR DRBD range", listeners: []listener{{6999, "TLS"}, {8000, "TLS"}}},
		{name: "blockstor DRBD range", listeners: []listener{{20000, "TLS"}, {20500, "TLS"}, {20999, "TLS"}}, denied: "refused: TLS/20000, TLS/20500, TLS/20999 "},
		{name: "either side of the blockstor DRBD range", listeners: []listener{{19999, "TLS"}, {21000, "TLS"}}},
		{name: "Talos API", listeners: []listener{{50000, "TLS"}, {50001, "TLS"}}, denied: "refused: TLS/50000, TLS/50001 "},
		{name: "one bad port among good ones", listeners: []listener{{443, "HTTPS"}, {6443, "TLS"}, {5432, "TLS"}}, denied: "refused: TLS/6443 "},
		{name: "any port in a platform namespace", namespace: "cozy-harbor", listeners: []listener{{6443, "TLS"}}},
	}

	gvk := schema.GroupVersionKind{Group: "gateway.networking.k8s.io", Version: "v1", Kind: "ListenerSet"}
	gvr := schema.GroupVersionResource{Group: gvk.Group, Version: gvk.Version, Resource: "listenersets"}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant-foo", Labels: map[string]string{"namespace.cozystack.io/host": "foo.example.org"}}}
			if tc.namespace != "" {
				ns.Name = tc.namespace
			}
			var listeners []any
			for _, l := range tc.listeners {
				entry := map[string]any{"name": "l", "port": l.port, "protocol": l.protocol}
				// Gateway API allows no hostname on TCP and UDP.
				if l.protocol != "TCP" && l.protocol != "UDP" {
					entry["hostname"] = "db.foo.example.org"
				}
				listeners = append(listeners, entry)
			}
			denials := listenerSetDenials(t, validator, gvk, gvr, ns, listeners)
			switch {
			case tc.denied == "" && len(denials) > 0:
				t.Errorf("denied with %q, want admitted", denials)
			case tc.denied != "" && !strings.Contains(strings.Join(denials, "\n"), tc.denied):
				t.Errorf("denials = %q, want %q", denials, tc.denied)
			}
		})
	}
}

// listenerSetDenials runs a ListenerSet create in ns through the policy and
// returns the denial messages.
func listenerSetDenials(t *testing.T, validator validating.Validator, gvk schema.GroupVersionKind, gvr schema.GroupVersionResource, ns *corev1.Namespace, listeners []any) []string {
	t.Helper()
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": gvk.GroupVersion().String(),
		"kind":       gvk.Kind,
		"metadata":   map[string]any{"name": "app", "namespace": ns.Name},
		"spec":       map[string]any{"listeners": listeners},
	}}

	attrs := admission.NewAttributesRecord(obj, nil, gvk, ns.Name, "app", gvr, "", admission.Create, nil, false, &user.DefaultInfo{Name: "helm-controller"})
	versioned := &admission.VersionedAttributes{Attributes: attrs, VersionedObject: admission.NewLazyObject(obj), VersionedOldObject: admission.NewLazyObject(nil), VersionedKind: gvk}
	result := validator.Validate(context.Background(), gvr, versioned, nil, ns, celconfig.RuntimeCELCostBudget, nil)

	var denials []string
	for _, d := range result.Decisions {
		if d.Evaluation == validating.EvalError {
			t.Fatalf("evaluation error: %s", d.Message)
		}
		if d.Action == validating.ActionDeny {
			denials = append(denials, d.Message)
		}
	}
	return denials
}
