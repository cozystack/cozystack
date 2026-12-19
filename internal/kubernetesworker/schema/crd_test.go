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

package schema_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"testing"

	"github.com/cozystack/cozystack/internal/kubernetesworker/config"

	apiextensions "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextvalidation "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/validation"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	schemacel "k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	apiservervalidation "k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"sigs.k8s.io/yaml"
)

const (
	crdPath = "../../../packages/system/kubernetes-worker-classes-crds/definitions/cozystack.io_workerclasses.yaml"
)

func readCRD(t *testing.T) *apiextensionsv1.CustomResourceDefinition {
	t.Helper()
	raw, err := os.ReadFile(crdPath)
	if err != nil {
		t.Fatalf("read CRD: %v", err)
	}
	var crd apiextensionsv1.CustomResourceDefinition
	if err := yaml.Unmarshal(raw, &crd); err != nil {
		t.Fatalf("unmarshal CRD: %v", err)
	}
	return &crd
}

type admission struct {
	cel        *schemacel.Validator
	structural *schema.Structural
	schema     apiservervalidation.SchemaValidator
}

// rootAdmission compiles the whole-object schema, not only spec: the rule
// that reserves the family alias names reads metadata.name, which CEL sees only
// from the resource root.
func rootAdmission(t *testing.T) *admission {
	t.Helper()
	crd := readCRD(t)
	var props *apiextensionsv1.JSONSchemaProps
	for i := range crd.Spec.Versions {
		v := &crd.Spec.Versions[i]
		if v.Name == "v1alpha1" && v.Schema != nil && v.Schema.OpenAPIV3Schema != nil {
			props = v.Schema.OpenAPIV3Schema
		}
	}
	if props == nil {
		t.Fatal("v1alpha1 schema not found in CRD")
	}
	if len(props.XValidations) == 0 {
		t.Fatal("root schema carries no x-kubernetes-validations; the type-level XValidation marker did not generate")
	}
	var internal apiextensions.JSONSchemaProps
	if err := apiextensionsv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(props, &internal, nil); err != nil {
		t.Fatalf("convert schema: %v", err)
	}
	structural, err := schema.NewStructural(&internal)
	if err != nil {
		t.Fatalf("structural schema: %v", err)
	}
	sv, _, err := apiservervalidation.NewSchemaValidator(&internal)
	if err != nil {
		t.Fatalf("schema validator: %v", err)
	}
	return &admission{
		cel:        schemacel.NewValidator(structural, true, celconfig.PerCallLimit),
		structural: structural,
		schema:     sv,
	}
}

// errors returns what admission reports for obj, given oldObj on an update
// and nil on a create.
func (a *admission) errors(obj, oldObj map[string]any) field.ErrorList {
	errs := apiservervalidation.ValidateCustomResource(nil, obj, a.schema)
	var old any
	if oldObj != nil {
		old = oldObj
	}
	celErrs, _ := a.cel.Validate(context.TODO(), nil, a.structural, obj, old, celconfig.RuntimeCELCostBudget)
	return append(errs, celErrs...)
}

func class(name string, spec map[string]any) map[string]any {
	return map[string]any{
		"apiVersion": "cozystack.io/v1alpha1",
		"kind":       "WorkerClass",
		"metadata":   map[string]any{"name": name},
		"spec":       spec,
	}
}

func talos(extra map[string]any) map[string]any {
	settings := map[string]any{
		"version":             "v1.13.9",
		"schematicID":         "class123",
		"imageFactoryURL":     "https://factory.example.com",
		"installerRepository": "registry.example.com/installer",
	}
	for k, v := range extra {
		if v == nil {
			delete(settings, k)
			continue
		}
		settings[k] = v
	}
	return settings
}

func spec(extra map[string]any) map[string]any {
	out := map[string]any{"bootstrap": "talos", "talos": talos(nil)}
	for k, v := range extra {
		out[k] = v
	}
	return out
}

const digest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"

func kairos(extra map[string]any) map[string]any {
	out := map[string]any{"bootstrap": "kairos", "image": map[string]any{"kubernetesVersion": "v1.35.2", "reference": "registry.example.com/kairos/worker@" + digest}}
	for k, v := range extra {
		out[k] = v
	}
	return out
}

func image(version, reference string) map[string]any {
	return kairos(map[string]any{"image": map[string]any{"kubernetesVersion": version, "reference": reference}})
}

func modules(parameters ...any) map[string]any {
	return spec(map[string]any{"kernelModules": []any{map[string]any{"name": "nvme_tcp", "parameters": parameters}}})
}

