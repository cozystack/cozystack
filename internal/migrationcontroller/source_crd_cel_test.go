// SPDX-License-Identifier: Apache-2.0

package migrationcontroller

import (
	"context"
	"os"
	"testing"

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

// sourceCRDPath is the generated CRD the chart ships. The rules under test are
// compiled from the XValidation markers on VMImportSourceSpec, so reading the
// generated file is what catches a marker that failed to generate.
const sourceCRDPath = "../../packages/system/migration-controller/definitions/forklift.cozystack.io_vmimportsources.yaml"

type sourceAdmission struct {
	cel        *schemacel.Validator
	structural *schema.Structural
	schema     apiservervalidation.SchemaValidator
}

func loadSourceCRD(t *testing.T) *apiextensionsv1.CustomResourceDefinition {
	t.Helper()
	raw, err := os.ReadFile(sourceCRDPath)
	if err != nil {
		t.Fatalf("read CRD: %v", err)
	}
	crd := &apiextensionsv1.CustomResourceDefinition{}
	if err := yaml.Unmarshal(raw, crd); err != nil {
		t.Fatalf("unmarshal CRD: %v", err)
	}
	return crd
}

func sourceSpecAdmission(t *testing.T) *sourceAdmission {
	t.Helper()
	crd := loadSourceCRD(t)
	var spec *apiextensionsv1.JSONSchemaProps
	for i := range crd.Spec.Versions {
		v := &crd.Spec.Versions[i]
		if v.Name != "v1alpha1" || v.Schema == nil || v.Schema.OpenAPIV3Schema == nil {
			continue
		}
		if p, ok := v.Schema.OpenAPIV3Schema.Properties["spec"]; ok {
			spec = &p
		}
	}
	if spec == nil {
		t.Fatal("v1alpha1 spec schema not found in the VMImportSource CRD")
	}
	if len(spec.XValidations) == 0 {
		t.Fatal("spec carries no x-kubernetes-validations; the XValidation markers did not generate")
	}

	var internal apiextensions.JSONSchemaProps
	if err := apiextensionsv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(spec, &internal, nil); err != nil {
		t.Fatalf("convert schema: %v", err)
	}
	structural, err := schema.NewStructural(&internal)
	if err != nil {
		t.Fatalf("structural schema: %v", err)
	}
	validator, _, err := apiservervalidation.NewSchemaValidator(&internal)
	if err != nil {
		t.Fatalf("schema validator: %v", err)
	}
	return &sourceAdmission{
		cel:        schemacel.NewValidator(structural, true, celconfig.PerCallLimit),
		structural: structural,
		schema:     validator,
	}
}

// rejects reports whether admission refuses spec, given the stored oldSpec on
// an update or nil on a create.
func (a *sourceAdmission) rejects(t *testing.T, spec, oldSpec map[string]any) bool {
	t.Helper()
	if errs := apiservervalidation.ValidateCustomResource(field.NewPath("spec"), spec, a.schema); len(errs) > 0 {
		return true
	}
	var old any
	if oldSpec != nil {
		old = oldSpec
	}
	errs, _ := a.cel.Validate(context.TODO(), field.NewPath("spec"), a.structural, spec, old, celconfig.RuntimeCELCostBudget)
	return len(errs) > 0
}

func sourceSpec(endpoint string, withHosts bool) map[string]any {
	spec := map[string]any{
		"type": "vsphere",
		"url":  "https://esxi01.example.com/sdk",
		"credentials": map[string]any{
			"username":           "root",
			"password":           "x",
			"insecureSkipVerify": true,
		},
	}
	if endpoint != "" {
		spec["endpoint"] = endpoint
	}
	if withHosts {
		spec["hosts"] = []any{map[string]any{
			"id":      "host-10",
			"address": "192.0.2.29",
			"credentials": map[string]any{
				"username":           "root",
				"password":           "x",
				"insecureSkipVerify": true,
			},
		}}
	}
	return spec
}

func TestSourceAdmissionOnCreate(t *testing.T) {
	a := sourceSpecAdmission(t)
	tests := []struct {
		name       string
		spec       map[string]any
		wantReject bool
	}{
		{name: "no endpoint, as every existing source", spec: sourceSpec("", false)},
		{name: "no endpoint with host overrides", spec: sourceSpec("", true)},
		{name: "vcenter with host overrides", spec: sourceSpec("vcenter", true)},
		{name: "esxi", spec: sourceSpec("esxi", false)},
		{name: "esxi with host overrides", spec: sourceSpec("esxi", true), wantReject: true},
		{name: "unknown endpoint", spec: sourceSpec("hyperv", false), wantReject: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := a.rejects(t, tc.spec, nil); got != tc.wantReject {
				t.Errorf("rejected = %v, want %v", got, tc.wantReject)
			}
		})
	}
}

// A vCenter and a standalone host name the same machines differently, so a
// task already pointing at a source must not see its ids change meaning.
// Unset and vcenter are the same endpoint and moving between them is allowed.
func TestSourceEndpointIsImmutable(t *testing.T) {
	a := sourceSpecAdmission(t)
	tests := []struct {
		name       string
		old, new   string
		wantReject bool
	}{
		{name: "unset to vcenter", old: "", new: "vcenter"},
		{name: "vcenter to unset", old: "vcenter", new: ""},
		{name: "esxi stays esxi", old: "esxi", new: "esxi"},
		{name: "unset to esxi", old: "", new: "esxi", wantReject: true},
		{name: "vcenter to esxi", old: "vcenter", new: "esxi", wantReject: true},
		{name: "esxi to unset", old: "esxi", new: "", wantReject: true},
		{name: "esxi to vcenter", old: "esxi", new: "vcenter", wantReject: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := a.rejects(t, sourceSpec(tc.new, false), sourceSpec(tc.old, false))
			if got != tc.wantReject {
				t.Errorf("rejected = %v, want %v", got, tc.wantReject)
			}
		})
	}
}

// The CRD itself must pass the apiserver's install-time checks, including the
// CEL cost estimate, or the chart cannot install it at all.
func TestSourceCRDPassesInstallTimeValidation(t *testing.T) {
	crd := loadSourceCRD(t)
	crd.Status.StoredVersions = []string{"v1alpha1"}
	var internal apiextensions.CustomResourceDefinition
	if err := apiextensionsv1.Convert_v1_CustomResourceDefinition_To_apiextensions_CustomResourceDefinition(crd, &internal, nil); err != nil {
		t.Fatalf("convert CRD: %v", err)
	}
	for _, e := range apiextvalidation.ValidateCustomResourceDefinition(context.TODO(), &internal) {
		t.Errorf("apiserver would reject this CRD: %v", e)
	}
}
