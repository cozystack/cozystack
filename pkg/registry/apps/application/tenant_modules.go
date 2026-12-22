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
	"fmt"

	internalapiext "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	structuralschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	apiextvalidation "k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	kubejson "k8s.io/apimachinery/pkg/util/json"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/apiserver/pkg/warning"
	"k8s.io/klog/v2"

	"github.com/cozystack/cozystack/internal/controller/tenantclaim"
	"github.com/cozystack/cozystack/pkg/apis/apps/defaulting"
	appsv1alpha1 "github.com/cozystack/cozystack/pkg/apis/apps/v1alpha1"
)

// tenantModuleSchema is what a Tenant write needs of a module application:
// its spec schema, to default and validate spec.modules.<key> the way a
// write to the application itself was.
type tenantModuleSchema struct {
	defaults  *structuralschema.Structural
	validator apiextvalidation.SchemaCreateValidator
	// plural keys the module's entry in applicationDefaults. The entry is
	// checked with installationDefaults and merged along schema.
	plural               string
	installationDefaults apiextvalidation.SchemaCreateValidator
	installationErr      error
	schema               *apiextv1.JSONSchemaProps
}

// TenantModuleSource is what the Tenant storage needs of a module
// application: the schema of its spec and its plural.
type TenantModuleSource struct {
	Plural        string
	OpenAPISchema string
}

// SetTenantModules gives the Tenant storage the module applications it
// carries settings for, keyed by application kind. The
// module releases are rendered from those settings verbatim, so they are
// defaulted and validated here, at the write, as the module's own API did.
func (r *REST) SetTenantModules(modulesByKind map[string]TenantModuleSource) {
	r.moduleSchemas = map[string]tenantModuleSchema{}
	for _, m := range tenantclaim.Modules {
		source, ok := modulesByKind[m.Kind]
		if !ok {
			continue
		}
		raw := source.OpenAPISchema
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
		installationDefaults, installationErr := buildInstallationDefaultsValidator(raw)
		r.moduleSchemas[m.Key] = tenantModuleSchema{
			defaults: defaults, validator: validator,
			plural: source.Plural, installationDefaults: installationDefaults, installationErr: installationErr,
			schema: parseDefaultsSchema(raw),
		}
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

// applyModuleInstallationDefaults gives every module this write turns on
// the platform's applicationDefaults entry of its kind, as creating the
// module application gave it: what spec.modules.<key> sets wins, and the
// result is stored with the Tenant, so a later change of applicationDefaults
// leaves the module alone. A module is turned on when it is enabled now and
// was not in old, the stored values (nil on create). It runs before the
// schema defaults are filled in, which would otherwise hide what the user
// left unset. An entry the module's schema refuses is skipped with a
// warning, as it is for an application.
func (r *REST) applyModuleInstallationDefaults(ctx context.Context, app *appsv1alpha1.Application, old []byte) error {
	if app.Spec == nil || len(app.Spec.Raw) == 0 || len(r.moduleSchemas) == 0 {
		return nil
	}
	var spec, before map[string]any
	if err := json.Unmarshal(app.Spec.Raw, &spec); err != nil {
		return apierrors.NewBadRequest(fmt.Sprintf("decode tenant spec: %v", err))
	}
	if len(old) > 0 {
		if err := json.Unmarshal(old, &before); err != nil {
			return err
		}
	}
	var turnedOn []tenantclaim.Module
	for _, m := range tenantclaim.Modules {
		if s, known := r.moduleSchemas[m.Key]; known && s.plural != "" && tenantclaim.ModuleEnabled(spec, m) && (before == nil || !tenantclaim.ModuleEnabled(before, m)) {
			turnedOn = append(turnedOn, m)
		}
	}
	if len(turnedOn) == 0 {
		return nil
	}
	defaults, err := r.readInstallationDefaults(ctx)
	if err != nil {
		klog.Warningf("Skipping installation defaults for tenant modules: %v", err)
		warning.AddWarning(ctx, "", "Installation defaults could not be applied to tenant modules; continuing without them")
		return nil
	}
	changed := false
	for _, m := range turnedOn {
		s := r.moduleSchemas[m.Key]
		values, configured := defaults[s.plural]
		if !configured {
			continue
		}
		path := field.NewPath("applicationDefaults").Key(s.plural)
		if err := checkInstallationDefaults(path, values, s.installationDefaults, s.installationErr); err != nil {
			klog.Warningf("Skipping installation defaults for tenant module %s: %v", m.Key, err)
			warning.AddWarning(ctx, "", fmt.Sprintf("Installation defaults could not be applied to module %s; continuing without them", m.Key))
			continue
		}
		modules, _ := spec["modules"].(map[string]any)
		if modules == nil {
			modules = map[string]any{}
			spec["modules"] = modules
		}
		settings, isObject := modules[m.Key].(map[string]any)
		if modules[m.Key] != nil && !isObject {
			continue // refused as not an object by defaultTenantModules
		}
		if settings == nil {
			settings = map[string]any{}
		}
		fillInstallationDefaults(settings, values, s.schema)
		modules[m.Key] = settings
		changed = true
	}
	if !changed {
		return nil
	}
	raw, err := json.Marshal(spec)
	if err != nil {
		return err
	}
	app.Spec = &apiextv1.JSON{Raw: raw}
	return nil
}

// defaultTenantModules defaults every spec.modules.<key> a schema is known
// for and validates it, rewriting app.Spec with the defaults filled in.
func (r *REST) defaultTenantModules(app *appsv1alpha1.Application) (field.ErrorList, error) {
	if app.Spec == nil || len(app.Spec.Raw) == 0 {
		return nil, nil
	}
	var spec map[string]any
	if err := json.Unmarshal(app.Spec.Raw, &spec); err != nil {
		return nil, err
	}
	// tlsOptions keys land on the gateway release's listeners; the tenant
	// chart refused a bad one at render, which this controller no longer
	// does, so it is refused at the write instead.
	var errs field.ErrorList
	if opts, ok := spec["tlsOptions"].(map[string]any); ok {
		for k := range opts {
			if err := tenantclaim.ValidateTLSOptionKey(k); err != nil {
				errs = append(errs, field.Invalid(field.NewPath("spec", "tlsOptions").Key(k), k, err.Error()))
			}
		}
	}
	modules, ok := spec["modules"].(map[string]any)
	if !ok || len(r.moduleSchemas) == 0 {
		return errs, nil
	}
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
		errs = append(errs, apiextvalidation.ValidateCustomResource(path, check, s.validator)...)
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
