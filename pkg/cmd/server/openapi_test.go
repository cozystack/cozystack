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

package server

import (
	"encoding/json"
	"strings"
	"testing"

	appsv1alpha1 "github.com/cozystack/cozystack/pkg/apis/apps/v1alpha1"
	celopenapi "k8s.io/apiserver/pkg/cel/openapi"
	"k8s.io/kube-openapi/pkg/spec3"
	"k8s.io/kube-openapi/pkg/validation/spec"
)

// tenantOpenAPISchema mirrors the shape of the real Tenant "Chart Values"
// schema (packages/system/tenant-rd/cozyrds/tenant.yaml): a typed object with
// declared properties and no top-level additionalProperties, plus a nested
// map that uses the safe object-form additionalProperties.
const tenantOpenAPISchema = `{
  "title": "Chart Values",
  "type": "object",
  "properties": {
    "host": {"type": "string"},
    "etcd": {"type": "boolean"},
    "resourceQuotas": {
      "type": "object",
      "additionalProperties": {
        "anyOf": [{"type": "integer"}, {"type": "string"}],
        "x-kubernetes-int-or-string": true
      }
    }
  }
}`

func newObjectContainer() *spec.Schema {
	return &spec.Schema{SchemaProps: spec.SchemaProps{
		Type:       spec.StringOrArray{"object"},
		Properties: map[string]spec.Schema{},
	}}
}

// TestPatchSpecOpenSpecPublishesPreserveUnknownFields asserts that the open
// ".spec" cozystack-api injects is published as
// x-kubernetes-preserve-unknown-fields:true and never as the boolean
// additionalProperties:true form that crashes the VAP type-checker (#2863).
// It covers both code paths: a schemaless resource and a custom schema that
// declares properties but no top-level additionalProperties (like Tenant).
func TestPatchSpecOpenSpecPublishesPreserveUnknownFields(t *testing.T) {
	cases := map[string]string{
		"schemaless":           "",
		"custom-no-additional": tenantOpenAPISchema,
	}

	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			target := newObjectContainer()
			if err := patchSpec(target, raw); err != nil {
				t.Fatalf("patchSpec: %v", err)
			}
			specSchema := target.Properties["spec"]

			if specSchema.AdditionalProperties != nil {
				t.Errorf("spec must not carry additionalProperties; got %#v", specSchema.AdditionalProperties)
			}
			if v, ok := specSchema.Extensions.GetBool("x-kubernetes-preserve-unknown-fields"); !ok || !v {
				t.Errorf("spec must set x-kubernetes-preserve-unknown-fields:true; extensions=%v", specSchema.Extensions)
			}
			if !specSchema.Type.Contains("object") {
				t.Errorf("spec must be type object; got %v", specSchema.Type)
			}

			// The published JSON is the actual contract KCM type-checks against.
			out, err := json.Marshal(specSchema)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			if strings.Contains(string(out), `"additionalProperties":true`) {
				t.Errorf("published spec still emits boolean additionalProperties:true (#2863): %s", out)
			}
			if !strings.Contains(string(out), `"x-kubernetes-preserve-unknown-fields":true`) {
				t.Errorf("published spec missing x-kubernetes-preserve-unknown-fields:true: %s", out)
			}
		})
	}
}

// TestPatchSpecKeepsObjectFormAdditionalProperties ensures we only rewrite the
// open/free-form spec: a custom schema that already declares an object-form
// additionalProperties (a real map type, which is safe for the type-checker)
// must be left untouched rather than overwritten with the extension.
func TestPatchSpecKeepsObjectFormAdditionalProperties(t *testing.T) {
	raw := `{"type":"object","additionalProperties":{"type":"string"}}`
	target := newObjectContainer()
	if err := patchSpec(target, raw); err != nil {
		t.Fatalf("patchSpec: %v", err)
	}
	specSchema := target.Properties["spec"]
	if specSchema.AdditionalProperties == nil || specSchema.AdditionalProperties.Schema == nil {
		t.Fatalf("object-form additionalProperties must be preserved; got %#v", specSchema.AdditionalProperties)
	}
	if v, ok := specSchema.Extensions.GetBool("x-kubernetes-preserve-unknown-fields"); ok && v {
		t.Errorf("must not add preserve-unknown-fields when a real map schema is declared")
	}
}

