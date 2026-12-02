// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The Cozystack Authors.

package securitygroup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metainternal "k8s.io/apimachinery/pkg/apis/meta/internalversion"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/apiserver/pkg/registry/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	sdnv1alpha1 "github.com/cozystack/cozystack/pkg/apis/sdn/v1alpha1"
)

const testNamespace = "tenant-root"

func newTestREST(t *testing.T, policies ...*CiliumNetworkPolicy) *REST {
	t.Helper()

	scheme := runtime.NewScheme()
	if err := AddToScheme(scheme); err != nil {
		t.Fatalf("add cilium mirror to scheme: %v", err)
	}

	objs := make([]client.Object, 0, len(policies))
	for _, p := range policies {
		objs = append(objs, p)
	}
	fc := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(objs...).
		Build()

	return &REST{
		c: fc,
		w: fc,
		gvr: schema.GroupVersionResource{
			Group:    sdnv1alpha1.GroupName,
			Version:  "v1alpha1",
			Resource: sdnv1alpha1.SecurityGroupPluralName,
		},
	}
}

// markedPolicy is a CiliumNetworkPolicy carrying the SecurityGroup marker label.
func markedPolicy(name string) *CiliumNetworkPolicy {
	return &CiliumNetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: testNamespace,
			Labels:    map[string]string{sgLabelKey: sgLabelValue},
		},
	}
}

// unmarkedPolicy is a CiliumNetworkPolicy without the marker label (e.g. a
// platform tenant-isolation policy) that SecurityGroup must not surface.
func unmarkedPolicy(name string) *CiliumNetworkPolicy {
	return &CiliumNetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: testNamespace,
		},
	}
}

func sampleSpec() sdnv1alpha1.SecurityGroupSpec {
	return sdnv1alpha1.SecurityGroupSpec{
		Attachments: []sdnv1alpha1.ApplicationReference{
			{APIGroup: "apps.cozystack.io", Kind: "Postgres", Name: "db"},
		},
		Ingress: []sdnv1alpha1.IngressRule{
			{
				// Explicit APIGroup keeps the round-trip exact (an empty group is
				// surfaced as the defaulted apps.cozystack.io on read).
				FromApp:  []sdnv1alpha1.ApplicationReference{{APIGroup: "apps.cozystack.io", Kind: "Kubernetes", Name: "web"}},
				FromSG:   []string{"frontend"},
				FromCIDR: []string{"10.0.0.0/8"},
				ToPorts: []sdnv1alpha1.PortRule{
					{Ports: []sdnv1alpha1.PortProtocol{{Port: "5432", Protocol: "TCP"}}},
				},
			},
		},
		Egress: []sdnv1alpha1.EgressRule{
			{
				ToFQDNs: []sdnv1alpha1.FQDNSelector{{MatchPattern: "*.apt.example.org"}},
				ToCIDR:  []string{"192.0.2.0/24"},
			},
		},
	}
}

func ctxNS() context.Context {
	return request.WithNamespace(context.Background(), testNamespace)
}

func createSG(t *testing.T, r *REST, sg *sdnv1alpha1.SecurityGroup) *sdnv1alpha1.SecurityGroup {
	t.Helper()
	out, err := r.Create(ctxNS(), sg, nil, &metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("Create returned error: %v", err)
	}
	got, ok := out.(*sdnv1alpha1.SecurityGroup)
	if !ok {
		t.Fatalf("Create returned %T, want *SecurityGroup", out)
	}
	return got
}

func TestCreateTranslatesSpecAndMarksPolicy(t *testing.T) {
	r := newTestREST(t)

	in := &sdnv1alpha1.SecurityGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "sg-db", Namespace: testNamespace},
		Spec:       sampleSpec(),
	}
	got := createSG(t, r, in)

	// The returned SecurityGroup must not leak the internal marker label.
	if _, ok := got.Labels[sgLabelKey]; ok {
		t.Fatalf("Create leaked marker label into SecurityGroup view: %v", got.Labels)
	}

	// The backing CiliumNetworkPolicy must carry the marker label and the spec.
	np := &CiliumNetworkPolicy{}
	if err := r.c.Get(context.Background(), types.NamespacedName{Namespace: testNamespace, Name: "sg-db"}, np); err != nil {
		t.Fatalf("backing policy not found: %v", err)
	}
	if np.Labels[sgLabelKey] != sgLabelValue {
		t.Fatalf("backing policy missing marker label: %v", np.Labels)
	}
	if np.Spec == nil {
		t.Fatalf("backing policy has no spec")
	}
	// The endpointSelector must be the SecurityGroup's own membership label, not
	// any attached app's labels.
	wantSel := map[string]string{"securitygroup.sdn.cozystack.io/sg-db": ""}
	if !reflect.DeepEqual(np.Spec.EndpointSelector.MatchLabels, wantSel) {
		t.Fatalf("membership endpointSelector mismatch:\n got: %+v\nwant: %+v", np.Spec.EndpointSelector.MatchLabels, wantSel)
	}
	// The attachments are persisted as a storage-owned annotation on the backing
	// policy and hidden from the SecurityGroup view.
	if np.Annotations[attachmentsAnnotation] == "" {
		t.Fatalf("backing policy missing attachments annotation: %v", np.Annotations)
	}
	if _, ok := got.Annotations[attachmentsAnnotation]; ok {
		t.Fatalf("Create leaked attachments annotation into SecurityGroup view: %v", got.Annotations)
	}
	// fromApp projects to a lineage-label endpointSelector; fromSG to a
	// membership-label endpointSelector; fromCIDR carries over.
	ing := np.Spec.Ingress
	if len(ing) != 1 || len(ing[0].FromEndpoints) != 2 {
		t.Fatalf("ingress projection mismatch: %+v", ing)
	}
	wantApp := map[string]string{
		"apps.cozystack.io/application.group": "apps.cozystack.io",
		"apps.cozystack.io/application.kind":  "Kubernetes",
		"apps.cozystack.io/application.name":  "web",
	}
	if !reflect.DeepEqual(ing[0].FromEndpoints[0].MatchLabels, wantApp) {
		t.Fatalf("fromApp not projected to lineage labels: %+v", ing[0].FromEndpoints[0].MatchLabels)
	}
	wantSG := map[string]string{"securitygroup.sdn.cozystack.io/frontend": ""}
	if !reflect.DeepEqual(ing[0].FromEndpoints[1].MatchLabels, wantSG) {
		t.Fatalf("fromSG not projected to membership label: %+v", ing[0].FromEndpoints[1].MatchLabels)
	}
	if len(ing[0].FromCIDR) != 1 || ing[0].FromCIDR[0] != "10.0.0.0/8" {
		t.Fatalf("fromCIDR not carried over: %+v", ing[0].FromCIDR)
	}
}

func TestCreateGetSpecRoundTrip(t *testing.T) {
	r := newTestREST(t)
	in := &sdnv1alpha1.SecurityGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "sg-db", Namespace: testNamespace},
		Spec:       sampleSpec(),
	}
	createSG(t, r, in)

	out, err := r.Get(ctxNS(), "sg-db", &metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Get returned error: %v", err)
	}
	got := out.(*sdnv1alpha1.SecurityGroup)
	if !reflect.DeepEqual(got.Spec, sampleSpec()) {
		t.Fatalf("spec round-trip mismatch:\n got: %+v\nwant: %+v", got.Spec, sampleSpec())
	}
}

func TestFQDNProjectionAddsDNSVisibility(t *testing.T) {
	// Cilium only learns FQDN mappings from DNS traffic redirected to its proxy.
	// The tenant-facing API has no rules.dns field, so the backing policy must add
	// the CoreDNS visibility rule itself and hide that implementation detail on read.
	r := newTestREST(t)
	in := &sdnv1alpha1.SecurityGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "sg-fqdn", Namespace: testNamespace},
		Spec: sdnv1alpha1.SecurityGroupSpec{
			Egress: []sdnv1alpha1.EgressRule{
				{ToFQDNs: []sdnv1alpha1.FQDNSelector{{MatchName: "api.example.org"}}},
				{ToFQDNs: []sdnv1alpha1.FQDNSelector{{MatchPattern: "*.example.org"}}},
			},
		},
	}
	createSG(t, r, in)

	spec := specWire(t, getBackingPolicy(t, r, "sg-fqdn"))
	egress, ok := spec["egress"].([]any)
	if !ok || len(egress) != 3 {
		t.Fatalf("FQDN policy must add exactly one DNS visibility rule: %v", spec["egress"])
	}
	wantDNSRule := map[string]any{
		"toEndpoints": []any{map[string]any{
			"matchLabels": map[string]any{
				"k8s:k8s-app":                     "kube-dns",
				"k8s:io.kubernetes.pod.namespace": "kube-system",
			},
		}},
		"toPorts": []any{map[string]any{
			"ports": []any{
				map[string]any{"port": "53", "protocol": "UDP"},
				map[string]any{"port": "53", "protocol": "TCP"},
			},
			"rules": map[string]any{
				"dns": []any{map[string]any{"matchPattern": "*"}},
			},
		}},
	}
	if !reflect.DeepEqual(egress[2], wantDNSRule) {
		t.Fatalf("generated DNS visibility rule mismatch:\n got: %#v\nwant: %#v", egress[2], wantDNSRule)
	}

	out, err := r.Get(ctxNS(), "sg-fqdn", &metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Get returned error: %v", err)
	}
	if got := out.(*sdnv1alpha1.SecurityGroup).Spec; !reflect.DeepEqual(got, in.Spec) {
		t.Fatalf("DNS visibility rule leaked into SecurityGroup round-trip:\n got: %+v\nwant: %+v", got, in.Spec)
	}
}

func TestMigrateDNSVisibilityUpgradesExistingPolicies(t *testing.T) {
	legacy := markedPolicy("sg-legacy")
	legacy.Spec = &CiliumNetworkPolicySpec{
		EndpointSelector: buildEndpointSelector(legacy.Name),
		Egress: []CiliumEgressRule{{
			ToFQDNs: []sdnv1alpha1.FQDNSelector{{MatchName: "api.example.org"}},
		}},
	}
	current := legacy.DeepCopy()
	current.Name = "sg-current"
	current.Spec.Egress = append(current.Spec.Egress, dnsVisibilityRule())
	nonFQDN := markedPolicy("sg-cidr")
	nonFQDN.Spec = &CiliumNetworkPolicySpec{
		EndpointSelector: buildEndpointSelector(nonFQDN.Name),
		Egress:           []CiliumEgressRule{{ToCIDR: []string{"192.0.2.0/24"}}},
	}
	unmarked := unmarkedPolicy("sg-unmarked")
	unmarked.Spec = legacy.Spec.DeepCopy()
	r := newTestREST(t, legacy, current, nonFQDN, unmarked)

	if err := MigrateDNSVisibility(context.Background(), r.c); err != nil {
		t.Fatalf("MigrateDNSVisibility returned error: %v", err)
	}

	legacy = getBackingPolicy(t, r, "sg-legacy")
	if len(legacy.Spec.Egress) != 2 || !reflect.DeepEqual(legacy.Spec.Egress[1], dnsVisibilityRule()) {
		t.Fatalf("legacy FQDN policy did not gain exactly one DNS helper: %+v", legacy.Spec.Egress)
	}
	current = getBackingPolicy(t, r, "sg-current")
	if len(current.Spec.Egress) != 2 {
		t.Fatalf("migration duplicated an existing DNS helper: %+v", current.Spec.Egress)
	}
	nonFQDN = getBackingPolicy(t, r, "sg-cidr")
	if len(nonFQDN.Spec.Egress) != 1 {
		t.Fatalf("migration changed a non-FQDN policy: %+v", nonFQDN.Spec.Egress)
	}
	unmarked = getBackingPolicy(t, r, "sg-unmarked")
	if len(unmarked.Spec.Egress) != 1 {
		t.Fatalf("migration changed an unmarked policy: %+v", unmarked.Spec.Egress)
	}
}

