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
	"strings"
	"testing"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/apiserver/pkg/registry/rest"
	"k8s.io/apiserver/pkg/warning"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	internalv1alpha1 "github.com/cozystack/cozystack/api/internalapi/v1alpha1"
	appsv1alpha1 "github.com/cozystack/cozystack/pkg/apis/apps/v1alpha1"
	"github.com/cozystack/cozystack/pkg/apis/apps/validation"
	"github.com/cozystack/cozystack/pkg/config"
	apiextv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
)

func TestValidateNameFormat(t *testing.T) {
	tests := []struct {
		name      string
		kindName  string
		appName   string
		wantError bool
	}{
		// Non-tenant kinds follow DNS-1035 only — hyphens are allowed.
		{"non-tenant accepts hyphen", "MySQL", "my-db", false},
		{"non-tenant accepts double hyphen", "MySQL", "my--db", false},
		{"non-tenant rejects uppercase", "MySQL", "MyDB", true},

		// Tenant kind follows DNS-1035 too: its namespace is allocated, not
		// derived from the name, so dashes are fine.
		{"tenant accepts alphanumeric", validation.TenantKind, "foo", false},
		{"tenant accepts digits", validation.TenantKind, "foo123", false},
		{"tenant accepts single hyphen", validation.TenantKind, "foo-bar", false},
		{"tenant rejects leading hyphen", validation.TenantKind, "-foo", true},
		{"tenant rejects trailing hyphen", validation.TenantKind, "foo-", true},
		{"tenant rejects uppercase", validation.TenantKind, "Foo", true},
		{"tenant rejects underscore", validation.TenantKind, "foo_bar", true},
		{"tenant rejects empty", validation.TenantKind, "", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &REST{kindName: tt.kindName}

			errs := r.validateNameFormat(tt.appName)

			if tt.wantError && len(errs) == 0 {
				t.Errorf("expected error for name %q (kind=%q), got none", tt.appName, tt.kindName)
			}
			if !tt.wantError && len(errs) > 0 {
				t.Errorf("unexpected error for name %q (kind=%q): %v", tt.appName, tt.kindName, errs)
			}
		})
	}
}

// TestUpdate_ForceAllowCreate_StoresTenantClaim pins that an upsert of a
// Tenant (kubectl apply on a missing object) goes through Create and stores
// only a TenantClaim: a dashed name is accepted and no release is rendered by
// the API, cozystack-controller does that once the claim is bound.
func TestUpdate_ForceAllowCreate_StoresTenantClaim(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := helmv2.AddToScheme(scheme); err != nil {
		t.Fatalf("register helmv2 scheme: %v", err)
	}
	if err := internalv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("register internal scheme: %v", err)
	}
	// Register the dynamic Tenant kind so the Application type round-trips
	// through the scheme the same way the real aggregated API server wires
	// it at startup.
	resourceCfg := &config.ResourceConfig{
		Resources: []config.Resource{
			{
				Application: config.ApplicationConfig{Kind: validation.TenantKind},
			},
		},
	}
	if err := appsv1alpha1.RegisterDynamicTypes(scheme, resourceCfg); err != nil {
		t.Fatalf("register dynamic Tenant type: %v", err)
	}

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()

	r := &REST{
		c: fakeClient,
		w: fakeClient,
		gvr: schema.GroupVersionResource{
			Group:    appsv1alpha1.GroupName,
			Version:  "v1alpha1",
			Resource: "tenants",
		},
		gvk: schema.GroupVersionKind{
			Group:   appsv1alpha1.GroupName,
			Version: "v1alpha1",
			Kind:    validation.TenantKind,
		},
		kindName: validation.TenantKind,
		releaseConfig: config.ReleaseConfig{
			Prefix: "tenant-",
		},
	}

	newApp := &appsv1alpha1.Application{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "apps.cozystack.io/v1alpha1",
			Kind:       validation.TenantKind,
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "foo-bar",
			Namespace: "tenant-root",
		},
	}

	ctx := request.WithNamespace(context.Background(), "tenant-root")

	_, _, err := r.Update(
		ctx,
		"foo-bar",
		rest.DefaultUpdatedObjectInfo(newApp),
		nil,  // createValidation
		nil,  // updateValidation
		true, // forceAllowCreate → routes through Create on NotFound
		&metav1.UpdateOptions{},
	)
	if err != nil {
		t.Fatalf("expected Update to create the tenant, got %v", err)
	}
	claim := &internalv1alpha1.TenantClaim{}
	if err := fakeClient.Get(ctx, client.ObjectKey{Namespace: "tenant-root", Name: "foo-bar"}, claim); err != nil {
		t.Fatalf("expected a TenantClaim for the created tenant: %v", err)
	}
	hrs := &helmv2.HelmReleaseList{}
	if err := fakeClient.List(ctx, hrs); err != nil {
		t.Fatal(err)
	}
	if len(hrs.Items) != 0 {
		t.Errorf("the API must not render a release for a tenant, got %d", len(hrs.Items))
	}
}