// TestPatchSpecLeavesNameDeclarationOffSpec keeps the published spec from
// carrying a declaration about metadata.name.
func TestPatchSpecLeavesNameDeclarationOffSpec(t *testing.T) {
	raw := `{"type":"object","x-cozystack-name":{"type":"string","maxLength":32},"x-other":true,"properties":{}}`
	target := newObjectContainer()
	if err := patchSpec(target, raw); err != nil {
		t.Fatalf("patchSpec: %v", err)
	}
	specSchema := target.Properties["spec"]
	if _, ok := specSchema.Extensions[appsv1alpha1.NameSchemaExtension]; ok {
		t.Errorf("published spec carries %s", appsv1alpha1.NameSchemaExtension)
	}
	if _, ok := specSchema.Extensions["x-other"]; !ok {
		t.Errorf("unrelated vendor extension dropped from spec")
	}
}

// TestPatchedSpecDoesNotPanicVAPTypeChecker is the behavioral regression test
// for #2863. SchemaDeclType is the exact entry point kube-controller-manager's
// ValidatingAdmissionPolicy status controller uses to type-check a VAP against
// the published resource schema. Before the fix, the boolean
// additionalProperties:true on ".spec" made it nil-dereference
// (k8s.io/apiserver/pkg/cel/openapi.isExtension), crash-looping KCM. With the
// preserve-unknown-fields form it returns a valid type.
//
// This test panics (fails) on the pre-fix code and passes after it.
func TestPatchedSpecDoesNotPanicVAPTypeChecker(t *testing.T) {
	cases := map[string]string{
		"schemaless":  "",
		"tenant-like": tenantOpenAPISchema,
	}

	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			// Resource-shaped object, as published per kind by cozystack-api.
			obj := &spec.Schema{SchemaProps: spec.SchemaProps{
				Type: spec.StringOrArray{"object"},
				Properties: map[string]spec.Schema{
					"apiVersion": {SchemaProps: spec.SchemaProps{Type: spec.StringOrArray{"string"}}},
					"kind":       {SchemaProps: spec.SchemaProps{Type: spec.StringOrArray{"string"}}},
					"spec":       {},
				},
			}}
			if err := patchSpec(obj, raw); err != nil {
				t.Fatalf("patchSpec: %v", err)
			}

			// Round-trip through JSON so we type-check the serialized form that
			// is actually served on /openapi/v3 and read by KCM.
			rawJSON, err := json.Marshal(obj)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			var published spec.Schema
			if err := json.Unmarshal(rawJSON, &published); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}

			// isResourceRoot=true matches how the type-checker treats a matched
			// top-level resource.
			declType := celopenapi.SchemaDeclType(&published, true)
			if declType == nil {
				t.Fatalf("SchemaDeclType returned nil for %s", name)
			}
		})
	}
}

// hasBooleanAdditionalProperties walks the schema and reports whether any node
// carries a boolean-form additionalProperties (inner Schema == nil) — the
// construct that crashes the VAP type-checker, in either its true or false JSON
// form.
func hasBooleanAdditionalProperties(s *spec.Schema) bool {
	if s == nil {
		return false
	}
	if ap := s.AdditionalProperties; ap != nil {
		if ap.Schema == nil {
			return true
		}
		if hasBooleanAdditionalProperties(ap.Schema) {
			return true
		}
	}
	for k := range s.Properties {
		p := s.Properties[k]
		if hasBooleanAdditionalProperties(&p) {
			return true
		}
	}
	if s.Items != nil {
		if hasBooleanAdditionalProperties(s.Items.Schema) {
			return true
		}
		for i := range s.Items.Schemas {
			if hasBooleanAdditionalProperties(&s.Items.Schemas[i]) {
				return true
			}
		}
	}
	for _, branch := range [][]spec.Schema{s.AllOf, s.AnyOf, s.OneOf} {
		for i := range branch {
			if hasBooleanAdditionalProperties(&branch[i]) {
				return true
			}
		}
	}
	return hasBooleanAdditionalProperties(s.Not)
}