func TestMigrateDNSVisibilityIgnoresConcurrentDeletion(t *testing.T) {
	legacy := markedPolicy("sg-legacy")
	legacy.Spec = &CiliumNetworkPolicySpec{
		EndpointSelector: buildEndpointSelector(legacy.Name),
		Egress: []CiliumEgressRule{{
			ToFQDNs: []sdnv1alpha1.FQDNSelector{{MatchName: "api.example.org"}},
		}},
	}
	r := newTestREST(t, legacy)
	updated := false
	c := interceptor.NewClient(r.c.(client.WithWatch), interceptor.Funcs{
		Update: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.UpdateOption) error {
			updated = true
			return apierrors.NewNotFound(schema.GroupResource{Group: "cilium.io", Resource: "ciliumnetworkpolicies"}, obj.GetName())
		},
	})

	if err := MigrateDNSVisibility(context.Background(), c); err != nil {
		t.Fatalf("concurrent deletion must not abort migration: %v", err)
	}
	if !updated {
		t.Fatal("migration did not attempt to update the legacy policy")
	}
}

func TestMigrateDNSVisibilityPreservesRawPolicyFields(t *testing.T) {
	legacy := markedPolicy("sg-legacy")
	legacy.Spec = &CiliumNetworkPolicySpec{
		EndpointSelector: buildEndpointSelector(legacy.Name),
		Egress: []CiliumEgressRule{{
			ToFQDNs: []sdnv1alpha1.FQDNSelector{{MatchName: "api.example.org"}},
		}},
	}
	r := newTestREST(t, legacy)
	raw := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": cnpAPIVersionFull,
		"kind":       cnpKind,
		"metadata": map[string]any{
			"name":            legacy.Name,
			"namespace":       legacy.Namespace,
			"resourceVersion": "17",
			"labels":          map[string]any{sgLabelKey: sgLabelValue},
			"annotations":     map[string]any{"operator.example.io/retained": "true"},
		},
		"spec": map[string]any{
			"endpointSelector": map[string]any{"matchLabels": map[string]any{membershipLabelKey(legacy.Name): ""}},
			"egress": []any{map[string]any{
				"toFQDNs":   []any{map[string]any{"matchName": "api.example.org"}},
				"toCIDRSet": []any{map[string]any{"cidrGroupRef": "operator-managed"}},
			}},
			"egressDeny": []any{map[string]any{"toCIDR": []any{"198.51.100.0/24"}}},
		},
	}}
	expected := raw.DeepCopy()
	helper := dnsVisibilityRule()
	rawHelper, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&helper)
	if err != nil {
		t.Fatalf("convert expected DNS helper: %v", err)
	}
	egress, _, err := unstructured.NestedSlice(expected.Object, "spec", "egress")
	if err != nil {
		t.Fatalf("read expected egress: %v", err)
	}
	if err := unstructured.SetNestedSlice(expected.Object, append(egress, rawHelper), "spec", "egress"); err != nil {
		t.Fatalf("set expected egress: %v", err)
	}

	updated := false
	c := interceptor.NewClient(r.c.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if u, ok := obj.(*unstructured.Unstructured); ok {
				u.Object = runtime.DeepCopyJSON(raw.Object)
				return nil
			}
			return cl.Get(ctx, key, obj, opts...)
		},
		Update: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.UpdateOption) error {
			updated = true
			u, ok := obj.(*unstructured.Unstructured)
			if !ok {
				t.Fatalf("migration used typed %T for a full update; raw Cilium fields would be dropped", obj)
			}
			if !reflect.DeepEqual(u.Object, expected.Object) {
				t.Fatalf("migration changed raw fields beyond the generated helper:\n got: %#v\nwant: %#v", u.Object, expected.Object)
			}
			return nil
		},
	})

	if err := MigrateDNSVisibility(context.Background(), c); err != nil {
		t.Fatalf("MigrateDNSVisibility returned error: %v", err)
	}
	if !updated {
		t.Fatal("migration did not attempt to update the legacy policy")
	}
}

func TestNonFQDNProjectionAddsNoDNSVisibility(t *testing.T) {
	r := newTestREST(t)
	createSG(t, r, sgWithEgress("sg-cidr", sdnv1alpha1.EgressRule{ToCIDR: []string{"192.0.2.0/24"}}))

	spec := specWire(t, getBackingPolicy(t, r, "sg-cidr"))
	if egress, _ := spec["egress"].([]any); len(egress) != 1 {
		t.Fatalf("non-FQDN policy must not gain a DNS visibility rule: %v", spec["egress"])
	}
}

func TestEgressPeerProjectionRoundTrip(t *testing.T) {
	// Egress toApp/toSG peers mirror the ingress fromApp/fromSG path: toApp
	// projects to a lineage-label endpointSelector and toSG to the referenced
	// group's membership-label endpointSelector, and both reconstruct on read. A
	// mistake here would point an egress allow at the wrong endpoints — a real
	// network-policy consequence — so the path is pinned end to end, symmetric to
	// the ingress coverage.
	r := newTestREST(t)
	in := &sdnv1alpha1.SecurityGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "sg-egress", Namespace: testNamespace},
		Spec: sdnv1alpha1.SecurityGroupSpec{
			Attachments: []sdnv1alpha1.ApplicationReference{{APIGroup: "apps.cozystack.io", Kind: "Postgres", Name: "db"}},
			Egress: []sdnv1alpha1.EgressRule{
				{
					ToApp: []sdnv1alpha1.ApplicationReference{{APIGroup: "apps.cozystack.io", Kind: "Kubernetes", Name: "web"}},
					ToSG:  []string{"frontend"},
					ToPorts: []sdnv1alpha1.PortRule{
						{Ports: []sdnv1alpha1.PortProtocol{{Port: "5432", Protocol: "TCP"}}},
					},
				},
			},
		},
	}
	createSG(t, r, in)

	np := &CiliumNetworkPolicy{}
	if err := r.c.Get(context.Background(), types.NamespacedName{Namespace: testNamespace, Name: "sg-egress"}, np); err != nil {
		t.Fatalf("backing policy not found: %v", err)
	}
	eg := np.Spec.Egress
	if len(eg) != 1 || len(eg[0].ToEndpoints) != 2 {
		t.Fatalf("egress projection mismatch: %+v", eg)
	}
	wantApp := map[string]string{
		"apps.cozystack.io/application.group": "apps.cozystack.io",
		"apps.cozystack.io/application.kind":  "Kubernetes",
		"apps.cozystack.io/application.name":  "web",
	}
	if !reflect.DeepEqual(eg[0].ToEndpoints[0].MatchLabels, wantApp) {
		t.Fatalf("toApp not projected to lineage labels: %+v", eg[0].ToEndpoints[0].MatchLabels)
	}
	wantSG := map[string]string{"securitygroup.sdn.cozystack.io/frontend": ""}
	if !reflect.DeepEqual(eg[0].ToEndpoints[1].MatchLabels, wantSG) {
		t.Fatalf("toSG not projected to membership label: %+v", eg[0].ToEndpoints[1].MatchLabels)
	}

	// The SecurityGroup view reconstructs toApp/toSG (and the carried port) from
	// the backing endpoint selectors, round-tripping exactly.
	out, err := r.Get(ctxNS(), "sg-egress", &metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Get returned error: %v", err)
	}
	got := out.(*sdnv1alpha1.SecurityGroup)
	if !reflect.DeepEqual(got.Spec.Egress, in.Spec.Egress) {
		t.Fatalf("egress peer round-trip mismatch:\n got: %+v\nwant: %+v", got.Spec.Egress, in.Spec.Egress)
	}
}

func TestCreateDefaultsAttachmentAPIGroup(t *testing.T) {
	r := newTestREST(t)
	in := &sdnv1alpha1.SecurityGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "sg-db", Namespace: testNamespace},
		Spec: sdnv1alpha1.SecurityGroupSpec{
			Attachments: []sdnv1alpha1.ApplicationReference{{Kind: "Postgres", Name: "db"}},
		},
	}
	createSG(t, r, in)

	// The backing policy's attachments annotation defaults the empty APIGroup to
	// apps.cozystack.io so the controller resolves the right lineage labels.
	np := &CiliumNetworkPolicy{}
	if err := r.c.Get(context.Background(), types.NamespacedName{Namespace: testNamespace, Name: "sg-db"}, np); err != nil {
		t.Fatalf("backing policy not found: %v", err)
	}
	att := decodeAttachments(np.Annotations[attachmentsAnnotation])
	if len(att) != 1 || att[0].APIGroup != "apps.cozystack.io" {
		t.Fatalf("attachment APIGroup not defaulted: %+v", att)
	}
}

func TestEndpointSelectorIsMembershipLabel(t *testing.T) {
	r := newTestREST(t)
	createSG(t, r, &sdnv1alpha1.SecurityGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "sg-db", Namespace: testNamespace},
		Spec: sdnv1alpha1.SecurityGroupSpec{
			Attachments: []sdnv1alpha1.ApplicationReference{{Kind: "Postgres", Name: "db"}},
		},
	})

	np := &CiliumNetworkPolicy{}
	if err := r.c.Get(context.Background(), types.NamespacedName{Namespace: testNamespace, Name: "sg-db"}, np); err != nil {
		t.Fatalf("backing policy not found: %v", err)
	}
	want := map[string]string{"securitygroup.sdn.cozystack.io/sg-db": ""}
	if np.Spec == nil || !reflect.DeepEqual(np.Spec.EndpointSelector.MatchLabels, want) {
		t.Fatalf("membership endpointSelector = %+v, want matchLabels %+v", np.Spec, want)
	}
	if len(np.Spec.EndpointSelector.MatchExpressions) != 0 {
		t.Fatalf("membership endpointSelector must carry no matchExpressions: %+v", np.Spec.EndpointSelector.MatchExpressions)
	}
}

func TestGetUnmarkedPolicyIsNotFound(t *testing.T) {
	r := newTestREST(t, unmarkedPolicy("tenant-isolation"))
	_, err := r.Get(ctxNS(), "tenant-isolation", &metav1.GetOptions{})
	if !apierrors.IsNotFound(err) {
		t.Fatalf("Get of unmarked policy: got err %v, want NotFound", err)
	}
}

