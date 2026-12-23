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

package tenantclaim

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	internalv1alpha1 "github.com/cozystack/cozystack/api/internalapi/v1alpha1"
	cozyv1alpha1 "github.com/cozystack/cozystack/api/v1alpha1"
)

// hostileStrings try to leave the scalar they are written into: the line
// breaks YAML knows (U+0085 and U+2028 are ones an escaper of \n misses),
// quotes, and text that is a mapping of its own once it stands on a line.
func hostileStrings() map[string]string {
	out := map[string]string{
		"double quote": `x" injected: "y`,
		"single quote": `x' injected: 'y`,
		"mapping":      "key: value",
		"flow":         `x", injected: "y"}, {a: [b`,
		"comment":      "x #",
		"document":     "x\n---\nkind: ConfigMap\n",
	}
	for name, br := range map[string]string{"newline": "\n", "carriage return": "\r", "U+0085": "\u0085", "U+2028": "\u2028", "U+2029": "\u2029"} {
		lines := []string{"x", "injected: value", "_cluster: {injected: value}", "  injected: value", "z: #"}
		out[name] = strings.Join(lines, br)
		out[name+" after a quote"] = `x"` + br + strings.Join(lines[1:], br)
	}
	return out
}

// hostileValues puts s in every string a Tenant takes: its own fields, the
// values and keys of tlsOptions and resourceQuotas, and the settings of each
// module, as a value and as a key.
func hostileValues(s string) map[string]any {
	modules := map[string]any{}
	for _, m := range Modules {
		modules[m.Key] = map[string]any{"field": s, "nested": map[string]any{"list": []any{s}, s: s}, s: s}
	}
	values := map[string]any{
		"host":                     s,
		"schedulingClass":          s,
		"allowedSchedulingClasses": []any{s, "plain"},
		"gatewayClass":             s,
		"tlsOptions":               map[string]any{"gateway.cozystack.io/option": s},
		"resourceQuotas":           map[string]any{s: s},
		"tracingCentral":           true,
		"modules":                  modules,
	}
	for _, m := range Modules {
		if !m.AlwaysOn {
			values[m.Key] = true
		}
	}
	return values
}

// sameValues compares what a YAML document reads back as with what was put
// in: the same keys, the same types and the same strings. A string holding
// U+0085 is compared by type only: the YAML encoder folds that character into
// a space, which changes the text and adds nothing to the document.
func sameValues(got, want any) bool {
	switch w := want.(type) {
	case map[string]any:
		g, ok := got.(map[string]any)
		if !ok || !slices.Equal(sortedKeys(g), sortedKeys(w)) {
			return false
		}
		for k := range w {
			if !sameValues(g[k], w[k]) {
				return false
			}
		}
		return true
	case []any:
		g, ok := got.([]any)
		return ok && slices.EqualFunc(g, w, sameValues)
	case string:
		g, ok := got.(string)
		return ok && (g == w || strings.Contains(w, "\u0085"))
	default:
		return reflect.DeepEqual(got, want)
	}
}

func sortedKeys[V any](m map[string]V) []string { return slices.Sorted(maps.Keys(m)) }

// A string a tenant chooses stays the string it was in everything the
// controller writes from it: the cozystack-values Secret, the labels and
// annotations of the namespace, the tenant release and the module releases.
// Each is read back and compared with what a harmless string gives, so a
// value that adds, drops or retypes a key fails here.
func TestTenantStringsStayStrings(t *testing.T) {
	harmless := reconcileTenantWith(t, "harmless")
	for name, s := range hostileStrings() {
		t.Run(name, func(t *testing.T) {
			got := reconcileTenantWith(t, s)

			want := map[string]any{
				"_cluster": map[string]any{"root-host": "example.org"},
				"_namespace": map[string]any{
					"etcd": "tenant-acme-dev", "ingress": "tenant-acme-dev", "gateway": "tenant-acme-dev",
					"monitoring": "tenant-acme-dev", "seaweedfs": "tenant-acme-dev",
					"host": s, "schedulingClass": s, "allowedSchedulingClasses": []any{s, "plain"}, "tracingCentral": true,
				},
			}
			if !sameValues(got.secret, want) {
				t.Errorf("cozystack-values reads back as\n%#v\nwant\n%#v", got.secret, want)
			}

			if g, w := sortedKeys(got.ns.Labels), sortedKeys(harmless.ns.Labels); !slices.Equal(g, w) {
				t.Errorf("namespace label keys %q, want %q", g, w)
			}
			if g, w := sortedKeys(got.ns.Annotations), sortedKeys(harmless.ns.Annotations); !slices.Equal(g, w) {
				t.Errorf("namespace annotation keys %q, want %q", g, w)
			}
			for key, w := range map[string]string{"namespace.cozystack.io/host": s, schedulingClassLabel: s} {
				if g := got.ns.Labels[key]; g != w {
					t.Errorf("label %s = %q, want %q", key, g, w)
				}
			}
			if g, w := got.ns.Annotations[allowedSchedulingClassAnno], s+",plain"; g != w {
				t.Errorf("allowed classes annotation %q, want %q", g, w)
			}

			wantTenant := hostileValues(s)
			delete(wantTenant, "modules")
			wantTenant[NamespaceValue] = "tenant-acme-dev"
			if !reflect.DeepEqual(got.tenant, wantTenant) {
				t.Errorf("tenant release values\n%#v\nwant\n%#v", got.tenant, wantTenant)
			}
			for _, m := range Modules {
				wantModule := hostileValues(s)["modules"].(map[string]any)[m.Key].(map[string]any)
				if m.Key == "gateway" {
					wantModule["gatewayClassName"] = s
					wantModule["tlsOptions"] = map[string]any{"gateway.cozystack.io/option": s}
				}
				if !reflect.DeepEqual(got.modules[m.Key], wantModule) {
					t.Errorf("%s release values\n%#v\nwant\n%#v", m.Key, got.modules[m.Key], wantModule)
				}
			}
		})
	}
}