func TestCreate(t *testing.T) {
	a := rootAdmission(t)
	tests := []struct {
		name   string
		obj    map[string]any
		reject bool
	}{
		{"a complete Talos class", class("hoster-talos", spec(nil)), false},
		{"a malformed reserved Talos name", class("talos-custom", spec(nil)), true},
		{"a short generated hash", class("legacy-12345678", spec(nil)), true},
		{"a generated name", class("talos-0123456789abcdef0123456789abcdef01234567", spec(nil)), false},
		{"the talos alias as a name", class("talos", spec(nil)), true},
		{"the reserved kairos name", class("kairos", spec(nil)), true},
		{"no Talos settings", class("c", map[string]any{"bootstrap": "talos"}), true},
		{"no Talos version", class("c", spec(map[string]any{"talos": talos(map[string]any{"version": nil})})), true},
		{"no schematic", class("c", spec(map[string]any{"talos": talos(map[string]any{"schematicID": nil})})), true},
		{"no factory URL", class("c", spec(map[string]any{"talos": talos(map[string]any{"imageFactoryURL": nil})})), true},
		{"an empty factory URL, checked by admission where a pool uses it", class("c", spec(map[string]any{"talos": talos(map[string]any{"imageFactoryURL": ""})})), false},
		{"no installer repository", class("c", spec(map[string]any{"talos": talos(map[string]any{"installerRepository": nil})})), true},
		{"an empty installer repository", class("c", spec(map[string]any{"talos": talos(map[string]any{"installerRepository": ""})})), true},
		{"an installer repository with shell syntax", class("c", spec(map[string]any{"talos": talos(map[string]any{"installerRepository": "registry.example.com/$(id)"})})), true},
		{"an installer repository on an IPv6 literal", class("c", spec(map[string]any{"talos": talos(map[string]any{"installerRepository": "[2001:db8::1]:5000/installer"})})), false},
		{"a Talos minor, checked by admission where a pool uses it", class("c", spec(map[string]any{"talos": talos(map[string]any{"version": "v1.13"})})), false},
		{"optional settings", class("c", spec(map[string]any{"talos": talos(map[string]any{
			"imageFactoryCA":  "-----BEGIN CERTIFICATE-----",
			"registryMirrors": map[string]any{"ghcr.io": map[string]any{"endpoints": []any{"https://mirror.example.com"}}},
			"sysctls":         map[string]any{"user.max_user_namespaces": "11255"},
		})})), false},
		{"a Talos class with an image", class("c", spec(map[string]any{"image": kairos(nil)["image"]})), true},
		{"a Kairos class", class("hoster-kairos", kairos(nil)), false},
		{"a Kairos class with a tag beside the digest", class("c", image("v1.35.2", "registry.example.com:5000/kairos/worker:v1.35.2@"+digest)), false},
		{"a Kairos class without an image", class("c", map[string]any{"bootstrap": "kairos"}), true},
		{"a Kairos class with Talos settings", class("c", kairos(map[string]any{"talos": talos(nil)})), true},
		{"a Kairos class with kernel modules", class("c", kairos(map[string]any{"kernelModules": []any{}})), true},
		{"a Kairos class with a KubeVirt source", class("c", kairos(map[string]any{"substrates": map[string]any{"kubevirt": map[string]any{}}})), true},
		{"a Kairos class with a Proxmox template", class("c", kairos(map[string]any{"substrates": map[string]any{"proxmox": map[string]any{"templateTags": []any{"kairos-worker-v1.35"}}}})), false},
		{"a Kairos image pinned by tag only", class("c", image("v1.35.2", "registry.example.com/kairos/worker:v1.35.2")), true},
		{"a Kairos image with a short digest", class("c", image("v1.35.2", "registry.example.com/kairos/worker@sha256:1111")), true},
		{"a Kairos image with a scheme", class("c", image("v1.35.2", "docker://registry.example.com/kairos/worker@"+digest)), true},
		{"a Kairos image with a Kubernetes minor", class("c", image("v1.35", "registry.example.com/kairos/worker@"+digest)), true},
		{"a Kairos image with a pre-release", class("c", image("v1.35.2-rc.1", "registry.example.com/kairos/worker@"+digest)), true},
		{"a Kairos class named like a generated one", class("kairos-v1-35-0123456789abcdef0123456789abcdef01234567", kairos(nil)), false},
		{"a malformed reserved Kairos name", class("kairos-custom", kairos(nil)), true},
		{"the kairos alias as a Kairos class name", class("kairos", kairos(nil)), true},
		{"an unknown bootstrap", class("c", map[string]any{"bootstrap": "ubuntu", "talos": talos(nil)}), true},
		{"no bootstrap", class("c", map[string]any{"talos": talos(nil)}), true},
		{"no spec", map[string]any{"apiVersion": "cozystack.io/v1alpha1", "kind": "WorkerClass", "metadata": map[string]any{"name": "c"}}, true},
		{"empty modules", class("c", spec(map[string]any{"kernelModules": []any{}})), false},
		{"module parameter key=value", class("c", modules("io_timeout=30")), false},
		{"module parameter with a shell expansion", class("c", modules("x=$(id)")), true},
		{"module parameter with a space", class("c", modules("a b")), true},
		{"module parameter with a quote", class("c", modules("a='b'")), true},
		{"module parameter with a backslash", class("c", modules(`a\\b`)), true},
		{"module parameter empty", class("c", modules("")), true},
		{"a builtin image with a fixed identity", class("c", spec(map[string]any{"substrates": map[string]any{"kubevirt": map[string]any{"osImage": map[string]any{"builtin": map[string]any{"version": "v1.13.6", "schematicID": "abc123"}}}}})), false},
		{"a builtin image without its identity", class("c", spec(map[string]any{"substrates": map[string]any{"kubevirt": map[string]any{"osImage": map[string]any{"builtin": map[string]any{}}}}})), true},
		{"two image sources", class("c", spec(map[string]any{"substrates": map[string]any{"kubevirt": map[string]any{"osImage": map[string]any{"builtin": map[string]any{"version": "v1.13.6", "schematicID": "abc123"}, "factory": map[string]any{}}}}})), true},
		{"a Proxmox template", class("c", spec(map[string]any{"substrates": map[string]any{"proxmox": map[string]any{"templateTags": []any{"talos-v1.13.9"}}}})), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errs := a.errors(tt.obj, nil)
			if got := len(errs) > 0; got != tt.reject {
				t.Errorf("rejected=%v, want %v; errors: %v", got, tt.reject, errs)
			}
		})
	}
}

