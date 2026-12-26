// SPDX-License-Identifier: Apache-2.0

package keycontroller

import (
	"context"
	"os/exec"
	"strings"
	"testing"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	admissionregistrationv1beta1 "k8s.io/api/admissionregistration/v1beta1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apiserver/pkg/admission"
	plugincel "k8s.io/apiserver/pkg/admission/plugin/cel"
	"k8s.io/apiserver/pkg/admission/plugin/policy/mutating/patch"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"k8s.io/apiserver/pkg/cel/environment"
	"k8s.io/client-go/openapi/openapitest"
	"sigs.k8s.io/yaml"

	"github.com/cozystack/cozystack/pkg/encryptionkey"
)

func renderMutation(t *testing.T, apiVersion string) string {
	t.Helper()
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm is required to render the cozystack-encryption package's mutating admission policy")
	}
	out, err := exec.Command("helm", "template", "cozystack-encryption", chart,
		"--namespace", "cozy-system",
		"--set", "drivers={blockstor-csi}",
		"--api-versions", "admissionregistration.k8s.io/v1/ValidatingAdmissionPolicy",
		"--api-versions", apiVersion+"/MutatingAdmissionPolicy",
		"--show-only", "templates/key-backup-exclusion.yaml").CombinedOutput()
	if err != nil {
		t.Fatalf("helm template: %v\n%s", err, out)
	}
	return string(out)
}

func splitYAML(out string) []string { return strings.Split(out, "\n---") }

// splitDocs is the rendered policy and its binding.
func splitDocs(t *testing.T, out string) (policy, binding []byte) {
	t.Helper()
	for _, doc := range splitYAML(out) {
		var tm metav1.TypeMeta
		if err := yaml.Unmarshal([]byte(doc), &tm); err != nil {
			t.Fatal(err)
		}
		switch tm.Kind {
		case "MutatingAdmissionPolicy":
			policy = []byte(doc)
		case "MutatingAdmissionPolicyBinding":
			binding = []byte(doc)
		}
	}
	if policy == nil || binding == nil {
		t.Fatalf("no policy or binding in\n%s", out)
	}
	return policy, binding
}

// Both versions the chart renders parse strictly as their API types, so a
// field the API server does not know fails here rather than at install.
func TestTheMutatingPolicyParsesAsBothVersions(t *testing.T) {
	p, b := splitDocs(t, renderMutation(t, "admissionregistration.k8s.io/v1beta1"))
	if err := yaml.UnmarshalStrict(p, &admissionregistrationv1beta1.MutatingAdmissionPolicy{}); err != nil {
		t.Fatalf("v1beta1 policy: %v", err)
	}
	if err := yaml.UnmarshalStrict(b, &admissionregistrationv1beta1.MutatingAdmissionPolicyBinding{}); err != nil {
		t.Fatalf("v1beta1 binding: %v", err)
	}
	p, b = splitDocs(t, renderMutation(t, "admissionregistration.k8s.io/v1"))
	if err := yaml.UnmarshalStrict(p, &admissionregistrationv1.MutatingAdmissionPolicy{}); err != nil {
		t.Fatalf("v1 policy: %v", err)
	}
	if err := yaml.UnmarshalStrict(b, &admissionregistrationv1.MutatingAdmissionPolicyBinding{}); err != nil {
		t.Fatalf("v1 binding: %v", err)
	}
}