// What a child inherits passes through the same writers: a context holding
// these strings adds nothing to the child's Secret or namespace.
func TestInheritedStringsStayStrings(t *testing.T) {
	for name, s := range hostileStrings() {
		t.Run(name, func(t *testing.T) {
			parent := internalv1alpha1.TenantContext{Host: s, SchedulingClass: s, AllowedSchedulingClasses: []string{s}, Etcd: "tenant-root"}
			e := newEnv(t, boundClaim(nil), &internalv1alpha1.TenantAllocation{
				ObjectMeta: metav1.ObjectMeta{Name: "tenant-acme", Labels: map[string]string{fixtureLabel: "true"}},
				Spec:       internalv1alpha1.TenantAllocationSpec{Parent: "tenant-root", ClaimRef: internalv1alpha1.TenantClaimReference{Namespace: "tenant-root", Name: "acme"}},
				Status:     internalv1alpha1.TenantAllocationStatus{Context: &parent},
			})
			e.reconcile("tenant-acme", "dev")
			got := readTenant(e)
			want := map[string]any{
				"etcd": "tenant-root", "ingress": "", "gateway": "", "monitoring": "", "seaweedfs": "",
				"host": "dev." + s, "schedulingClass": s, "allowedSchedulingClasses": []any{s},
			}
			if len(got.secret) != 2 || !sameValues(got.secret["_namespace"], want) {
				t.Errorf("cozystack-values reads back as\n%#v\nwant _namespace\n%#v", got.secret, want)
			}
			if got.ns.Labels["namespace.cozystack.io/host"] != "dev."+s || got.ns.Annotations[allowedSchedulingClassAnno] != s {
				t.Errorf("labels %q annotations %q", got.ns.Labels, got.ns.Annotations)
			}
		})
	}
}

// writtenTenant is what the controller wrote for a tenant, read back.
type writtenTenant struct {
	secret  map[string]any
	ns      *corev1.Namespace
	tenant  map[string]any
	modules map[string]map[string]any
}

func reconcileTenantWith(t *testing.T, s string) writtenTenant {
	t.Helper()
	e := newEnv(t, boundClaim(hostileValues(s)), &cozyv1alpha1.Package{ObjectMeta: metav1.ObjectMeta{Name: "cozystack.computeplane-application"}})
	e.installTenant("tenant-acme", "dev")
	out := readTenant(e)
	out.tenant = decode(t, e.release("tenant-acme", ReleaseName("dev")).Spec.Values)
	out.modules = map[string]map[string]any{}
	for _, m := range Modules {
		out.modules[m.Key] = decode(t, e.release("tenant-acme-dev", m.Release).Spec.Values)
	}
	return out
}

func readTenant(e *env) writtenTenant {
	e.t.Helper()
	secret, ns := &corev1.Secret{}, &corev1.Namespace{}
	if err := e.c.Get(e.ctx, client.ObjectKey{Namespace: "tenant-acme-dev", Name: valuesSecret}, secret); err != nil {
		e.t.Fatal(err)
	}
	if err := e.c.Get(e.ctx, client.ObjectKey{Name: "tenant-acme-dev"}, ns); err != nil {
		e.t.Fatal(err)
	}
	if keys := sortedKeys(secret.Data); !slices.Equal(keys, []string{valuesKey}) {
		e.t.Fatalf("Secret keys %q", keys)
	}
	out := writtenTenant{ns: ns, secret: map[string]any{}}
	// Strict refuses a key written twice.
	if err := yaml.UnmarshalStrict(secret.Data[valuesKey], &out.secret); err != nil {
		e.t.Fatal(fmt.Errorf("cozystack-values does not read back: %w\n%q", err, secret.Data[valuesKey]))
	}
	return out
}
