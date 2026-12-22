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
	"encoding/json"
	"fmt"

	internalapiext "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	structuralschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	apiextvalidation "k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	"k8s.io/apimachinery/pkg/runtime"
	kubejson "k8s.io/apimachinery/pkg/util/json"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/klog/v2"

	"github.com/cozystack/cozystack/internal/controller/tenantclaim"
	"github.com/cozystack/cozystack/pkg/apis/apps/defaulting"
	appsv1alpha1 "github.com/cozystack/cozystack/pkg/apis/apps/v1alpha1"
)

// tenantModuleSchema is what a Tenant write needs of a module application:
// its spec schema, to default and validate spec.modules.<key> the way a
// write to the application itself was.
type tenantModuleSchema struct {
	module    tenantclaim.Module
	defaults  *structuralschema.Structural
	validator apiextvalidation.SchemaCreateValidator
}

// SetTenantModules gives the Tenant storage the schemas of the module
// applications it carries settings for, keyed by application kind. The
// module releases are rendered from those settings verbatim, so they are
// defaulted and validated here, at the write, as the module's own API did.
func (r *REST) SetTenantModules(schemasByKind map[string]string) {
	r.moduleSchemas = map[string]tenantModuleSchema{}
	for _, m := range tenantclaim.Modules {
		raw, ok := schemasByKind[m.Kind]
		if !ok {
			continue
		}
		defaults, err := defaulting.BuildSchema(raw)
		if err != nil {
			klog.Errorf("Tenant module %s: build schema: %v", m.Key, err)
			continue
		}
		validator, err := buildModuleValidator(raw)
		if err != nil {
			klog.Errorf("Tenant module %s: build validator: %v", m.Key, err)
			continue
		}
		r.moduleSchemas[m.Key] = tenantModuleSchema{module: m, defaults: defaults, validator: validator}
	}
}

func buildModuleValidator(raw string) (apiextvalidation.SchemaCreateValidator, error) {
	var external apiextv1.JSONSchemaProps
	if err := json.Unmarshal([]byte(raw), &external); err != nil {
		return nil, err
	}
	var internal internalapiext.JSONSchemaProps
	if err := apiextv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(&external, &internal, nil); err != nil {
		return nil, err
	}
	validator, _, err := apiextvalidation.NewSchemaValidator(&internal)
	return validator, err
}

// defaultTenantModules defaults every spec.modules.<key> a schema is known
// for and validates it, rewriting app.Spec with the defaults filled in.
func (r *REST) defaultTenantModules(app *appsv1alpha1.Application) (field.ErrorList, error) {
	if len(r.moduleSchemas) == 0 || app.Spec == nil || len(app.Spec.Raw) == 0 {
		return nil, nil
	}
	var spec map[string]any
	if err := json.Unmarshal(app.Spec.Raw, &spec); err != nil {
		return nil, err
	}
	modules, ok := spec["modules"].(map[string]any)
	if !ok {
		return nil, nil
	}
	var errs field.ErrorList
	for key, value := range modules {
		path := field.NewPath("spec", "modules", key)
		s, known := r.moduleSchemas[key]
		if !known {
			continue
		}
		settings, isObject := value.(map[string]any)
		if !isObject {
			errs = append(errs, field.Invalid(path, value, "must be an object"))
			continue
		}
		if err := defaulting.Apply(&settings, s.defaults); err != nil {
			return nil, fmt.Errorf("default %s: %w", path, err)
		}
		check := runtime.DeepCopyJSONValue(settings).(map[string]any)
		if err := kubejson.ConvertMapNumbers(check, 0); err != nil {
			errs = append(errs, field.Invalid(path, value, err.Error()))
			continue
		}
		schemaErrs := apiextvalidation.ValidateCustomResource(path, check, s.validator)
		errs = append(errs, schemaErrs...)
		if len(schemaErrs) == 0 {
			// What the controller would refuse to render is refused here,
			// where the writer sees it.
			if _, err := s.module.DeriveValues(settings); err != nil {
				errs = append(errs, field.Invalid(path, "", err.Error()))
			}
		}
		modules[key] = settings
	}
	if len(errs) > 0 {
		return errs, nil
	}
	raw, err := json.Marshal(spec)
	if err != nil {
		return nil, err
	}
	app.Spec = &apiextv1.JSON{Raw: raw}
	return nil, nil
}