func TestListReturnsOnlyMarkedPolicies(t *testing.T) {
	r := newTestREST(t,
		markedPolicy("sg-b"),
		markedPolicy("sg-a"),
		unmarkedPolicy("tenant-isolation"),
	)

	out, err := r.List(ctxNS(), &metainternal.ListOptions{})
	if err != nil {
		t.Fatalf("List returned error: %v", err)
	}
	list := out.(*sdnv1alpha1.SecurityGroupList)

	names := make([]string, len(list.Items))
	for i, it := range list.Items {
		names[i] = it.Name
		if _, ok := it.Labels[sgLabelKey]; ok {
			t.Fatalf("List leaked marker label for %q", it.Name)
		}
	}
	// List must exclude the unmarked policy and be sorted by name.
	want := []string{"sg-a", "sg-b"}
	if !sort.StringsAreSorted(names) || !reflect.DeepEqual(names, want) {
		t.Fatalf("List names = %v, want sorted %v", names, want)
	}
}

func TestUpdateModifiesSpec(t *testing.T) {
	r := newTestREST(t)
	createSG(t, r, &sdnv1alpha1.SecurityGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "sg-db", Namespace: testNamespace},
		Spec:       sampleSpec(),
	})

	updated := &sdnv1alpha1.SecurityGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "sg-db", Namespace: testNamespace},
		Spec: sdnv1alpha1.SecurityGroupSpec{
			Attachments: []sdnv1alpha1.ApplicationReference{{APIGroup: "apps.cozystack.io", Kind: "Postgres", Name: "db"}},
			Ingress: []sdnv1alpha1.IngressRule{
				{ToPorts: []sdnv1alpha1.PortRule{{Ports: []sdnv1alpha1.PortProtocol{{Port: "6379", Protocol: "TCP"}}}}},
			},
		},
	}
	out, created, err := r.Update(ctxNS(), "sg-db",
		rest.DefaultUpdatedObjectInfo(updated), nil, nil, false, &metav1.UpdateOptions{})
	if err != nil {
		t.Fatalf("Update returned error: %v", err)
	}
	if created {
		t.Fatalf("Update reported created=true for an existing object")
	}
	got := out.(*sdnv1alpha1.SecurityGroup)
	if !reflect.DeepEqual(got.Spec, updated.Spec) {
		t.Fatalf("Update spec mismatch:\n got: %+v\nwant: %+v", got.Spec, updated.Spec)
	}
}

func TestDeleteUnmarkedPolicyIsNotFound(t *testing.T) {
	r := newTestREST(t, unmarkedPolicy("tenant-isolation"))
	_, _, err := r.Delete(ctxNS(), "tenant-isolation", nil, &metav1.DeleteOptions{})
	if !apierrors.IsNotFound(err) {
		t.Fatalf("Delete of unmarked policy: got err %v, want NotFound", err)
	}
}

func TestDeleteRemovesBackingPolicy(t *testing.T) {
	r := newTestREST(t, markedPolicy("sg-db"))
	_, deleted, err := r.Delete(ctxNS(), "sg-db", nil, &metav1.DeleteOptions{})
	if err != nil {
		t.Fatalf("Delete returned error: %v", err)
	}
	if !deleted {
		t.Fatalf("Delete reported deleted=false")
	}
	np := &CiliumNetworkPolicy{}
	err = r.c.Get(context.Background(), types.NamespacedName{Namespace: testNamespace, Name: "sg-db"}, np)
	if !apierrors.IsNotFound(err) {
		t.Fatalf("backing policy still present after delete: err=%v", err)
	}
}

func TestDeleteWithFinalizerReportsAsync(t *testing.T) {
	// The backing policy carries the membership finalizer, so deleting it is
	// asynchronous: it gets a deletionTimestamp and survives until the controller
	// strips the member-pod labels and clears the finalizer. The storage must
	// report this per the rest.GracefulDeleter contract — deleted=false plus the
	// terminating object — so the endpoint emits 202 Accepted, not a 200 that
	// claims the object is already gone.
	cnp := markedPolicy("sg-db")
	cnp.Finalizers = []string{sdnv1alpha1.MembershipFinalizer}
	r := newTestREST(t, cnp)

	obj, deleted, err := r.Delete(ctxNS(), "sg-db", nil, &metav1.DeleteOptions{})
	if err != nil {
		t.Fatalf("Delete returned error: %v", err)
	}
	if deleted {
		t.Fatalf("Delete of a finalizer-guarded policy reported deleted=true; want false (async)")
	}
	sg, ok := obj.(*sdnv1alpha1.SecurityGroup)
	if !ok {
		t.Fatalf("Delete returned %T, want *SecurityGroup", obj)
	}
	if sg.DeletionTimestamp == nil {
		t.Fatalf("async delete must surface the terminating object with a deletionTimestamp: %+v", sg)
	}

	// The backing policy must still be retrievable while the finalizer holds it.
	np := &CiliumNetworkPolicy{}
	if err := r.c.Get(context.Background(), types.NamespacedName{Namespace: testNamespace, Name: "sg-db"}, np); err != nil {
		t.Fatalf("policy hard-deleted despite a pending finalizer: %v", err)
	}
}

func TestDeleteDryRunReportsPolicyWithoutFinalizerAsInstant(t *testing.T) {
	// A dry-run delete must report what a real delete would do without re-reading
	// the object: for a finalizer-less policy the real delete is instant, so the
	// dry-run reports deleted=true. (Re-reading after the delete would see the
	// dry-run-preserved object and wrongly report it as still present / async.)
	r := newTestREST(t, markedPolicy("sg-db"))
	_, deleted, err := r.Delete(ctxNS(), "sg-db", nil, &metav1.DeleteOptions{DryRun: []string{metav1.DryRunAll}})
	if err != nil {
		t.Fatalf("dry-run Delete returned error: %v", err)
	}
	if !deleted {
		t.Fatalf("dry-run Delete of a finalizer-less policy reported deleted=false; want true (instant)")
	}

	// Explicitly disabled orphaning must not synthesize a finalizer either; the
	// dry-run object survives, so the same storage serves the second call.
	orphanDisabled := false
	//nolint:staticcheck // SA1019: the apiserver still honours the deprecated OrphanDependents, so the dry-run mirror is exercised with it.
	_, deleted, err = r.Delete(ctxNS(), "sg-db", nil, &metav1.DeleteOptions{DryRun: []string{metav1.DryRunAll}, OrphanDependents: &orphanDisabled})
	if err != nil {
		t.Fatalf("dry-run Delete with orphanDependents=false returned error: %v", err)
	}
	if !deleted {
		t.Fatalf("dry-run Delete with orphanDependents=false reported deleted=false; want true (instant)")
	}
}

func TestDeleteDryRunReportsProspectiveAsyncState(t *testing.T) {
	foreground := metav1.DeletePropagationForeground
	orphan := metav1.DeletePropagationOrphan
	orphanDependents := true
	tests := []struct {
		name              string
		initialFinalizers []string
		options           *metav1.DeleteOptions
		wantFinalizer     string
		absentFinalizer   string
	}{
		{
			name:              "existing membership finalizer",
			initialFinalizers: []string{sdnv1alpha1.MembershipFinalizer},
			options:           &metav1.DeleteOptions{DryRun: []string{metav1.DryRunAll}},
			wantFinalizer:     sdnv1alpha1.MembershipFinalizer,
		},
		{
			name:          "foreground propagation",
			options:       &metav1.DeleteOptions{DryRun: []string{metav1.DryRunAll}, PropagationPolicy: &foreground},
			wantFinalizer: metav1.FinalizerDeleteDependents,
		},
		{
			name:          "orphan propagation",
			options:       &metav1.DeleteOptions{DryRun: []string{metav1.DryRunAll}, PropagationPolicy: &orphan},
			wantFinalizer: metav1.FinalizerOrphanDependents,
		},
		{
			name: "explicit orphanDependents",
			//nolint:staticcheck // SA1019: the apiserver still honours the deprecated OrphanDependents, so the dry-run mirror is exercised with it.
			options:       &metav1.DeleteOptions{DryRun: []string{metav1.DryRunAll}, OrphanDependents: &orphanDependents},
			wantFinalizer: metav1.FinalizerOrphanDependents,
		},
		{
			name:              "pre-existing orphan finalizer preserved without explicit policy",
			initialFinalizers: []string{metav1.FinalizerOrphanDependents},
			options:           &metav1.DeleteOptions{DryRun: []string{metav1.DryRunAll}},
			wantFinalizer:     metav1.FinalizerOrphanDependents,
		},
		{
			name:              "pre-existing foregroundDeletion finalizer preserved without explicit policy",
			initialFinalizers: []string{metav1.FinalizerDeleteDependents},
			options:           &metav1.DeleteOptions{DryRun: []string{metav1.DryRunAll}},
			wantFinalizer:     metav1.FinalizerDeleteDependents,
		},
		{
			name:              "conflicting explicit policy replaces the pre-existing GC finalizer",
			initialFinalizers: []string{metav1.FinalizerOrphanDependents},
			options:           &metav1.DeleteOptions{DryRun: []string{metav1.DryRunAll}, PropagationPolicy: &foreground},
			wantFinalizer:     metav1.FinalizerDeleteDependents,
			absentFinalizer:   metav1.FinalizerOrphanDependents,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cnp := markedPolicy("sg-db")
			cnp.Finalizers = append([]string(nil), tt.initialFinalizers...)
			r := newTestREST(t, cnp)

			obj, deleted, err := r.Delete(ctxNS(), "sg-db", nil, tt.options)
			if err != nil {
				t.Fatalf("dry-run Delete returned error: %v", err)
			}
			if deleted {
				t.Fatal("dry-run Delete reported deleted=true for a prospective finalizer-held delete")
			}
			sg, ok := obj.(*sdnv1alpha1.SecurityGroup)
			if !ok {
				t.Fatalf("dry-run Delete returned %T, want *SecurityGroup", obj)
			}
			if sg.DeletionTimestamp == nil || !hasFinalizer(sg.Finalizers, tt.wantFinalizer) {
				t.Fatalf("prospective result missing deletion state: timestamp=%v finalizers=%v", sg.DeletionTimestamp, sg.Finalizers)
			}
			if tt.absentFinalizer != "" && hasFinalizer(sg.Finalizers, tt.absentFinalizer) {
				t.Fatalf("prospective result kept the finalizer the explicit policy replaces: finalizers=%v", sg.Finalizers)
			}

			stored := &CiliumNetworkPolicy{}
			if err := r.c.Get(context.Background(), types.NamespacedName{Namespace: testNamespace, Name: "sg-db"}, stored); err != nil {
				t.Fatalf("dry-run changed object existence: %v", err)
			}
			if stored.DeletionTimestamp != nil || !reflect.DeepEqual(stored.Finalizers, tt.initialFinalizers) {
				t.Fatalf("dry-run persisted prospective state: timestamp=%v finalizers=%v", stored.DeletionTimestamp, stored.Finalizers)
			}
		})
	}
}