// TestPatchSpecSanitizesUserSuppliedBooleanAdditionalProperties is the
// regression test for the review finding on #2867: ApplicationDefinition
// schemas are untrusted input, and a user-supplied boolean additionalProperties
// — declared explicitly at the top level, or nested anywhere under
// properties/items/additionalProperties/allOf/anyOf/oneOf/not — reintroduces the
// exact #2863 KCM crash. patchSpec must neutralize every such node (both the true
// and false forms, since both carry a nil inner schema), at any depth, so the
// published schema can never crash the VAP type-checker.
//
// Two assertions guard each case. SchemaDeclType only descends into properties,
// items, and additionalProperties.Schema, so the top-level / nested-under-
// properties / nested-under-items / nested-under-additionalproperties cases are
// type-checker-reachable: they nil-deref (panic) SchemaDeclType on the
// pre-sanitizer code. The allOf/anyOf/oneOf/not cases are defense-in-depth —
// SchemaDeclType never traverses those branches, so it is the
// hasBooleanAdditionalProperties assertion, not the SchemaDeclType check, that
// keeps their recursion lines from regressing silently.
func TestPatchSpecSanitizesUserSuppliedBooleanAdditionalProperties(t *testing.T) {
	cases := map[string]string{
		"top-level-boolean-true":            `{"type":"object","additionalProperties":true}`,
		"top-level-boolean-false":           `{"type":"object","additionalProperties":false}`,
		"nested-under-properties":           `{"type":"object","properties":{"foo":{"type":"object","additionalProperties":true}}}`,
		"nested-under-items":                `{"type":"object","properties":{"list":{"type":"array","items":{"type":"object","additionalProperties":true}}}}`,
		"nested-under-additionalproperties": `{"type":"object","additionalProperties":{"type":"object","additionalProperties":true}}`,
		"nested-under-allof":                `{"type":"object","allOf":[{"type":"object","additionalProperties":false}]}`,
		"nested-under-anyof":                `{"type":"object","anyOf":[{"type":"object","additionalProperties":true}]}`,
		"nested-under-oneof":                `{"type":"object","oneOf":[{"type":"object","additionalProperties":false}]}`,
		"nested-under-not":                  `{"type":"object","not":{"type":"object","additionalProperties":true}}`,
	}

	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			obj := &spec.Schema{SchemaProps: spec.SchemaProps{
				Type: spec.StringOrArray{"object"},
				Properties: map[string]spec.Schema{
					"apiVersion": {SchemaProps: spec.SchemaProps{Type: spec.StringOrArray{"string"}}},
					"kind":       {SchemaProps: spec.SchemaProps{Type: spec.StringOrArray{"string"}}},
					"spec":       {},
				},
			}}
			if err := patchSpec(obj, raw); err != nil {
				t.Fatalf("patchSpec: %v", err)
			}

			// Round-trip through JSON: this is what is actually served and what
			// KCM type-checks.
			rawJSON, err := json.Marshal(obj)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			var published spec.Schema
			if err := json.Unmarshal(rawJSON, &published); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}

			// (1) no boolean-form additionalProperties survives anywhere
			if hasBooleanAdditionalProperties(&published) {
				t.Errorf("published schema still contains a boolean additionalProperties node (#2863): %s", rawJSON)
			}
			// (2) the published schema does not crash the VAP type-checker
			declType := celopenapi.SchemaDeclType(&published, true)
			if declType == nil {
				t.Fatalf("SchemaDeclType returned nil for %s", name)
			}
		})
	}
}

