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

package observabilityproxy

import (
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	corev1listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
)

// The cases mirror packages/system/monitoring-agents/tests/
// fluent-bit_tenant_log_routing_test.yaml: reads must resolve to the store
// the collector wrote to.
func TestStoreResolver(t *testing.T) {
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	add := func(name string, labels map[string]string) {
		if err := indexer.Add(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}); err != nil {
			t.Fatal(err)
		}
	}
	add("cozy-system", nil)
	add("tenant-empty", map[string]string{monitoringLabel: ""})
	for ns, target := range map[string]string{
		"tenant-root":          "tenant-root",
		"tenant-inherits-root": "tenant-root",
		"tenant-a":             "tenant-a",
		"tenant-a-child":       "tenant-a",
	} {
		add(ns, map[string]string{monitoringLabel: target})
	}
	// A fallback of drop applies only to a namespace without a store of its
	// own.
	add("tenant-b", map[string]string{monitoringLabel: "tenant-b", fallbackLabel: "drop"})
	add("tenant-a-dropped", map[string]string{monitoringLabel: "tenant-a", fallbackLabel: "drop"})
	add("tenant-forged", map[string]string{monitoringLabel: "pod.tenant-b"})
	lister := corev1listers.NewNamespaceLister(indexer)
	synced := func() bool { return true }
	if got, err := NewStoreResolver(lister, synced, "tenant-root").Resolve("tenant-forged"); err == nil {
		t.Fatalf("label naming a host outside a namespace resolved to %q", got)
	}

	// want "" is ErrNoStore: the root tenant takes nothing of another
	// tenant, so a namespace whose only store would be the root's has none.
	tests := []struct {
		root, ns, want string
	}{
		{"tenant-root", "cozy-system", "tenant-root"},
		{"tenant-root", "tenant-empty", ""},
		{"tenant-root", "tenant-root", "tenant-root"},
		{"tenant-root", "tenant-inherits-root", ""},
		{"tenant-root", "tenant-a", "tenant-a"},
		{"tenant-root", "tenant-a-child", "tenant-a"},
		{"tenant-root", "tenant-a-dropped", ""},
		{"tenant-root", "tenant-b", "tenant-b"},
		{"tenant-root", "tenant-gone", "tenant-root"},
		{"tenant-a", "tenant-a", "tenant-a"},
		{"tenant-a", "tenant-a-child", ""},
		{"tenant-a", "tenant-root", "tenant-root"},
		{"tenant-a", "tenant-inherits-root", "tenant-root"},
		{"tenant-a", "cozy-system", "tenant-a"},
	}
	for _, tt := range tests {
		r := NewStoreResolver(lister, synced, tt.root)
		got, err := r.Resolve(tt.ns)
		if tt.want == "" {
			if !errors.Is(err, ErrNoStore) {
				t.Errorf("root=%s Resolve(%s) = %q, %v, want ErrNoStore", tt.root, tt.ns, got, err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("root=%s Resolve(%s) error: %v", tt.root, tt.ns, err)
		}
		if got != tt.want {
			t.Errorf("root=%s Resolve(%s) = %s, want %s", tt.root, tt.ns, got, tt.want)
		}
	}
}

// TestStoreResolverUnsynced: before the first list, every namespace looks
// absent, and an absent one resolves to the root store; a labeled
// namespace would read the wrong store.
func TestStoreResolverUnsynced(t *testing.T) {
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	r := NewStoreResolver(corev1listers.NewNamespaceLister(indexer), func() bool { return false }, "tenant-root")
	if got, err := r.Resolve("tenant-a"); err == nil {
		t.Fatalf("unsynced cache resolved tenant-a to %q", got)
	}
}