func TestCreateOverExistingUnmarkedPolicyFails(t *testing.T) {
	r := newTestREST(t, unmarkedPolicy("tenant-isolation"))

	in := &sdnv1alpha1.SecurityGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "tenant-isolation", Namespace: testNamespace},
		Spec:       sampleSpec(),
	}
	_, err := r.Create(ctxNS(), in, nil, &metav1.CreateOptions{})
	if !apierrors.IsAlreadyExists(err) {
		t.Fatalf("Create over unmarked policy: got err %v, want AlreadyExists", err)
	}

	// The platform policy must be left untouched (no marker, no spec).
	np := &CiliumNetworkPolicy{}
	if err := r.c.Get(context.Background(), types.NamespacedName{Namespace: testNamespace, Name: "tenant-isolation"}, np); err != nil {
		t.Fatalf("unmarked policy disappeared: %v", err)
	}
	if _, ok := np.Labels[sgLabelKey]; ok {
		t.Fatalf("Create hijacked the unmarked platform policy with the marker label: %v", np.Labels)
	}
	if np.Spec != nil {
		t.Fatalf("Create clobbered the unmarked platform policy spec: %+v", np.Spec)
	}
}

func TestUpdateForceCreateOverUnmarkedPolicyDoesNotClobber(t *testing.T) {
	r := newTestREST(t, unmarkedPolicy("tenant-isolation"))

	in := &sdnv1alpha1.SecurityGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "tenant-isolation", Namespace: testNamespace},
		Spec:       sampleSpec(),
	}
	_, _, err := r.Update(ctxNS(), "tenant-isolation",
		rest.DefaultUpdatedObjectInfo(in), nil, nil, true, &metav1.UpdateOptions{})
	if !apierrors.IsNotFound(err) {
		t.Fatalf("Update force-create over unmarked policy: got err %v, want NotFound", err)
	}

	np := &CiliumNetworkPolicy{}
	if err := r.c.Get(context.Background(), types.NamespacedName{Namespace: testNamespace, Name: "tenant-isolation"}, np); err != nil {
		t.Fatalf("unmarked policy disappeared: %v", err)
	}
	if _, ok := np.Labels[sgLabelKey]; ok {
		t.Fatalf("Update hijacked the unmarked platform policy with the marker label: %v", np.Labels)
	}
	if np.Spec != nil {
		t.Fatalf("Update clobbered the unmarked platform policy spec: %+v", np.Spec)
	}
}

func TestUpdateForceCreateOnAbsentObjectCreates(t *testing.T) {
	r := newTestREST(t)
	in := &sdnv1alpha1.SecurityGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "sg-db", Namespace: testNamespace},
		Spec:       sampleSpec(),
	}
	out, created, err := r.Update(ctxNS(), "sg-db",
		rest.DefaultUpdatedObjectInfo(in), nil, nil, true, &metav1.UpdateOptions{})
	if err != nil {
		t.Fatalf("Update force-create returned error: %v", err)
	}
	if !created {
		t.Fatalf("Update force-create on absent object reported created=false")
	}
	got := out.(*sdnv1alpha1.SecurityGroup)
	if !reflect.DeepEqual(got.Spec, sampleSpec()) {
		t.Fatalf("force-create spec mismatch:\n got: %+v\nwant: %+v", got.Spec, sampleSpec())
	}
	np := &CiliumNetworkPolicy{}
	if err := r.c.Get(context.Background(), types.NamespacedName{Namespace: testNamespace, Name: "sg-db"}, np); err != nil {
		t.Fatalf("backing policy not created: %v", err)
	}
	if np.Labels[sgLabelKey] != sgLabelValue {
		t.Fatalf("force-created policy missing marker label: %v", np.Labels)
	}
}

func TestListFieldSelectorByName(t *testing.T) {
	r := newTestREST(t, markedPolicy("sg-a"), markedPolicy("sg-b"))

	out, err := r.List(ctxNS(), &metainternal.ListOptions{
		FieldSelector: fields.SelectorFromSet(fields.Set{"metadata.name": "sg-a"}),
	})
	if err != nil {
		t.Fatalf("List returned error: %v", err)
	}
	list := out.(*sdnv1alpha1.SecurityGroupList)
	if len(list.Items) != 1 || list.Items[0].Name != "sg-a" {
		names := make([]string, len(list.Items))
		for i, it := range list.Items {
			names[i] = it.Name
		}
		t.Fatalf("field-selector metadata.name=sg-a: got %v, want [sg-a]", names)
	}
}

func TestConvertToTable(t *testing.T) {
	r := newTestREST(t)

	list := &sdnv1alpha1.SecurityGroupList{Items: []sdnv1alpha1.SecurityGroup{
		{ObjectMeta: metav1.ObjectMeta{Name: "sg-a"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "sg-b"}},
	}}
	tbl, err := r.ConvertToTable(context.Background(), list, nil)
	if err != nil {
		t.Fatalf("ConvertToTable(list) error: %v", err)
	}
	if len(tbl.Rows) != 2 || len(tbl.ColumnDefinitions) != 2 {
		t.Fatalf("ConvertToTable(list): rows=%d cols=%d, want 2/2", len(tbl.Rows), len(tbl.ColumnDefinitions))
	}

	single := &sdnv1alpha1.SecurityGroup{ObjectMeta: metav1.ObjectMeta{Name: "sg-a"}}
	tbl, err = r.ConvertToTable(context.Background(), single, nil)
	if err != nil {
		t.Fatalf("ConvertToTable(single) error: %v", err)
	}
	if len(tbl.Rows) != 1 {
		t.Fatalf("ConvertToTable(single): rows=%d, want 1", len(tbl.Rows))
	}

	if _, err := r.ConvertToTable(context.Background(), &metav1.Status{}, nil); err == nil {
		t.Fatalf("ConvertToTable(unexpected type): expected an error, got nil")
	}
}

func TestCreateValidationRejected(t *testing.T) {
	r := newTestREST(t)
	denied := func(_ context.Context, _ runtime.Object) error { return errors.New("denied by admission") }

	in := &sdnv1alpha1.SecurityGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "sg-db", Namespace: testNamespace},
		Spec:       sampleSpec(),
	}
	if _, err := r.Create(ctxNS(), in, denied, &metav1.CreateOptions{}); err == nil {
		t.Fatalf("Create: expected admission rejection, got nil")
	}
	// Nothing must have been persisted.
	np := &CiliumNetworkPolicy{}
	err := r.c.Get(context.Background(), types.NamespacedName{Namespace: testNamespace, Name: "sg-db"}, np)
	if !apierrors.IsNotFound(err) {
		t.Fatalf("Create persisted a policy despite admission rejection: err=%v", err)
	}
}

func TestUpdateValidationRejected(t *testing.T) {
	r := newTestREST(t, markedPolicy("sg-db"))
	denied := func(_ context.Context, _, _ runtime.Object) error { return errors.New("denied by admission") }

	in := &sdnv1alpha1.SecurityGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "sg-db", Namespace: testNamespace},
		Spec:       sampleSpec(),
	}
	if _, _, err := r.Update(ctxNS(), "sg-db",
		rest.DefaultUpdatedObjectInfo(in), nil, denied, false, &metav1.UpdateOptions{}); err == nil {
		t.Fatalf("Update: expected admission rejection, got nil")
	}
}

func TestDeleteValidationRejected(t *testing.T) {
	r := newTestREST(t, markedPolicy("sg-db"))
	denied := func(_ context.Context, _ runtime.Object) error { return errors.New("denied by admission") }

	if _, _, err := r.Delete(ctxNS(), "sg-db", denied, &metav1.DeleteOptions{}); err == nil {
		t.Fatalf("Delete: expected admission rejection, got nil")
	}
	// The policy must still exist.
	np := &CiliumNetworkPolicy{}
	if err := r.c.Get(context.Background(), types.NamespacedName{Namespace: testNamespace, Name: "sg-db"}, np); err != nil {
		t.Fatalf("Delete removed the policy despite admission rejection: %v", err)
	}
}

// assertVisibleAndMarked verifies the named SecurityGroup is retrievable through
// the API (not orphaned) and that its backing policy carries the marker.
func assertVisibleAndMarked(t *testing.T, r *REST, name string) {
	t.Helper()
	if _, err := r.Get(ctxNS(), name, &metav1.GetOptions{}); err != nil {
		t.Fatalf("Get(%q): policy was orphaned from the SecurityGroup view: %v", name, err)
	}
	np := &CiliumNetworkPolicy{}
	if err := r.c.Get(context.Background(), types.NamespacedName{Namespace: testNamespace, Name: name}, np); err != nil {
		t.Fatalf("backing policy %q not found: %v", name, err)
	}
	if np.Labels[sgLabelKey] != sgLabelValue {
		t.Fatalf("marker label was overwritten on %q: %v", name, np.Labels)
	}
}

func TestCreateCannotOverrideMarkerLabel(t *testing.T) {
	// A tenant has full write on securitygroups, so they could try to overwrite
	// the storage-owned marker via spec labels and orphan an enforced policy.
	for _, badValue := range []string{"false", "anything"} {
		r := newTestREST(t)
		in := &sdnv1alpha1.SecurityGroup{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "sg-db",
				Namespace: testNamespace,
				Labels:    map[string]string{sgLabelKey: badValue},
			},
			Spec: sampleSpec(),
		}
		if _, err := r.Create(ctxNS(), in, nil, &metav1.CreateOptions{}); err != nil {
			t.Fatalf("Create with marker=%q returned error: %v", badValue, err)
		}
		assertVisibleAndMarked(t, r, "sg-db")
	}
}

func TestUpdateCannotOverrideMarkerLabel(t *testing.T) {
	r := newTestREST(t, markedPolicy("sg-db"))
	in := &sdnv1alpha1.SecurityGroup{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "sg-db",
			Namespace: testNamespace,
			Labels:    map[string]string{sgLabelKey: "false"},
		},
		Spec: sampleSpec(),
	}
	if _, _, err := r.Update(ctxNS(), "sg-db",
		rest.DefaultUpdatedObjectInfo(in), nil, nil, false, &metav1.UpdateOptions{}); err != nil {
		t.Fatalf("Update returned error: %v", err)
	}
	assertVisibleAndMarked(t, r, "sg-db")
}

func TestUpdateReplacesLabelsAndAnnotations(t *testing.T) {
	r := newTestREST(t)

	// Seed via Create so the backing policy carries a user label and annotation.
	createSG(t, r, &sdnv1alpha1.SecurityGroup{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "sg-db",
			Namespace:   testNamespace,
			Labels:      map[string]string{"team": "data"},
			Annotations: map[string]string{"note": "keep-me-not"},
		},
		Spec: sampleSpec(),
	})

	// Update with the label and annotation removed — Kubernetes replace semantics
	// require them to disappear, not linger from the previous object.
	updated := &sdnv1alpha1.SecurityGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "sg-db", Namespace: testNamespace},
		Spec:       sampleSpec(),
	}
	out, _, err := r.Update(ctxNS(), "sg-db",
		rest.DefaultUpdatedObjectInfo(updated), nil, nil, false, &metav1.UpdateOptions{})
	if err != nil {
		t.Fatalf("Update returned error: %v", err)
	}
	got := out.(*sdnv1alpha1.SecurityGroup)
	if _, ok := got.Labels["team"]; ok {
		t.Fatalf("Update kept a removed label in the view: %v", got.Labels)
	}
	if _, ok := got.Annotations["note"]; ok {
		t.Fatalf("Update kept a removed annotation in the view: %v", got.Annotations)
	}

	// The backing policy must also drop them while keeping the marker.
	np := &CiliumNetworkPolicy{}
	if err := r.c.Get(context.Background(), types.NamespacedName{Namespace: testNamespace, Name: "sg-db"}, np); err != nil {
		t.Fatalf("backing policy not found: %v", err)
	}
	if _, ok := np.Labels["team"]; ok {
		t.Fatalf("backing policy kept a removed label: %v", np.Labels)
	}
	if _, ok := np.Annotations["note"]; ok {
		t.Fatalf("backing policy kept a removed annotation: %v", np.Annotations)
	}
	if np.Labels[sgLabelKey] != sgLabelValue {
		t.Fatalf("backing policy lost the marker label: %v", np.Labels)
	}
}