// tenants.core.cozystack.io is a second view of the apps Tenant and publishes
// the same spec schema, in both OpenAPI versions; other core kinds are left
// as generated.
func TestCoreTenantSpecCarriesTheTenantSchema(t *testing.T) {
	kinds := map[string]string{"Tenant": tenantOpenAPISchema}
	other := "com.github.cozystack.cozystack.pkg.apis.core.v1alpha1.TenantModule"

	t.Run("v3", func(t *testing.T) {
		doc := &spec3.OpenAPI{Components: &spec3.Components{Schemas: map[string]*spec.Schema{
			coreTenantRef: newObjectContainer(),
			other:         newObjectContainer(),
		}}, Paths: &spec3.Paths{Paths: map[string]*spec3.Path{}}}
		out, err := BuildPostProcessV3(kinds)(doc)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := out.Components.Schemas[coreTenantRef].Properties["spec"].Properties["host"]; !ok {
			t.Errorf("core Tenant spec lacks the Tenant schema: %+v", out.Components.Schemas[coreTenantRef].Properties["spec"])
		}
		if _, ok := out.Components.Schemas[other].Properties["spec"]; ok {
			t.Errorf("another core kind got a spec")
		}
	})
	t.Run("v2", func(t *testing.T) {
		sw := &spec.Swagger{SwaggerProps: spec.SwaggerProps{
			Definitions: spec.Definitions{coreTenantRef: *newObjectContainer()},
			Paths:       &spec.Paths{Paths: map[string]spec.PathItem{}},
		}}
		out, err := BuildPostProcessV2(kinds)(sw)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := out.Definitions[coreTenantRef].Properties["spec"].Properties["host"]; !ok {
			t.Errorf("core Tenant spec lacks the Tenant schema: %+v", out.Definitions[coreTenantRef].Properties["spec"])
		}
	})
}

func TestCoreTenantPathsRefuseStrategicMergePatch(t *testing.T) {
	patchOp := func() *spec3.Path {
		return &spec3.Path{PathProps: spec3.PathProps{Patch: &spec3.Operation{OperationProps: spec3.OperationProps{
			RequestBody: &spec3.RequestBody{RequestBodyProps: spec3.RequestBodyProps{Content: map[string]*spec3.MediaType{
				smp:                            {},
				"application/merge-patch+json": {},
			}}},
		}}}}
	}
	tenant := "/apis/core.cozystack.io/v1alpha1/namespaces/{namespace}/tenants/{name}"
	module := "/apis/core.cozystack.io/v1alpha1/namespaces/{namespace}/tenantmodules/{name}"
	doc := &spec3.OpenAPI{
		Components: &spec3.Components{Schemas: map[string]*spec.Schema{}},
		Paths:      &spec3.Paths{Paths: map[string]*spec3.Path{tenant: patchOp(), module: patchOp()}},
	}
	out, err := BuildPostProcessV3(nil)(doc)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := out.Paths.Paths[tenant].Patch.RequestBody.Content[smp]; ok {
		t.Errorf("the core Tenant path still accepts a strategic merge patch")
	}
	if _, ok := out.Paths.Paths[tenant].Patch.RequestBody.Content["application/merge-patch+json"]; !ok {
		t.Errorf("the core Tenant path lost the merge patch")
	}
	if _, ok := out.Paths.Paths[module].Patch.RequestBody.Content[smp]; !ok {
		t.Errorf("another core path lost its strategic merge patch")
	}
	for p, want := range map[string]bool{
		"/apis/core.cozystack.io/v1alpha1/tenants":                                 true,
		"/apis/core.cozystack.io/v1alpha1/namespaces/{namespace}/tenants":          true,
		"/apis/core.cozystack.io/v1alpha1/namespaces/{namespace}/tenantsecrets":    false,
		"/apis/core.cozystack.io/v1alpha1/namespaces/tenants/tenantmodules/{name}": false,
		"/apis/apps.cozystack.io/v1alpha1/namespaces/{namespace}/tenants":          false,
	} {
		if got := isCoreTenantPath(p); got != want {
			t.Errorf("isCoreTenantPath(%q) = %v, want %v", p, got, want)
		}
	}
}
