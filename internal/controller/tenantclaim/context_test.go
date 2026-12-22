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
	"reflect"
	"testing"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	internalv1alpha1 "github.com/cozystack/cozystack/api/internalapi/v1alpha1"
)

// The cases are the ones packages/apps/tenant tested on namespace.yaml before
// the inheritance moved here.
func TestChildContext(t *testing.T) {
	acme := internalv1alpha1.TenantContext{Host: "acme.example.com", Etcd: "tenant-root", Ingress: "tenant-root", Monitoring: "tenant-acme", SeaweedFS: "tenant-root"}
	cases := []struct {
		name   string
		parent internalv1alpha1.TenantContext
		values tenantValues
		want   internalv1alpha1.TenantContext
	}{{
		name:   "a tenant with no services of its own inherits every one, and its host is its name under the parent's",
		parent: acme,
		values: tenantValues{},
		want:   internalv1alpha1.TenantContext{Host: "dev-team-2.acme.example.com", Etcd: "tenant-root", Ingress: "tenant-root", Monitoring: "tenant-acme", SeaweedFS: "tenant-root"},
	}, {
		name:   "a service the tenant turns on is served from its own namespace",
		parent: acme,
		values: tenantValues{"monitoring": true, "etcd": true, "ingress": true, "seaweedfs": true, "gateway": true},
		want:   internalv1alpha1.TenantContext{Host: "dev-team-2.acme.example.com", Etcd: "tenant-acme-x9p2m", Ingress: "tenant-acme-x9p2m", Gateway: "tenant-acme-x9p2m", Monitoring: "tenant-acme-x9p2m", SeaweedFS: "tenant-acme-x9p2m"},
	}, {
		name:   "gateway false inherits the nearest ancestor's Gateway",
		parent: internalv1alpha1.TenantContext{Gateway: "tenant-root"},
		values: tenantValues{"gateway": false},
		want:   internalv1alpha1.TenantContext{Gateway: "tenant-root"},
	}, {
		name:   "a host of its own wins over the derived one",
		parent: acme,
		values: tenantValues{"host": "customer1.io"},
		want:   internalv1alpha1.TenantContext{Host: "customer1.io", Etcd: "tenant-root", Ingress: "tenant-root", Monitoring: "tenant-acme", SeaweedFS: "tenant-root"},
	}, {
		name:   "no host without a parent host or one of its own",
		values: tenantValues{},
		want:   internalv1alpha1.TenantContext{},
	}, {
		name:   "vGPU under an entitled parent for a tenant that sets the flag",
		parent: internalv1alpha1.TenantContext{VGPU: true},
		values: tenantValues{"gpu": map[string]any{"vgpu": true}},
		want:   internalv1alpha1.TenantContext{VGPU: true},
	}, {
		name:   "no vGPU under a parent that is not entitled",
		values: tenantValues{"gpu": map[string]any{"vgpu": true}},
		want:   internalv1alpha1.TenantContext{},
	}, {
		name:   "no vGPU for a tenant that leaves the flag unset",
		parent: internalv1alpha1.TenantContext{VGPU: true},
		values: tenantValues{},
		want:   internalv1alpha1.TenantContext{},
	}, {
		name:   "the tenant's own scheduling class and list when the parent constrains nothing",
		values: tenantValues{"schedulingClass": "own", "allowedSchedulingClasses": []any{"co-region-a", "co-region-b"}},
		want:   internalv1alpha1.TenantContext{SchedulingClass: "own", AllowedSchedulingClasses: []string{"co-region-a", "co-region-b"}},
	}, {
		name:   "a parent class wins, and with no list of its own the tenant's list is ignored",
		parent: internalv1alpha1.TenantContext{SchedulingClass: "parent-class"},
		values: tenantValues{"schedulingClass": "own", "allowedSchedulingClasses": []any{"co-region-a"}},
		want:   internalv1alpha1.TenantContext{SchedulingClass: "parent-class"},
	}, {
		name:   "the parent's list replaces the tenant's",
		parent: internalv1alpha1.TenantContext{SchedulingClass: "parent-class", AllowedSchedulingClasses: []string{"co-region-a"}},
		values: tenantValues{"allowedSchedulingClasses": []any{"co-region-a", "co-region-b"}},
		want:   internalv1alpha1.TenantContext{SchedulingClass: "parent-class", AllowedSchedulingClasses: []string{"co-region-a"}},
	}, {
		name:   "a parent list without a class still replaces the tenant's",
		parent: internalv1alpha1.TenantContext{AllowedSchedulingClasses: []string{"co-region-a"}},
		values: tenantValues{"allowedSchedulingClasses": []any{"co-region-b"}},
		want:   internalv1alpha1.TenantContext{AllowedSchedulingClasses: []string{"co-region-a"}},
	}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := childContext(tc.parent, tc.values, "dev-team-2", "tenant-acme-x9p2m")
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %+v\nwant %+v", got, tc.want)
			}
		})
	}
}