// ctxAllNS mimics a cluster-wide request (kubectl get/watch -A): the namespace
// in context is empty.
func ctxAllNS() context.Context {
	return request.WithNamespace(context.Background(), metav1.NamespaceAll)
}

func markedPolicyIn(name, namespace string) *CiliumNetworkPolicy {
	return &CiliumNetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels:    map[string]string{sgLabelKey: sgLabelValue},
		},
	}
}

func TestListClusterWide(t *testing.T) {
	r := newTestREST(t,
		markedPolicyIn("sg-a", "tenant-a"),
		markedPolicyIn("sg-b", "tenant-b"),
	)
	out, err := r.List(ctxAllNS(), &metainternal.ListOptions{})
	if err != nil {
		t.Fatalf("cluster-wide List returned error: %v", err)
	}
	list := out.(*sdnv1alpha1.SecurityGroupList)
	if len(list.Items) != 2 {
		names := make([]string, len(list.Items))
		for i, it := range list.Items {
			names[i] = it.Namespace + "/" + it.Name
		}
		t.Fatalf("cluster-wide List returned %v, want 2 items across namespaces", names)
	}
}

func TestUpdateForceCreatePropagatesDryRun(t *testing.T) {
	var captured []string
	scheme := runtime.NewScheme()
	if err := AddToScheme(scheme); err != nil {
		t.Fatalf("add cilium mirror to scheme: %v", err)
	}
	fc := fake.NewClientBuilder().
		WithScheme(scheme).
		WithInterceptorFuncs(interceptor.Funcs{
			// Capture the create options the force-create path passes through.
			Create: func(_ context.Context, _ client.WithWatch, _ client.Object, opts ...client.CreateOption) error {
				converted := (&client.CreateOptions{}).ApplyOptions(opts)
				captured = converted.AsCreateOptions().DryRun
				return nil
			},
		}).
		Build()
	r := &REST{c: fc, w: fc, gvr: schema.GroupVersionResource{
		Group: sdnv1alpha1.GroupName, Version: "v1alpha1", Resource: sdnv1alpha1.SecurityGroupPluralName,
	}}

	in := &sdnv1alpha1.SecurityGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "sg-db", Namespace: testNamespace},
		Spec:       sampleSpec(),
	}
	if _, _, err := r.Update(ctxNS(), "sg-db",
		rest.DefaultUpdatedObjectInfo(in), nil, nil, true,
		&metav1.UpdateOptions{DryRun: []string{metav1.DryRunAll}}); err != nil {
		t.Fatalf("Update force-create returned error: %v", err)
	}
	if len(captured) != 1 || captured[0] != metav1.DryRunAll {
		t.Fatalf("force-create dropped the dry-run intent: got %v, want [%s]", captured, metav1.DryRunAll)
	}
}

func TestOwnerReferencesAndFinalizersRoundTrip(t *testing.T) {
	r := newTestREST(t)
	in := &sdnv1alpha1.SecurityGroup{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "sg-db",
			Namespace:       testNamespace,
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "v1", Kind: "ConfigMap", Name: "owner", UID: "owner-uid"}},
			Finalizers:      []string{"sdn.cozystack.io/test"},
		},
		Spec: sampleSpec(),
	}
	createSG(t, r, in)

	out, err := r.Get(ctxNS(), "sg-db", &metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	got := out.(*sdnv1alpha1.SecurityGroup)
	if len(got.OwnerReferences) != 1 || got.OwnerReferences[0].Name != "owner" {
		t.Fatalf("ownerReferences not projected to the view: %+v", got.OwnerReferences)
	}
	if len(got.Finalizers) != 1 || got.Finalizers[0] != "sdn.cozystack.io/test" {
		t.Fatalf("finalizers not projected to the view: %+v", got.Finalizers)
	}

	np := &CiliumNetworkPolicy{}
	if err := r.c.Get(context.Background(), types.NamespacedName{Namespace: testNamespace, Name: "sg-db"}, np); err != nil {
		t.Fatalf("backing policy not found: %v", err)
	}
	if len(np.OwnerReferences) != 1 || len(np.Finalizers) != 1 {
		t.Fatalf("backing policy missing ownerReferences/finalizers: %+v / %+v", np.OwnerReferences, np.Finalizers)
	}
}

func TestUpdatePreservesMembershipFinalizer(t *testing.T) {
	// The securitygroup-controller adds the membership finalizer to the backing
	// policy via a merge patch, so it is not in the tenant-facing request body. A
	// full-replace update (kubectl replace) whose body omits finalizers must not
	// strip it — otherwise a delete-before-reconcile would hard-delete the policy
	// and orphan the membership labels on member pods.
	cnp := markedPolicy("sg-db")
	cnp.Finalizers = []string{sdnv1alpha1.MembershipFinalizer}
	r := newTestREST(t, cnp)

	updated := &sdnv1alpha1.SecurityGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "sg-db", Namespace: testNamespace},
		Spec:       sampleSpec(),
	}
	if _, _, err := r.Update(ctxNS(), "sg-db",
		rest.DefaultUpdatedObjectInfo(updated), nil, nil, false, &metav1.UpdateOptions{}); err != nil {
		t.Fatalf("Update returned error: %v", err)
	}

	np := &CiliumNetworkPolicy{}
	if err := r.c.Get(context.Background(), types.NamespacedName{Namespace: testNamespace, Name: "sg-db"}, np); err != nil {
		t.Fatalf("backing policy not found: %v", err)
	}
	found := false
	for _, f := range np.Finalizers {
		if f == sdnv1alpha1.MembershipFinalizer {
			found = true
		}
	}
	if !found {
		t.Fatalf("a full-replace update stripped the membership finalizer: %+v", np.Finalizers)
	}
}

func TestUpdateDuringDeletionPreservesMembershipFinalizer(t *testing.T) {
	// A tenant has full verbs on securitygroups, so they can delete then PUT the
	// still-terminating object with a finalizer-less body. Removing the membership
	// finalizer is exclusively the controller's job; a tenant write must never
	// strip it, even while the object is terminating — otherwise the backing
	// policy is hard-deleted before member-pod labels are cleaned up.
	cnp := markedPolicy("sg-db")
	cnp.Finalizers = []string{sdnv1alpha1.MembershipFinalizer}
	r := newTestREST(t, cnp)

	// Transition the backing policy to terminating (the finalizer keeps it).
	live := &CiliumNetworkPolicy{}
	if err := r.c.Get(context.Background(), types.NamespacedName{Namespace: testNamespace, Name: "sg-db"}, live); err != nil {
		t.Fatalf("Get: %v", err)
	}
	if err := r.c.Delete(context.Background(), live); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	updated := &sdnv1alpha1.SecurityGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "sg-db", Namespace: testNamespace},
		Spec:       sampleSpec(),
	}
	if _, _, err := r.Update(ctxNS(), "sg-db",
		rest.DefaultUpdatedObjectInfo(updated), nil, nil, false, &metav1.UpdateOptions{}); err != nil {
		t.Fatalf("Update returned error: %v", err)
	}

	np := &CiliumNetworkPolicy{}
	if err := r.c.Get(context.Background(), types.NamespacedName{Namespace: testNamespace, Name: "sg-db"}, np); err != nil {
		t.Fatalf("backing policy not found — was it hard-deleted? %v", err)
	}
	if !hasFinalizer(np.Finalizers, sdnv1alpha1.MembershipFinalizer) {
		t.Fatalf("a tenant update during deletion stripped the membership finalizer: %+v", np.Finalizers)
	}
}

func TestWatchForwardsSendInitialEvents(t *testing.T) {
	var captured *metav1.ListOptions
	scheme := runtime.NewScheme()
	if err := AddToScheme(scheme); err != nil {
		t.Fatalf("add cilium mirror to scheme: %v", err)
	}
	fc := fake.NewClientBuilder().
		WithScheme(scheme).
		WithInterceptorFuncs(interceptor.Funcs{
			// Capture the options forwarded to the backing watch; the backing API
			// server (not the fake client) does the initial-events replay, so the
			// unit test only verifies the request is propagated.
			Watch: func(_ context.Context, _ client.WithWatch, _ client.ObjectList, opts ...client.ListOption) (watch.Interface, error) {
				for _, o := range opts {
					if lo, ok := o.(*client.ListOptions); ok && lo.Raw != nil {
						captured = lo.Raw
					}
				}
				return watch.NewEmptyWatch(), nil
			},
		}).
		Build()
	r := &REST{c: fc, w: fc, gvr: schema.GroupVersionResource{
		Group: sdnv1alpha1.GroupName, Version: "v1alpha1", Resource: sdnv1alpha1.SecurityGroupPluralName,
	}}

	sendInitialEvents := true
	w, err := r.Watch(ctxNS(), &metainternal.ListOptions{
		SendInitialEvents:    &sendInitialEvents,
		ResourceVersionMatch: metav1.ResourceVersionMatchNotOlderThan,
	})
	if err != nil {
		t.Fatalf("Watch returned error: %v", err)
	}
	defer w.Stop()

	if captured == nil || captured.SendInitialEvents == nil || !*captured.SendInitialEvents {
		t.Fatalf("Watch did not forward SendInitialEvents to the backing watch: %+v", captured)
	}
	if captured.ResourceVersionMatch != metav1.ResourceVersionMatchNotOlderThan {
		t.Fatalf("Watch did not forward ResourceVersionMatch: got %q", captured.ResourceVersionMatch)
	}
}

// newBackingWatchREST builds a REST whose backing watch is the supplied fake
// watcher, so a test can drive raw backing-watch events (including watch.Error)
// through the SecurityGroup watch proxy.
func newBackingWatchREST(t *testing.T, fw watch.Interface) *REST {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := AddToScheme(scheme); err != nil {
		t.Fatalf("add cilium mirror to scheme: %v", err)
	}
	fc := fake.NewClientBuilder().
		WithScheme(scheme).
		WithInterceptorFuncs(interceptor.Funcs{
			Watch: func(_ context.Context, _ client.WithWatch, _ client.ObjectList, _ ...client.ListOption) (watch.Interface, error) {
				return fw, nil
			},
		}).
		Build()
	return &REST{c: fc, w: fc, gvr: schema.GroupVersionResource{
		Group: sdnv1alpha1.GroupName, Version: "v1alpha1", Resource: sdnv1alpha1.SecurityGroupPluralName,
	}}
}