// TestConvertHelmReleaseToApplication_TenantNamespaceKindGate pins the
// behavior that convertHelmReleaseToApplication fills Status.Namespace only
// when the kind is Tenant. This path is gated on r.kindName matching a
// specific literal — the test uses the validation.TenantKind constant so
// that if the source of truth for the tenant kind string is ever renamed,
// the gate and the constant drift together (or the test fails).
func TestConvertHelmReleaseToApplication_TenantNamespaceKindGate(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := helmv2.AddToScheme(scheme); err != nil {
		t.Fatalf("register helmv2 scheme: %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("register corev1 scheme: %v", err)
	}

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()

	hr := &helmv2.HelmRelease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "tenant-foo",
			Namespace: "tenant-root",
		},
	}

	t.Run("tenant kind fills Status.Namespace", func(t *testing.T) {
		r := &REST{
			c:        fakeClient,
			kindName: validation.TenantKind,
			releaseConfig: config.ReleaseConfig{
				Prefix: "tenant-",
			},
		}

		app, err := r.convertHelmReleaseToApplication(context.Background(), hr, nil)
		if err != nil {
			t.Fatalf("convertHelmReleaseToApplication: %v", err)
		}
		if app.Status.Namespace == "" {
			t.Errorf("expected Status.Namespace to be populated for tenant kind, got empty")
		}
	})

	t.Run("non-tenant kind leaves Status.Namespace empty", func(t *testing.T) {
		r := &REST{
			c:        fakeClient,
			kindName: "MySQL",
			releaseConfig: config.ReleaseConfig{
				Prefix: "mysql-",
			},
		}

		app, err := r.convertHelmReleaseToApplication(context.Background(), hr, nil)
		if err != nil {
			t.Fatalf("convertHelmReleaseToApplication: %v", err)
		}
		if app.Status.Namespace != "" {
			t.Errorf("expected Status.Namespace to be empty for non-tenant kind, got %q", app.Status.Namespace)
		}
	})
}

func TestValidateNameLength(t *testing.T) {
	declaredCap := func(maxLen int64, description string) *validation.NameSchema {
		return &validation.NameSchema{MaxLength: &maxLen, Description: description}
	}

	tests := []struct {
		name       string
		kindName   string
		prefix     string
		nameSchema *validation.NameSchema
		appName    string
		wantError  bool
	}{
		{
			name:      "short name passes",
			kindName:  "MySQL",
			prefix:    "mysql-",
			appName:   "mydb",
			wantError: false,
		},
		{
			name:      "at helm boundary passes",
			kindName:  "MySQL",
			prefix:    "mysql-",
			appName:   strings.Repeat("a", 53-len("mysql-")), // exactly 47 chars
			wantError: false,
		},
		{
			name:      "exceeding helm limit fails",
			kindName:  "MySQL",
			prefix:    "mysql-",
			appName:   strings.Repeat("a", 53-len("mysql-")+1), // 48 chars
			wantError: true,
		},
		{
			name:      "tenant within helm limit passes",
			kindName:  "Tenant",
			prefix:    "tenant-",
			appName:   strings.Repeat("a", 53-len("tenant-")), // 46 chars
			wantError: false,
		},
		{
			name:      "tenant exceeding helm limit fails",
			kindName:  "Tenant",
			prefix:    "tenant-",
			appName:   strings.Repeat("a", 53-len("tenant-")+1), // 47 chars
			wantError: true,
		},
		// An application may declare a cap stricter than its own Helm prefix
		// budget allows. The declaration wins, whatever the kind is.
		{
			name:       "declared cap leaves short names alone",
			kindName:   "Kubernetes",
			prefix:     "kubernetes-",
			nameSchema: declaredCap(32, "worker pools need the room"),
			appName:    "prod",
			wantError:  false,
		},
		{
			name:       "at declared cap passes",
			kindName:   "Kubernetes",
			prefix:     "kubernetes-",
			nameSchema: declaredCap(32, "worker pools need the room"),
			appName:    strings.Repeat("a", 32),
			wantError:  false,
		},
		{
			name:       "exceeding declared cap fails even though it fits the prefix budget",
			kindName:   "Kubernetes",
			prefix:     "kubernetes-",
			nameSchema: declaredCap(32, "worker pools need the room"),
			appName:    strings.Repeat("a", 33), // still <= 42, the prefix budget
			wantError:  true,
		},
		{
			name:       "declaration looser than the Helm budget does not widen it",
			kindName:   "MySQL",
			prefix:     "mysql-",
			nameSchema: declaredCap(60, "a chart cannot buy itself more room"),
			appName:    strings.Repeat("a", 53-len("mysql-")+1), // 48 chars
			wantError:  true,
		},
		{
			name:      "prefix consuming all helm capacity returns config error",
			kindName:  "MySQL",
			prefix:    strings.Repeat("x", 53), // prefix == maxHelmReleaseName → helmMax = 0
			appName:   "a",
			wantError: true,
		},
		{
			name:      "prefix exceeding helm capacity returns config error",
			kindName:  "MySQL",
			prefix:    strings.Repeat("x", 60), // prefix > maxHelmReleaseName → helmMax < 0
			appName:   "a",
			wantError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &REST{
				kindName: tt.kindName,
				releaseConfig: config.ReleaseConfig{
					Prefix: tt.prefix,
				},
				nameSchema: tt.nameSchema,
			}

			errs := r.validateNameLength(tt.appName)

			if tt.wantError && len(errs) == 0 {
				t.Errorf("expected error for name %q (len=%d), got none", tt.appName, len(tt.appName))
			}
			if !tt.wantError && len(errs) > 0 {
				t.Errorf("unexpected error for name %q (len=%d): %v", tt.appName, len(tt.appName), errs)
			}
		})
	}
}