func TestSpecIsImmutable(t *testing.T) {
	a := rootAdmission(t)
	tests := []struct {
		name     string
		old, new map[string]any
		reject   bool
	}{
		{"unchanged", class("c", spec(nil)), class("c", spec(nil)), false},
		{"another Talos release", class("c", spec(nil)), class("c", spec(map[string]any{"talos": talos(map[string]any{"version": "v1.13.10"})})), true},
		{"added sysctls", class("c", spec(nil)), class("c", spec(map[string]any{"talos": talos(map[string]any{"sysctls": map[string]any{"a": "1"}})})), true},
		{"added modules", class("c", spec(nil)), class("c", spec(map[string]any{"kernelModules": []any{}})), true},
		{"an unchanged Kairos class", class("c", kairos(nil)), class("c", kairos(nil)), false},
		{"another Kairos image", class("c", kairos(nil)), class("c", image("v1.35.3", "registry.example.com/kairos/worker@"+digest)), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errs := a.errors(tt.new, tt.old)
			if got := len(errs) > 0; got != tt.reject {
				t.Errorf("rejected=%v, want %v; errors: %v", got, tt.reject, errs)
			}
		})
	}
}

func TestCRDPassesInstallTimeValidation(t *testing.T) {
	crd := readCRD(t)
	if crd.Spec.Scope != apiextensionsv1.ClusterScoped {
		t.Errorf("scope is %q, want Cluster", crd.Spec.Scope)
	}
	crd.Status.StoredVersions = []string{"v1alpha1"}
	var internal apiextensions.CustomResourceDefinition
	if err := apiextensionsv1.Convert_v1_CustomResourceDefinition_To_apiextensions_CustomResourceDefinition(crd, &internal, nil); err != nil {
		t.Fatalf("convert CRD: %v", err)
	}
	for _, e := range apiextvalidation.ValidateCustomResourceDefinition(context.TODO(), &internal) {
		t.Errorf("apiserver would reject this CRD: %v", e)
	}
}

func TestKeptCRD(t *testing.T) {
	if got := readCRD(t).Annotations["helm.sh/resource-policy"]; got != "keep" {
		t.Fatalf("resource-policy=%q, want keep", got)
	}
}

// Every class the platform migration generates must pass the CRD, or the pool
// it is for stays without a class: whatever the resolver accepts from a pool
// without a class, the CRD accepts in a class.
func TestTheCRDAcceptsEveryLegacyClass(t *testing.T) {
	a := rootAdmission(t)
	for name, pool := range legacyPools(t) {
		t.Run(name, func(t *testing.T) {
			className, spec, _, err := config.LegacyClass(pool)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(spec)
			if err != nil {
				t.Fatal(err)
			}
			var obj map[string]any
			if err = json.Unmarshal(raw, &obj); err != nil {
				t.Fatal(err)
			}
			if errs := a.errors(class(className, obj), nil); len(errs) > 0 {
				t.Fatalf("refused: %v", errs)
			}
		})
	}
}