func TestWatchForwardsBackingErrorEvents(t *testing.T) {
	fw := watch.NewFakeWithChanSize(1, false)
	r := newBackingWatchREST(t, fw)

	w, err := r.Watch(ctxNS(), &metainternal.ListOptions{})
	if err != nil {
		t.Fatalf("Watch returned error: %v", err)
	}
	defer w.Stop()

	// A backing watch.Error (e.g. a 410 Gone for an expired resourceVersion)
	// carries a *metav1.Status, not a CiliumNetworkPolicy. It must reach the
	// client so it relists, instead of being silently dropped by the
	// CiliumNetworkPolicy type assertion (which would leave the client seeing a
	// cleanly closed stream).
	fw.Error(&metav1.Status{Status: metav1.StatusFailure, Reason: metav1.StatusReasonExpired, Code: 410})

	ev, ok := <-w.ResultChan()
	if !ok {
		t.Fatal("watch channel closed without forwarding the error event")
	}
	if ev.Type != watch.Error {
		t.Fatalf("forwarded event type = %q, want %q", ev.Type, watch.Error)
	}
	if _, ok := ev.Object.(*metav1.Status); !ok {
		t.Fatalf("forwarded error object type = %T, want *metav1.Status", ev.Object)
	}
}

func TestWatchFieldSelectorFiltersDeletedEvents(t *testing.T) {
	fw := watch.NewFakeWithChanSize(2, false)
	r := newBackingWatchREST(t, fw)

	w, err := r.Watch(ctxNS(), &metainternal.ListOptions{
		FieldSelector: fields.SelectorFromSet(fields.Set{"metadata.name": "sg-a"}),
	})
	if err != nil {
		t.Fatalf("Watch returned error: %v", err)
	}
	defer w.Stop()

	// Push sg-b's deletion FIRST. A policy's name and namespace are immutable
	// (unlike labels), so a field-selected watch must drop sg-b's deletion; only
	// sg-a's deletion may pass. Because sg-b is pushed first, receiving sg-a as
	// the first event proves sg-b was filtered out rather than merely reordered.
	fw.Delete(markedPolicy("sg-b"))
	fw.Delete(markedPolicy("sg-a"))

	ev, ok := <-w.ResultChan()
	if !ok {
		t.Fatal("watch channel closed without forwarding any event")
	}
	if ev.Type != watch.Deleted {
		t.Fatalf("event type = %q, want %q", ev.Type, watch.Deleted)
	}
	sg, ok := ev.Object.(*sdnv1alpha1.SecurityGroup)
	if !ok {
		t.Fatalf("event object type = %T, want *SecurityGroup", ev.Object)
	}
	if sg.Name != "sg-a" {
		t.Fatalf("field-selected (metadata.name=sg-a) watch received deletion of %q; sg-b must be filtered out", sg.Name)
	}
}

func TestUpdateHonorsResourceVersion(t *testing.T) {
	r := newTestREST(t, markedPolicy("sg-db"))

	cur, err := r.Get(ctxNS(), "sg-db", &metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	curRV := cur.(*sdnv1alpha1.SecurityGroup).ResourceVersion
	if curRV == "" {
		t.Fatalf("backing policy has no resourceVersion to test against")
	}

	// A stale (non-matching) resourceVersion must surface as a Conflict, not a
	// silent last-write-wins.
	stale := &sdnv1alpha1.SecurityGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "sg-db", Namespace: testNamespace, ResourceVersion: curRV + "0"},
		Spec:       sampleSpec(),
	}
	if _, _, err := r.Update(ctxNS(), "sg-db",
		rest.DefaultUpdatedObjectInfo(stale), nil, nil, false, &metav1.UpdateOptions{}); !apierrors.IsConflict(err) {
		t.Fatalf("stale-resourceVersion update: got err %v, want Conflict", err)
	}

	// An empty resourceVersion must fall back to the current one and succeed.
	fresh := &sdnv1alpha1.SecurityGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "sg-db", Namespace: testNamespace},
		Spec:       sampleSpec(),
	}
	if _, _, err := r.Update(ctxNS(), "sg-db",
		rest.DefaultUpdatedObjectInfo(fresh), nil, nil, false, &metav1.UpdateOptions{}); err != nil {
		t.Fatalf("empty-resourceVersion update should fall back and succeed, got: %v", err)
	}
}

func sgWithIngress(name string, in sdnv1alpha1.IngressRule) *sdnv1alpha1.SecurityGroup {
	return &sdnv1alpha1.SecurityGroup{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
		Spec: sdnv1alpha1.SecurityGroupSpec{
			Attachments: []sdnv1alpha1.ApplicationReference{{Kind: "Postgres", Name: "x"}},
			Ingress:     []sdnv1alpha1.IngressRule{in},
		},
	}
}

func TestCreateAcceptsEmptyAttachments(t *testing.T) {
	r := newTestREST(t)
	// A group with no attachments selects no pods yet (members get added once it
	// is attached); it is a valid resource, not an error.
	in := &sdnv1alpha1.SecurityGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "sg-empty", Namespace: testNamespace},
		Spec: sdnv1alpha1.SecurityGroupSpec{
			Ingress: []sdnv1alpha1.IngressRule{{ToPorts: []sdnv1alpha1.PortRule{{Ports: []sdnv1alpha1.PortProtocol{{Port: "443", Protocol: "TCP"}}}}}},
		},
	}
	got := createSG(t, r, in)
	if len(got.Spec.Attachments) != 0 {
		t.Fatalf("empty attachments should round-trip empty: %+v", got.Spec.Attachments)
	}
	// The backing policy still carries the membership endpointSelector and omits
	// the attachments annotation entirely.
	np := &CiliumNetworkPolicy{}
	if err := r.c.Get(context.Background(), types.NamespacedName{Namespace: testNamespace, Name: "sg-empty"}, np); err != nil {
		t.Fatalf("backing policy not found: %v", err)
	}
	if _, ok := np.Annotations[attachmentsAnnotation]; ok {
		t.Fatalf("empty attachments should not write an annotation: %v", np.Annotations)
	}
	if np.Spec.EndpointSelector.MatchLabels["securitygroup.sdn.cozystack.io/sg-empty"] != "" {
		t.Fatalf("membership selector missing for empty-attachment group: %+v", np.Spec.EndpointSelector)
	}
}