// The policy's match condition, evaluated with cel-go, and its apply
// configuration, evaluated by the API server's own patcher against the
// Secret's schema: a key Secret gets the label, its other labels stay, a
// Secret without labels gets them, and another Secret is not matched.
func TestTheMutatingPolicyLabelsOnlyKeySecrets(t *testing.T) {
	raw, _ := splitDocs(t, renderMutation(t, "admissionregistration.k8s.io/v1"))
	policy := &admissionregistrationv1.MutatingAdmissionPolicy{}
	if err := yaml.UnmarshalStrict(raw, policy); err != nil {
		t.Fatal(err)
	}
	if len(policy.Spec.Mutations) != 1 || policy.Spec.Mutations[0].ApplyConfiguration == nil {
		t.Fatalf("mutations %+v", policy.Spec.Mutations)
	}

	compiler, err := plugincel.NewCompositedCompiler(environment.MustBaseEnvSet(environment.DefaultCompatibilityVersion()))
	if err != nil {
		t.Fatal(err)
	}
	evaluator := compiler.CompileMutatingEvaluator(
		&patch.ApplyConfigurationCondition{Expression: policy.Spec.Mutations[0].ApplyConfiguration.Expression},
		plugincel.OptionalVariableDeclarations{HasPatchTypes: true}, environment.StoredExpressions)
	patcher := patch.NewApplyConfigurationPatcher(evaluator)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tcManager := patch.NewTypeConverterManager(nil, openapitest.NewEmbeddedFileClient())
	go tcManager.Run(ctx)
	secretGVK := schema.GroupVersionKind{Version: "v1", Kind: "Secret"}
	secretGVR := schema.GroupVersionResource{Version: "v1", Resource: "secrets"}
	if err := wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, 10*time.Second, true, func(context.Context) (bool, error) {
		return tcManager.GetTypeConverter(secretGVK) != nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name   string
		secret string
		labels map[string]string
		want   map[string]string // nil: not matched
	}{
		{"a key without labels", encryptionkey.SecretName, nil,
			map[string]string{encryptionkey.VeleroExcludeLabel: "true"}},
		{"a moved-aside key with other labels", encryptionkey.DisabledSecretName, map[string]string{"team": "a"},
			map[string]string{"team": "a", encryptionkey.VeleroExcludeLabel: "true"}},
		{"a key set to false", encryptionkey.SecretName, map[string]string{encryptionkey.VeleroExcludeLabel: "false"},
			map[string]string{encryptionkey.VeleroExcludeLabel: "true"}},
		{"a key the key controller wrote", encryptionkey.SecretName, encryptionkey.Labels(), encryptionkey.Labels()},
		{"another Secret", "default.encryption-key-copy", nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			secret := &corev1.Secret{
				TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
				ObjectMeta: metav1.ObjectMeta{Name: tc.secret, Namespace: "tenant-acme", Labels: tc.labels},
				Data:       map[string][]byte{"kek-id": []byte("tenant-own-1")},
			}
			object, err := runtime.DefaultUnstructuredConverter.ToUnstructured(secret)
			if err != nil {
				t.Fatal(err)
			}
			matched := true
			for _, mc := range policy.Spec.MatchConditions {
				if !eval(t, mc.Expression, map[string]any{"object": object}) {
					matched = false
				}
			}
			if tc.want == nil {
				if matched {
					t.Fatal("matched a Secret that is not a key")
				}
				return
			}
			if !matched {
				t.Fatal("did not match a key Secret")
			}
			attrs := admission.NewAttributesRecord(secret, nil, secretGVK, secret.Namespace, secret.Name, secretGVR,
				"", admission.Create, &metav1.CreateOptions{}, false, nil)
			patched, err := patcher.Patch(ctx, patch.Request{
				MatchedResource: secretGVR,
				VersionedAttributes: &admission.VersionedAttributes{
					Attributes:         attrs,
					VersionedKind:      secretGVK,
					VersionedObject:    admission.NewLazyObject(secret),
					VersionedOldObject: admission.NewLazyObject(nil),
				},
				ObjectInterfaces:  admission.NewObjectInterfacesFromScheme(scheme),
				OptionalVariables: plugincel.OptionalVariableBindings{},
				TypeConverter:     tcManager.GetTypeConverter(secretGVK),
			}, celconfig.RuntimeCELCostBudget)
			if err != nil {
				t.Fatal(err)
			}
			got, err := runtime.DefaultUnstructuredConverter.ToUnstructured(patched)
			if err != nil {
				t.Fatal(err)
			}
			labels, _ := got["metadata"].(map[string]any)["labels"].(map[string]any)
			if len(labels) != len(tc.want) {
				t.Fatalf("labels %v, want %v", labels, tc.want)
			}
			for k, v := range tc.want {
				if labels[k] != v {
					t.Fatalf("labels %v, want %v", labels, tc.want)
				}
			}
			if d, _ := got["data"].(map[string]any); d["kek-id"] == nil {
				t.Fatal("the mutation dropped the Secret's data")
			}
		})
	}
}
