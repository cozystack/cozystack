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
		{name: "TCP on the HTTPS port", host: "foo.example.org", hostnames: []string{noHostname}, protocol: "TCP", port: 443, denied: mustName},
		{name: "TCP on the HTTP port", host: "foo.example.org", hostnames: []string{noHostname}, protocol: "TCP", port: 80, denied: mustName},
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
			switch {
			case tc.denied == "" && len(denials) > 0:
				t.Errorf("denied with %q, want admitted", denials)
			case tc.denied != "" && !strings.Contains(strings.Join(denials, "\n"), tc.denied):
				t.Errorf("denials = %q, want %q", denials, tc.denied)
			}
		})
	}
}