// specWire returns the backing policy's spec as Cilium decodes it: the CRD and
// the agent read the wire form, not the Go struct.
func specWire(t *testing.T, np *CiliumNetworkPolicy) map[string]any {
	t.Helper()
	raw, err := json.Marshal(np)
	if err != nil {
		t.Fatalf("marshal backing policy: %v", err)
	}
	var decoded struct {
		Spec map[string]any `json:"spec"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal backing policy: %v", err)
	}
	return decoded.Spec
}

// ciliumAcceptsRuleSections mirrors the first check of Cilium's
// api.Rule.Sanitize, which marks a policy Valid=False when none of its rule
// sections has an entry. The CRD anyOf only needs one of the keys to be
// present, so it admits an empty list that the agent then rejects.
func ciliumAcceptsRuleSections(spec map[string]any) bool {
	for _, k := range []string{"ingress", "ingressDeny", "egress", "egressDeny"} {
		if l, _ := spec[k].([]any); len(l) > 0 {
			return true
		}
	}
	return false
}

func getBackingPolicy(t *testing.T, r *REST, name string) *CiliumNetworkPolicy {
	t.Helper()
	np := &CiliumNetworkPolicy{}
	if err := r.c.Get(context.Background(), types.NamespacedName{Namespace: testNamespace, Name: name}, np); err != nil {
		t.Fatalf("backing policy not found: %v", err)
	}
	return np
}

func TestRulesLessSecurityGroupProjectsValidPolicy(t *testing.T) {
	r := newTestREST(t)
	// A membership-only SecurityGroup attaches to an application to stamp the
	// membership label but carries no ingress or egress rules. Its backing
	// policy must be one Cilium accepts and that changes nothing in the
	// datapath: a rule section with an entry that allows nothing, and default
	// deny disabled in both directions so that entry does not isolate the
	// member pods.
	createSG(t, r, &sdnv1alpha1.SecurityGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "sg-membership", Namespace: testNamespace},
		Spec: sdnv1alpha1.SecurityGroupSpec{
			Attachments: []sdnv1alpha1.ApplicationReference{{Kind: "Postgres", Name: "db"}},
		},
	})

	spec := specWire(t, getBackingPolicy(t, r, "sg-membership"))
	if !ciliumAcceptsRuleSections(spec) {
		t.Fatalf("rules-less policy has no rule entry, Cilium marks it Valid=False: %v", spec)
	}
	if got, want := fmt.Sprint(spec["ingress"]), "[map[]]"; got != want {
		t.Fatalf("rules-less policy ingress = %s, want %s (one rule that allows nothing)", got, want)
	}
	if _, ok := spec["egress"]; ok {
		t.Fatalf("rules-less policy must not carry an egress key: %v", spec)
	}
	if got, want := fmt.Sprint(spec["enableDefaultDeny"]), "map[egress:false ingress:false]"; got != want {
		t.Fatalf("rules-less policy enableDefaultDeny = %s, want %s", got, want)
	}

	// On read, the placeholder rule is hidden, so a rules-less SecurityGroup
	// round-trips with neither ingress nor egress.
	out, err := r.Get(ctxNS(), "sg-membership", &metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Get returned error: %v", err)
	}
	got := out.(*sdnv1alpha1.SecurityGroup)
	if got.Spec.Ingress != nil || got.Spec.Egress != nil {
		t.Fatalf("rules-less round-trip should carry no ingress/egress, got: %+v", got.Spec)
	}

	// Adding a rule must drop the default-deny override, or the group's
	// rules would allow traffic without isolating the member pods.
	got.Spec.Egress = []sdnv1alpha1.EgressRule{{ToCIDR: []string{"10.0.0.0/8"}}}
	if _, _, err := r.Update(ctxNS(), "sg-membership", rest.DefaultUpdatedObjectInfo(got), nil, nil, false, &metav1.UpdateOptions{}); err != nil {
		t.Fatalf("Update returned error: %v", err)
	}
	spec = specWire(t, getBackingPolicy(t, r, "sg-membership"))
	if _, ok := spec["enableDefaultDeny"]; ok {
		t.Fatalf("policy with rules must not override default deny: %v", spec)
	}
	if _, ok := spec["ingress"]; ok {
		t.Fatalf("egress-only policy must not carry an ingress key: %v", spec)
	}
}

func TestEmptyIngressRuleIsNotMembershipOnly(t *testing.T) {
	r := newTestREST(t)
	// An explicit empty ingress rule projects to the same rule as the
	// membership-only placeholder, but it is tenant-authored: it keeps Cilium's
	// ingress default deny and must stay visible on read.
	createSG(t, r, &sdnv1alpha1.SecurityGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "sg-deny-in", Namespace: testNamespace},
		Spec:       sdnv1alpha1.SecurityGroupSpec{Ingress: []sdnv1alpha1.IngressRule{{}}},
	})

	spec := specWire(t, getBackingPolicy(t, r, "sg-deny-in"))
	if _, ok := spec["enableDefaultDeny"]; ok {
		t.Fatalf("an empty ingress rule must keep default deny: %v", spec)
	}
	out, err := r.Get(ctxNS(), "sg-deny-in", &metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Get returned error: %v", err)
	}
	if got := out.(*sdnv1alpha1.SecurityGroup).Spec.Ingress; len(got) != 1 {
		t.Fatalf("empty ingress rule should round-trip as one rule, got: %+v", got)
	}
}

func TestCreateRejectsInvalidAttachmentLabelValue(t *testing.T) {
	cases := map[string]sdnv1alpha1.ApplicationReference{
		"name too long":     {Kind: "Postgres", Name: strings.Repeat("a", 64)},
		"kind too long":     {Kind: strings.Repeat("a", 64), Name: "db"},
		"name bad chars":    {Kind: "Postgres", Name: "db/inst"},
		"apiGroup too long": {APIGroup: strings.Repeat("a", 64), Kind: "Postgres", Name: "db"},
		"missing kind":      {Name: "db"},
		"missing name":      {Kind: "Postgres"},
		"reserved entity":   {Kind: "Postgres", Name: "world"},
	}
	for name, ref := range cases {
		t.Run(name, func(t *testing.T) {
			r := newTestREST(t)
			in := &sdnv1alpha1.SecurityGroup{
				ObjectMeta: metav1.ObjectMeta{Name: "sg-bad-ref", Namespace: testNamespace},
				Spec:       sdnv1alpha1.SecurityGroupSpec{Attachments: []sdnv1alpha1.ApplicationReference{ref}},
			}
			if _, err := r.Create(ctxNS(), in, nil, &metav1.CreateOptions{}); !apierrors.IsInvalid(err) {
				t.Fatalf("Create with %s: got err %v, want Invalid", name, err)
			}
			np := &CiliumNetworkPolicy{}
			if err := r.c.Get(context.Background(), types.NamespacedName{Namespace: testNamespace, Name: "sg-bad-ref"}, np); !apierrors.IsNotFound(err) {
				t.Fatalf("invalid SecurityGroup was persisted: err=%v", err)
			}
		})
	}
}

func TestCreateRejectsInvalidOwnName(t *testing.T) {
	// The SecurityGroup name is projected into the backing policy's membership
	// label key, so a name that is a valid resource name but an invalid label key
	// (e.g. > 63 chars) must be rejected with a clean Invalid on metadata.name,
	// not a confusing failure on the backing CiliumNetworkPolicy write.
	r := newTestREST(t)
	longName := strings.Repeat("a", 64)
	in := &sdnv1alpha1.SecurityGroup{
		ObjectMeta: metav1.ObjectMeta{Name: longName, Namespace: testNamespace},
		Spec:       sdnv1alpha1.SecurityGroupSpec{Attachments: []sdnv1alpha1.ApplicationReference{{Kind: "Postgres", Name: "db"}}},
	}
	if _, err := r.Create(ctxNS(), in, nil, &metav1.CreateOptions{}); !apierrors.IsInvalid(err) {
		t.Fatalf("Create with an over-long name: got err %v, want Invalid", err)
	}
	np := &CiliumNetworkPolicy{}
	if err := r.c.Get(context.Background(), types.NamespacedName{Namespace: testNamespace, Name: longName}, np); !apierrors.IsNotFound(err) {
		t.Fatalf("invalid-named SecurityGroup was persisted: err=%v", err)
	}
}

func TestCreateRejectsInvalidSGPeer(t *testing.T) {
	cases := map[string]sdnv1alpha1.IngressRule{
		"empty fromSG name": {FromSG: []string{""}},
		"reserved entity":   {FromSG: []string{"cluster"}},
		"over-long name":    {FromSG: []string{strings.Repeat("a", 64)}},
	}
	for name, rule := range cases {
		t.Run(name, func(t *testing.T) {
			r := newTestREST(t)
			if _, err := r.Create(ctxNS(), sgWithIngress("sg-bad-sg", rule), nil, &metav1.CreateOptions{}); !apierrors.IsInvalid(err) {
				t.Fatalf("Create with %s: got err %v, want Invalid", name, err)
			}
		})
	}
}

func TestMultipleAttachmentsRoundTrip(t *testing.T) {
	r := newTestREST(t)
	in := &sdnv1alpha1.SecurityGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "sg-multi", Namespace: testNamespace},
		Spec: sdnv1alpha1.SecurityGroupSpec{
			Attachments: []sdnv1alpha1.ApplicationReference{
				{APIGroup: "apps.cozystack.io", Kind: "Postgres", Name: "db"},
				{APIGroup: "apps.cozystack.io", Kind: "Kubernetes", Name: "web"},
			},
		},
	}
	createSG(t, r, in)
	out, err := r.Get(ctxNS(), "sg-multi", &metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !reflect.DeepEqual(out.(*sdnv1alpha1.SecurityGroup).Spec.Attachments, in.Spec.Attachments) {
		t.Fatalf("multi-attachment round-trip mismatch: %+v", out.(*sdnv1alpha1.SecurityGroup).Spec.Attachments)
	}
}

func TestCreateRejectsInvalidSpec(t *testing.T) {
	cases := map[string]sdnv1alpha1.IngressRule{
		"bad CIDR":     {FromCIDR: []string{"10.0.0.0/33"}},
		"port too big": {ToPorts: []sdnv1alpha1.PortRule{{Ports: []sdnv1alpha1.PortProtocol{{Port: "70000"}}}}},
		"port zero":    {ToPorts: []sdnv1alpha1.PortRule{{Ports: []sdnv1alpha1.PortProtocol{{Port: "0"}}}}},
		"bad protocol": {ToPorts: []sdnv1alpha1.PortRule{{Ports: []sdnv1alpha1.PortProtocol{{Port: "443", Protocol: "ICMP"}}}}},
	}
	for name, rule := range cases {
		t.Run(name, func(t *testing.T) {
			r := newTestREST(t)
			_, err := r.Create(ctxNS(), sgWithIngress("sg-bad", rule), nil, &metav1.CreateOptions{})
			if !apierrors.IsInvalid(err) {
				t.Fatalf("Create with %s: got err %v, want Invalid", name, err)
			}
			// Nothing must be persisted.
			np := &CiliumNetworkPolicy{}
			if err := r.c.Get(context.Background(), types.NamespacedName{Namespace: testNamespace, Name: "sg-bad"}, np); !apierrors.IsNotFound(err) {
				t.Fatalf("invalid SecurityGroup was persisted: err=%v", err)
			}
		})
	}
}

// TestCreateAcceptsBareIPCIDR asserts a bare IP (no prefix) is accepted in
// fromCIDR/toCIDR and projected 1:1. Cilium's CIDR.sanitize treats a bare IP as
// a single-host CIDR, so rejecting it here would make the validator stricter
// than Cilium and block a legitimate single-host rule.
func TestCreateAcceptsBareIPCIDR(t *testing.T) {
	r := newTestREST(t)
	in := &sdnv1alpha1.SecurityGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "sg-host", Namespace: testNamespace},
		Spec: sdnv1alpha1.SecurityGroupSpec{
			Attachments: []sdnv1alpha1.ApplicationReference{{Kind: "Postgres", Name: "x"}},
			Ingress:     []sdnv1alpha1.IngressRule{{FromCIDR: []string{"10.0.0.5"}}},
			Egress:      []sdnv1alpha1.EgressRule{{ToCIDR: []string{"2001:db8::1"}}},
		},
	}
	if _, err := r.Create(ctxNS(), in, nil, &metav1.CreateOptions{}); err != nil {
		t.Fatalf("Create with bare-IP CIDRs returned error: %v", err)
	}
	np := &CiliumNetworkPolicy{}
	if err := r.c.Get(context.Background(), types.NamespacedName{Namespace: testNamespace, Name: "sg-host"}, np); err != nil {
		t.Fatalf("backing policy not found: %v", err)
	}
	if got := np.Spec.Ingress[0].FromCIDR; len(got) != 1 || got[0] != "10.0.0.5" {
		t.Fatalf("fromCIDR not projected 1:1: got %v", got)
	}
	if got := np.Spec.Egress[0].ToCIDR; len(got) != 1 || got[0] != "2001:db8::1" {
		t.Fatalf("toCIDR not projected 1:1: got %v", got)
	}
}

func TestCreateNormalizesProtocolToUpper(t *testing.T) {
	r := newTestREST(t)
	// Numeric port, named port, and a lowercase protocol must all be accepted,
	// and the lowercase protocol must be upper-cased on the backing policy — the
	// Cilium CRD enforces a strict upper-case enum, so a raw "tcp" would 422.
	in := sdnv1alpha1.IngressRule{
		FromCIDR: []string{"10.0.0.0/8", "2001:db8::/32"},
		ToPorts: []sdnv1alpha1.PortRule{{Ports: []sdnv1alpha1.PortProtocol{
			{Port: "5432", Protocol: "tcp"},
			{Port: "https"},
			{Protocol: "ANY"},
		}}},
	}
	if _, err := r.Create(ctxNS(), sgWithIngress("sg-ok", in), nil, &metav1.CreateOptions{}); err != nil {
		t.Fatalf("Create with a valid spec returned error: %v", err)
	}

	np := &CiliumNetworkPolicy{}
	if err := r.c.Get(context.Background(), types.NamespacedName{Namespace: testNamespace, Name: "sg-ok"}, np); err != nil {
		t.Fatalf("backing policy not found: %v", err)
	}
	if got := np.Spec.Ingress[0].ToPorts[0].Ports[0].Protocol; got != "TCP" {
		t.Fatalf("backing policy protocol not normalized: got %q, want TCP", got)
	}
}

func TestUpdateNormalizesProtocolToUpper(t *testing.T) {
	r := newTestREST(t, markedPolicy("sg-db"))
	in := sgWithIngress("sg-db", sdnv1alpha1.IngressRule{
		ToPorts: []sdnv1alpha1.PortRule{{Ports: []sdnv1alpha1.PortProtocol{{Port: "53", Protocol: "udp"}}}},
	})
	if _, _, err := r.Update(ctxNS(), "sg-db",
		rest.DefaultUpdatedObjectInfo(in), nil, nil, false, &metav1.UpdateOptions{}); err != nil {
		t.Fatalf("Update returned error: %v", err)
	}
	np := &CiliumNetworkPolicy{}
	if err := r.c.Get(context.Background(), types.NamespacedName{Namespace: testNamespace, Name: "sg-db"}, np); err != nil {
		t.Fatalf("backing policy not found: %v", err)
	}
	if got := np.Spec.Ingress[0].ToPorts[0].Ports[0].Protocol; got != "UDP" {
		t.Fatalf("Update did not normalize protocol: got %q, want UDP", got)
	}
}

func TestUpdateRejectsInvalidSpec(t *testing.T) {
	r := newTestREST(t, markedPolicy("sg-db"))
	bad := sgWithIngress("sg-db", sdnv1alpha1.IngressRule{FromCIDR: []string{"not-a-cidr"}})
	if _, _, err := r.Update(ctxNS(), "sg-db",
		rest.DefaultUpdatedObjectInfo(bad), nil, nil, false, &metav1.UpdateOptions{}); !apierrors.IsInvalid(err) {
		t.Fatalf("Update with invalid spec: got err %v, want Invalid", err)
	}
}

func TestCreateRejectsEmptyFQDNSelector(t *testing.T) {
	r := newTestREST(t)
	in := &sdnv1alpha1.SecurityGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "sg-fqdn", Namespace: testNamespace},
		Spec: sdnv1alpha1.SecurityGroupSpec{
			Attachments: []sdnv1alpha1.ApplicationReference{{Kind: "Postgres", Name: "db"}},
			Egress:      []sdnv1alpha1.EgressRule{{ToFQDNs: []sdnv1alpha1.FQDNSelector{{}}}},
		},
	}
	if _, err := r.Create(ctxNS(), in, nil, &metav1.CreateOptions{}); !apierrors.IsInvalid(err) {
		t.Fatalf("Create with empty FQDNSelector: got err %v, want Invalid", err)
	}
}

func sgWithEgress(name string, eg sdnv1alpha1.EgressRule) *sdnv1alpha1.SecurityGroup {
	return &sdnv1alpha1.SecurityGroup{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
		Spec: sdnv1alpha1.SecurityGroupSpec{
			Attachments: []sdnv1alpha1.ApplicationReference{{Kind: "Postgres", Name: "db"}},
			Egress:      []sdnv1alpha1.EgressRule{eg},
		},
	}
}

// TestCreateRejectsInvalidPortOrFQDN pins the field and the reason of each
// rejection. A port range used to be reported as a malformed port name, and a
// malformed FQDN reached the backing write, where the CiliumNetworkPolicy CRD
// rejected it with an error about an object the tenant never wrote.
func TestCreateRejectsInvalidPortOrFQDN(t *testing.T) {
	fqdn := func(sel sdnv1alpha1.FQDNSelector) sdnv1alpha1.EgressRule {
		return sdnv1alpha1.EgressRule{ToFQDNs: []sdnv1alpha1.FQDNSelector{sel}}
	}
	port := func(p string) sdnv1alpha1.EgressRule {
		return sdnv1alpha1.EgressRule{ToPorts: []sdnv1alpha1.PortRule{{Ports: []sdnv1alpha1.PortProtocol{{Port: p}}}}}
	}
	cases := map[string]struct {
		rule   sdnv1alpha1.EgressRule
		field  string
		detail string
	}{
		"port range":                    {port("80-90"), "spec.egress[0].toPorts[0].ports[0].port", "port ranges are not supported"},
		"full port range":               {port("1-65535"), "spec.egress[0].toPorts[0].ports[0].port", "port ranges are not supported"},
		"matchName with space":          {fqdn(sdnv1alpha1.FQDNSelector{MatchName: "bad name.example.org"}), "spec.egress[0].toFQDNs[0].matchName", "must be a DNS name"},
		"matchName with wildcard":       {fqdn(sdnv1alpha1.FQDNSelector{MatchName: "*.example.org"}), "spec.egress[0].toFQDNs[0].matchName", "must be a DNS name"},
		"matchName with leading dot":    {fqdn(sdnv1alpha1.FQDNSelector{MatchName: ".example.org"}), "spec.egress[0].toFQDNs[0].matchName", "must be a DNS name"},
		"matchName with empty label":    {fqdn(sdnv1alpha1.FQDNSelector{MatchName: "example..org"}), "spec.egress[0].toFQDNs[0].matchName", "must be a DNS name"},
		"matchName with scheme":         {fqdn(sdnv1alpha1.FQDNSelector{MatchName: "https://example.org"}), "spec.egress[0].toFQDNs[0].matchName", "must be a DNS name"},
		"matchName too long":            {fqdn(sdnv1alpha1.FQDNSelector{MatchName: strings.Repeat("a", 256)}), "spec.egress[0].toFQDNs[0].matchName", "may not be more than 255"},
		"matchPattern with slash":       {fqdn(sdnv1alpha1.FQDNSelector{MatchPattern: "*.example.org/path"}), "spec.egress[0].toFQDNs[0].matchPattern", "must be a DNS name"},
		"matchPattern with question":    {fqdn(sdnv1alpha1.FQDNSelector{MatchPattern: "?.example.org"}), "spec.egress[0].toFQDNs[0].matchPattern", "must be a DNS name"},
		"matchPattern with empty label": {fqdn(sdnv1alpha1.FQDNSelector{MatchPattern: "*..example.org"}), "spec.egress[0].toFQDNs[0].matchPattern", "must be a DNS name"},
		"matchPattern too long":         {fqdn(sdnv1alpha1.FQDNSelector{MatchPattern: "*." + strings.Repeat("a", 254)}), "spec.egress[0].toFQDNs[0].matchPattern", "may not be more than 255"},
		"both matchName and pattern":    {fqdn(sdnv1alpha1.FQDNSelector{MatchName: "example.org", MatchPattern: "*.example.org"}), "spec.egress[0].toFQDNs[0]", "only one of matchName or matchPattern"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := newTestREST(t)
			_, err := r.Create(ctxNS(), sgWithEgress("sg-bad", tc.rule), nil, &metav1.CreateOptions{})
			var status apierrors.APIStatus
			if !apierrors.IsInvalid(err) || !errors.As(err, &status) {
				t.Fatalf("Create with %s: got err %v, want Invalid", name, err)
			}
			causes := status.Status().Details.Causes
			if len(causes) != 1 || causes[0].Field != tc.field || !strings.Contains(causes[0].Message, tc.detail) {
				t.Fatalf("Create with %s: causes = %+v, want one on %s containing %q", name, causes, tc.field, tc.detail)
			}
			np := &CiliumNetworkPolicy{}
			if err := r.c.Get(context.Background(), types.NamespacedName{Namespace: testNamespace, Name: "sg-bad"}, np); !apierrors.IsNotFound(err) {
				t.Fatalf("invalid SecurityGroup was persisted: err=%v", err)
			}
		})
	}
}

func TestCreateAcceptsValidPortOrFQDN(t *testing.T) {
	cases := map[string]sdnv1alpha1.EgressRule{
		"single port":                 {ToPorts: []sdnv1alpha1.PortRule{{Ports: []sdnv1alpha1.PortProtocol{{Port: "8080"}}}}},
		"named port with digits":      {ToPorts: []sdnv1alpha1.PortRule{{Ports: []sdnv1alpha1.PortProtocol{{Port: "http-8080"}}}}},
		"matchName":                   {ToFQDNs: []sdnv1alpha1.FQDNSelector{{MatchName: "api.example.org"}}},
		"matchName with trailing dot": {ToFQDNs: []sdnv1alpha1.FQDNSelector{{MatchName: "api.example.org."}}},
		"matchName with underscore":   {ToFQDNs: []sdnv1alpha1.FQDNSelector{{MatchName: "_sip._tcp.example.org"}}},
		"matchName single label":      {ToFQDNs: []sdnv1alpha1.FQDNSelector{{MatchName: "localhost"}}},
		"matchName at max length":     {ToFQDNs: []sdnv1alpha1.FQDNSelector{{MatchName: strings.Repeat("a", 255)}}},
		"matchPattern subdomain":      {ToFQDNs: []sdnv1alpha1.FQDNSelector{{MatchPattern: "*.example.org"}}},
		"matchPattern multilevel":     {ToFQDNs: []sdnv1alpha1.FQDNSelector{{MatchPattern: "**.example.org"}}},
		"matchPattern infix":          {ToFQDNs: []sdnv1alpha1.FQDNSelector{{MatchPattern: "sub*.example.org"}}},
		"matchPattern match all":      {ToFQDNs: []sdnv1alpha1.FQDNSelector{{MatchPattern: "*"}}},
	}
	for name, rule := range cases {
		t.Run(name, func(t *testing.T) {
			r := newTestREST(t)
			if _, err := r.Create(ctxNS(), sgWithEgress("sg-ok", rule), nil, &metav1.CreateOptions{}); err != nil {
				t.Fatalf("Create with %s returned error: %v", name, err)
			}
			np := &CiliumNetworkPolicy{}
			if err := r.c.Get(context.Background(), types.NamespacedName{Namespace: testNamespace, Name: "sg-ok"}, np); err != nil {
				t.Fatalf("backing policy not found: %v", err)
			}
			if got := np.Spec.Egress[0]; !reflect.DeepEqual(got.ToFQDNs, rule.ToFQDNs) || !reflect.DeepEqual(reconstructPortRules(got.ToPorts), rule.ToPorts) {
				t.Fatalf("egress rule not projected 1:1: got %+v, want %+v", got, rule)
			}
		})
	}
}

// TestCreateRejectsNamespaceMismatch asserts Create rejects a SecurityGroup
// whose metadata.namespace differs from the request namespace, so a caller
// cannot post to one namespace and persist into another. The aggregated
// apiserver already enforces this before the storage is reached; binding it in
// the storage too keeps the storage self-defending and pins the contract.
func TestCreateRejectsNamespaceMismatch(t *testing.T) {
	r := newTestREST(t)
	in := &sdnv1alpha1.SecurityGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "sg-db", Namespace: "tenant-victim"},
		Spec:       sampleSpec(),
	}
	if _, err := r.Create(ctxNS(), in, nil, &metav1.CreateOptions{}); !apierrors.IsBadRequest(err) {
		t.Fatalf("Create with mismatched namespace: got err %v, want BadRequest", err)
	}
	// Nothing must have been persisted in either namespace.
	np := &CiliumNetworkPolicy{}
	if err := r.c.Get(context.Background(), types.NamespacedName{Namespace: "tenant-victim", Name: "sg-db"}, np); !apierrors.IsNotFound(err) {
		t.Fatalf("expected no policy in tenant-victim, got err %v", err)
	}
	if err := r.c.Get(context.Background(), types.NamespacedName{Namespace: testNamespace, Name: "sg-db"}, np); !apierrors.IsNotFound(err) {
		t.Fatalf("expected no policy in %s, got err %v", testNamespace, err)
	}
}

// TestUpdateRejectsNameMismatch asserts Update rejects an object whose
// metadata.name differs from the URL name, so a force-create/update cannot
// write a different object than the request target.
func TestUpdateRejectsNameMismatch(t *testing.T) {
	r := newTestREST(t)
	createSG(t, r, &sdnv1alpha1.SecurityGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "sg-db", Namespace: testNamespace},
		Spec:       sampleSpec(),
	})

	mismatched := &sdnv1alpha1.SecurityGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "sg-evil", Namespace: testNamespace},
		Spec:       sampleSpec(),
	}
	_, _, err := r.Update(ctxNS(), "sg-db",
		rest.DefaultUpdatedObjectInfo(mismatched), nil, nil, false, &metav1.UpdateOptions{})
	if !apierrors.IsBadRequest(err) {
		t.Fatalf("Update with mismatched name: got err %v, want BadRequest", err)
	}
	// The off-target name must not have been created.
	np := &CiliumNetworkPolicy{}
	if err := r.c.Get(context.Background(), types.NamespacedName{Namespace: testNamespace, Name: "sg-evil"}, np); !apierrors.IsNotFound(err) {
		t.Fatalf("expected no policy named sg-evil, got err %v", err)
	}
}