func legacyPools(t *testing.T) map[string]map[string]any {
	t.Helper()
	const dir = "../config/testdata/"
	pools := map[string]map[string]any{}
	raw, err := os.ReadFile(dir + "legacy-pools.json")
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(raw, &pools); err != nil {
		t.Fatal(err)
	}
	if raw, err = os.ReadFile(dir + "resolution.json"); err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Name  string         `json:"name"`
		Class any            `json:"class"`
		Pool  map[string]any `json:"pool"`
		Error string         `json:"error"`
	}
	if err = json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	for _, tc := range cases {
		if tc.Class == nil && tc.Error == "" {
			pools["corpus: "+tc.Name] = tc.Pool
		}
	}
	return pools
}

// A pool stored before WorkerClass could hold more mirrors, endpoints or
// sysctls than a class may; the migration refuses such a pool instead of
// creating a class the API server rejects, and keeps the CRD's limit itself.
func TestALegacyPoolPastTheCRDLimitsIsRefusedAndOneAtThemIsAccepted(t *testing.T) {
	a := rootAdmission(t)
	entries := func(n int, value func(int) any) map[string]any {
		out := map[string]any{}
		for i := range n {
			out[fmt.Sprintf("r%d.example.com", i)] = value(i)
		}
		return out
	}
	urls := func(n int) []any {
		out := make([]any, n)
		for i := range out {
			out[i] = fmt.Sprintf("https://m%d.example.com", i)
		}
		return out
	}
	mirror := func(int) any { return map[string]any{"endpoints": []any{"https://mirror.example.com"}} }
	sysctl := func(int) any { return "1" }
	for _, limit := range []struct {
		name     string
		at, past map[string]any
	}{
		{"registryMirrors", map[string]any{"registryMirrors": entries(64, mirror)}, map[string]any{"registryMirrors": entries(65, mirror)}},
		{"endpoints", map[string]any{"registryMirrors": map[string]any{"docker.io": map[string]any{"endpoints": urls(32)}}}, map[string]any{"registryMirrors": map[string]any{"docker.io": map[string]any{"endpoints": urls(33)}}}},
		{"sysctls", map[string]any{"sysctls": entries(128, sysctl)}, map[string]any{"sysctls": entries(129, sysctl)}},
	} {
		t.Run(limit.name, func(t *testing.T) {
			className, spec, _, err := config.LegacyClass(map[string]any{"talos": limit.at})
			if err != nil {
				t.Fatalf("at the limit: %v", err)
			}
			raw, _ := json.Marshal(spec)
			var obj map[string]any
			if err = json.Unmarshal(raw, &obj); err != nil {
				t.Fatal(err)
			}
			if errs := a.errors(class(className, obj), nil); len(errs) > 0 {
				t.Fatalf("the CRD refuses a class at the limit: %v", errs)
			}
			if _, _, _, err = config.LegacyClass(map[string]any{"talos": limit.past}); err == nil {
				t.Fatal("the migration accepts a pool past the limit")
			}
		})
	}
}

// The chart before WorkerClass rendered registry mirrors verbatim; a key a
// class cannot carry would change the pool's templates on the move.
func TestALegacyPoolWithAMirrorKeyAClassCannotCarryIsRefused(t *testing.T) {
	pool := map[string]any{"talos": map[string]any{"registryMirrors": map[string]any{"docker.io": map[string]any{"endpoints": []any{"https://mirror.example.com"}, "tls": map[string]any{"insecureSkipVerify": true}}}}}
	if _, _, _, err := config.LegacyClass(pool); err == nil {
		t.Fatal("the migration accepts a mirror key the class drops")
	}
}

// The API server writes a schema default into a stored class, the controller
// then hashes a spec it did not generate, and every generated name stops
// matching its content.
func TestTheWorkerClassSpecDeclaresNoDefaults(t *testing.T) {
	var walk func(path string, schema apiextensionsv1.JSONSchemaProps)
	walk = func(path string, schema apiextensionsv1.JSONSchemaProps) {
		if schema.Default != nil {
			t.Errorf("%s declares a default", path)
		}
		for name, child := range schema.Properties {
			walk(path+"."+name, child)
		}
		if schema.Items != nil && schema.Items.Schema != nil {
			walk(path+"[]", *schema.Items.Schema)
		}
		if schema.AdditionalProperties != nil && schema.AdditionalProperties.Schema != nil {
			walk(path+"{}", *schema.AdditionalProperties.Schema)
		}
	}
	for _, version := range readCRD(t).Spec.Versions {
		walk("spec", version.Schema.OpenAPIV3Schema.Properties["spec"])
	}
}
