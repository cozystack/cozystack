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
	"encoding/json"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/apiserver/pkg/registry/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	internalv1alpha1 "github.com/cozystack/cozystack/api/internalapi/v1alpha1"
)

// testEtcdSchema has schema defaults for every field, as the etcd chart
// does: they must not hide what the user left unset from applicationDefaults.
const testEtcdSchema = `{"type":"object","properties":{
  "replicas":{"type":"integer","default":3},
  "storageClass":{"type":"string","default":""},
  "resources":{"type":"object","default":{},"properties":{
    "cpu":{"type":"string","default":"1000m"},
    "memory":{"type":"string","default":"512Mi"}}}}}`

func moduleDefaultsREST(t *testing.T, defaults string) *REST {
	t.Helper()
	r := newTenantREST(t, defaultsConfig(defaults))
	r.defaultsReader = r.c
	r.SetTenantModules(map[string]TenantModuleSource{
		"Etcd":       {Plural: "etcds", OpenAPISchema: testEtcdSchema},
		"Monitoring": {Plural: "monitorings", OpenAPISchema: testMonitoringSchema},
	})
	return r
}

func storedEtcd(t *testing.T, r *REST, name string) map[string]any {
	t.Helper()
	claim := &internalv1alpha1.TenantClaim{}
	if err := r.c.Get(context.Background(), client.ObjectKey{Namespace: "tenant-acme", Name: name}, claim); err != nil {
		t.Fatal(err)
	}
	var values struct {
		Modules map[string]map[string]any `json:"modules"`
	}
	if err := json.Unmarshal(claim.Spec.Values.Raw, &values); err != nil {
		t.Fatal(err)
	}
	return values.Modules["etcd"]
}

func asJSON(v any) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

// A module turned on by a create takes its kind's applicationDefaults under
// what the Tenant sets, before the schema defaults fill the rest.
func TestTenantModuleTakesApplicationDefaultsOnCreate(t *testing.T) {
	r := moduleDefaultsREST(t, `{"etcds":{"replicas":5,"storageClass":"replicated","resources":{"memory":"2Gi","cpu":"2"}}}`)
	ctx := request.WithNamespace(context.Background(), "tenant-acme")
	if _, err := r.Create(ctx, tenantApp("a", "tenant-acme", `{"etcd":true,"modules":{"etcd":{"replicas":1,"resources":{"cpu":"500m"}}}}`), nil, &metav1.CreateOptions{}); err != nil {
		t.Fatalf("create: %v", err)
	}
	want := `{"replicas":1,"resources":{"cpu":"500m","memory":"2Gi"},"storageClass":"replicated"}`
	if got := asJSON(storedEtcd(t, r, "a")); got != want {
		t.Errorf("stored etcd %s, want %s", got, want)
	}
}

// A module that is off takes none; turning it on later takes them, and an
// update that leaves an enabled module on does not touch it again.
func TestTenantModuleTakesApplicationDefaultsWhenTurnedOn(t *testing.T) {
	r := moduleDefaultsREST(t, `{"etcds":{"replicas":5}}`)
	ctx := request.WithNamespace(context.Background(), "tenant-acme")
	if _, err := r.Create(ctx, tenantApp("b", "tenant-acme", `{"etcd":false}`), nil, &metav1.CreateOptions{}); err != nil {
		t.Fatalf("create: %v", err)
	}
	if got := storedEtcd(t, r, "b"); got != nil {
		t.Fatalf("a module that is off got %v", got)
	}
	update := func(spec string) {
		t.Helper()
		if _, _, err := r.Update(ctx, "b", rest.DefaultUpdatedObjectInfo(tenantApp("b", "tenant-acme", spec)), nil, nil, false, &metav1.UpdateOptions{}); err != nil {
			t.Fatalf("update %s: %v", spec, err)
		}
	}
	update(`{"etcd":true}`)
	if got := storedEtcd(t, r, "b")["replicas"]; asJSON(got) != "5" {
		t.Fatalf("turned on: replicas %v, want 5", got)
	}

	cm := defaultsConfig(`{"etcds":{"replicas":7,"storageClass":"fast"}}`)
	if err := r.c.Update(ctx, cm); err != nil {
		t.Fatal(err)
	}
	update(`{"etcd":true,"modules":{"etcd":{"replicas":5,"storageClass":"","resources":{"cpu":"1000m","memory":"512Mi"}}},"host":"x"}`)
	if got := asJSON(storedEtcd(t, r, "b")); got != `{"replicas":5,"resources":{"cpu":"1000m","memory":"512Mi"},"storageClass":""}` {
		t.Errorf("an update of an enabled module changed it: %s", got)
	}
}

// An entry its kind's schema refuses is skipped as a whole; the write
// still succeeds.
func TestTenantModuleSkipsApplicationDefaultsItsSchemaRefuses(t *testing.T) {
	r := moduleDefaultsREST(t, `{"etcds":{"replicas":5,"bogus":true}}`)
	ctx := request.WithNamespace(context.Background(), "tenant-acme")
	if _, err := r.Create(ctx, tenantApp("c", "tenant-acme", `{"etcd":true}`), nil, &metav1.CreateOptions{}); err != nil {
		t.Fatalf("create: %v", err)
	}
	if got := storedEtcd(t, r, "c"); got != nil {
		t.Errorf("stored etcd %s took a refused entry", asJSON(got))
	}
}