// fakeWarningRecorder captures client-facing admission warnings for assertions.
type fakeWarningRecorder struct{ warnings []string }

func (f *fakeWarningRecorder) AddWarning(_, text string) { f.warnings = append(f.warnings, text) }

// TestWarnRemovedKubernetesFields covers the Phase 2 inert-field warning: a
// Kubernetes CR that still carries nodeGroups / nodeHealthCheck /
// maxNodeProvisionTime is accepted (the migration leaves them in place) but the
// operator is warned that they no longer take effect. Other kinds never warn.
func TestWarnRemovedKubernetesFields(t *testing.T) {
	tests := []struct {
		name     string
		kindName string
		specJSON string
		wantKeys []string
	}{
		{
			name:     "kubernetes with nodeGroups warns once",
			kindName: "Kubernetes",
			specJSON: `{"version":"v1.35","nodeGroups":{"md0":{"minReplicas":1}}}`,
			wantKeys: []string{"nodeGroups"},
		},
		{
			name:     "kubernetes with all three removed fields warns for each",
			kindName: "Kubernetes",
			specJSON: `{"nodeGroups":{},"nodeHealthCheck":{"maxUnhealthy":"50%"},"maxNodeProvisionTime":"10m"}`,
			wantKeys: []string{"nodeGroups", "nodeHealthCheck", "maxNodeProvisionTime"},
		},
		{
			name:     "kubernetes with a stored talos block warns",
			kindName: "Kubernetes",
			specJSON: `{"version":"v1.35","talos":{"version":"v1.13.6"}}`,
			wantKeys: []string{"talos"},
		},
		{
			name:     "kubernetes without removed fields does not warn",
			kindName: "Kubernetes",
			specJSON: `{"version":"v1.35","host":"example.com"}`,
			wantKeys: nil,
		},
		{
			name:     "non-kubernetes kind never warns even with nodeGroups",
			kindName: "MySQL",
			specJSON: `{"nodeGroups":{"md0":{}}}`,
			wantKeys: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := &fakeWarningRecorder{}
			ctx := warning.WithWarningRecorder(context.Background(), rec)
			r := &REST{kindName: tt.kindName}
			app := &appsv1alpha1.Application{Spec: &apiextv1.JSON{Raw: []byte(tt.specJSON)}}

			r.warnRemovedKubernetesFields(ctx, app)

			if len(rec.warnings) != len(tt.wantKeys) {
				t.Fatalf("expected %d warnings, got %d: %v", len(tt.wantKeys), len(rec.warnings), rec.warnings)
			}
			for _, key := range tt.wantKeys {
				found := false
				for _, w := range rec.warnings {
					if strings.Contains(w, "spec."+key+" is ignored") {
						found = true
						break
					}
				}
				if !found {
					t.Errorf("expected a warning mentioning spec.%s, got %v", key, rec.warnings)
				}
			}
		})
	}
}