// tenant-root's context is what cozystack-basics wrote; only the text "true"
// entitles to vGPU.
func TestRootContext(t *testing.T) {
	for raw, vgpu := range map[string]bool{"true": true, `"true"`: true, `"false"`: false, `"True"`: false} {
		e := newEnv(t, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: rootNamespace, Name: valuesSecret},
			Data:       map[string][]byte{"values.yaml": []byte("_namespace:\n  host: example.org\n  etcd: tenant-root\n  allowedSchedulingClasses: [a]\n  vgpu: " + raw + "\n")},
		})
		got, err := rootContext(e.ctx, e.c)
		if err != nil {
			t.Fatal(err)
		}
		want := internalv1alpha1.TenantContext{Host: "example.org", Etcd: "tenant-root", AllowedSchedulingClasses: []string{"a"}, VGPU: vgpu}
		if !reflect.DeepEqual(*got, want) {
			t.Fatalf("vgpu %s: got %+v, want %+v", raw, *got, want)
		}
	}
}

// A claim records its context on its allocation and labels its namespace
// with it; a claim whose parent has no context yet waits for it.
func TestContextIsRecordedAndHandedDown(t *testing.T) {
	e := newEnv(t, claim("tenant-acme", "dev", "uid-1", map[string]any{"monitoring": true}))
	e.reconcile("tenant-acme", "dev")
	ns := e.getClaim("tenant-acme", "dev").Status.Namespace

	a := &internalv1alpha1.TenantAllocation{}
	if err := e.c.Get(e.ctx, client.ObjectKey{Name: ns}, a); err != nil {
		t.Fatal(err)
	}
	want := internalv1alpha1.TenantContext{Host: "dev.acme.example.org", Etcd: "tenant-root", Ingress: "tenant-root", Monitoring: ns, SeaweedFS: "tenant-root"}
	if a.Status.Context == nil || !reflect.DeepEqual(*a.Status.Context, want) {
		t.Fatalf("recorded context %+v, want %+v", a.Status.Context, want)
	}
	n := &corev1.Namespace{}
	if err := e.c.Get(e.ctx, client.ObjectKey{Name: ns}, n); err != nil {
		t.Fatal(err)
	}
	if n.Labels["namespace.cozystack.io/monitoring"] != ns || n.Labels["namespace.cozystack.io/host"] != "dev.acme.example.org" {
		t.Fatalf("context not on the namespace: %v", n.Labels)
	}

	// A grandchild created before its parent has a context waits.
	e2 := newEnv(t,
		&internalv1alpha1.TenantAllocation{ObjectMeta: metav1.ObjectMeta{Name: "tenant-acme-qqqqq"}, Spec: internalv1alpha1.TenantAllocationSpec{Parent: "tenant-acme", ClaimRef: internalv1alpha1.TenantClaimReference{Namespace: "tenant-acme", Name: "team"}}},
		claim("tenant-acme-qqqqq", "qa", "uid-2", nil))
	if res := e2.reconcile("tenant-acme-qqqqq", "qa"); res.RequeueAfter == 0 {
		t.Fatal("a claim under a parent without a context did not wait")
	}
	if err := e2.c.Get(e2.ctx, client.ObjectKey{Namespace: "tenant-acme-qqqqq", Name: "tenant-qa"}, &helmv2.HelmRelease{}); err == nil {
		t.Fatal("a tenant release was rendered without a context")
	}

	// The children of an allocation are looked at again when it changes.
	reqs := e.r.allocationToClaims(e.ctx, &internalv1alpha1.TenantAllocation{ObjectMeta: metav1.ObjectMeta{Name: "tenant-acme"}})
	found := false
	for _, r := range reqs {
		found = found || (r.Namespace == "tenant-acme" && r.Name == "dev")
	}
	if !found {
		t.Fatalf("a change of tenant-acme does not bring back its child: %v", reqs)
	}
}
