// SPDX-License-Identifier: Apache-2.0

package keycontroller

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/google/cel-go/cel"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/yaml"

	"github.com/cozystack/cozystack/pkg/encryptionkey"
)

const (
	chart             = "../../packages/system/cozystack-encryption"
	controllerUser    = "system:serviceaccount:cozy-system:cozystack-key-controller"
	namespaceDeleter  = "system:serviceaccount:kube-system:namespace-controller"
	externalSecretsSA = "system:serviceaccount:cozy-external-secrets:external-secrets"
)

// policies are the admission policies the cozystack-encryption package ships
// for the key controller, with their bindings.
type policies struct {
	policies map[string]*admissionregistrationv1.ValidatingAdmissionPolicy
	bindings []*admissionregistrationv1.ValidatingAdmissionPolicyBinding
}

func renderPolicies(t *testing.T) policies {
	t.Helper()
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm is required to render the cozystack-encryption package's admission policies")
	}
	out, err := exec.Command("helm", "template", "cozystack-encryption", chart,
		"--namespace", "cozy-system",
		"--set", "drivers={blockstor-csi}",
		"--api-versions", "admissionregistration.k8s.io/v1/ValidatingAdmissionPolicy",
		"--show-only", "templates/admission-policies.yaml").CombinedOutput()
	if err != nil {
		t.Fatalf("helm template: %v\n%s", err, out)
	}
	p := policies{policies: map[string]*admissionregistrationv1.ValidatingAdmissionPolicy{}}
	for _, doc := range strings.Split(string(out), "\n---") {
		var tm metav1.TypeMeta
		if err := yaml.Unmarshal([]byte(doc), &tm); err != nil {
			t.Fatal(err)
		}
		switch tm.Kind {
		case "ValidatingAdmissionPolicy":
			vap := &admissionregistrationv1.ValidatingAdmissionPolicy{}
			if err := yaml.UnmarshalStrict([]byte(doc), vap); err != nil {
				t.Fatal(err)
			}
			p.policies[vap.Name] = vap
		case "ValidatingAdmissionPolicyBinding":
			b := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}
			if err := yaml.UnmarshalStrict([]byte(doc), b); err != nil {
				t.Fatal(err)
			}
			p.bindings = append(p.bindings, b)
		}
	}
	if len(p.policies) != 4 || len(p.bindings) != 4 {
		t.Fatalf("%d policies and %d bindings, want 4 and 4", len(p.policies), len(p.bindings))
	}
	return p
}

// request is one Secret write as the API server admits it.
type request struct {
	user      string
	operation string
	namespace string
	name      string
	labels    map[string]string // of the object, or of the old object on DELETE
	oldLabels map[string]string // of the old object on UPDATE
}

func secretObject(r request, l map[string]string) map[string]any {
	ls := map[string]any{}
	for k, v := range l {
		ls[k] = v
	}
	return map[string]any{"metadata": map[string]any{"name": r.name, "namespace": r.namespace, "labels": ls}}
}

// admit evaluates the policies the way the API server does for a request in
// a namespace whose volume-encryption ConfigMap holds data, or that has
// none when data is nil. Like the API server, it looks the parameter up
// before it evaluates matchConditions, so a parameterNotFoundAction of Deny
// refuses a request whatever the conditions say.
func (p policies) admit(t *testing.T, r request, data map[string]string) (bool, string) {
	t.Helper()
	var object, oldObject any
	objLabels, oldLabels := r.labels, r.oldLabels
	switch r.operation {
	case "CREATE":
		object = secretObject(r, r.labels)
		oldLabels = nil
	case "UPDATE":
		object = secretObject(r, r.labels)
		oldObject = secretObject(r, r.oldLabels)
	case "DELETE":
		oldObject = secretObject(r, r.labels)
		oldLabels, objLabels = r.labels, nil
	}
	req := map[string]any{
		"operation": r.operation,
		"namespace": r.namespace,
		"name":      r.name,
		"userInfo":  map[string]any{"username": r.user},
	}
	for _, b := range p.bindings {
		vap := p.policies[b.Spec.PolicyName]
		if vap == nil {
			t.Fatalf("binding %s names no policy", b.Name)
		}
		if !matches(t, vap.Spec.MatchConstraints, r.operation, objLabels, oldLabels) {
			continue
		}
		var params any
		if vap.Spec.ParamKind != nil {
			if b.Spec.ParamRef == nil || b.Spec.ParamRef.Name != encryptionkey.ConfigMapName || b.Spec.ParamRef.Namespace != "" {
				t.Fatalf("binding %s must take the request namespace's %s", b.Name, encryptionkey.ConfigMapName)
			}
			if data == nil {
				if *b.Spec.ParamRef.ParameterNotFoundAction == admissionregistrationv1.DenyAction {
					return false, vap.Name + ": no parameter"
				}
				continue
			}
			d := map[string]any{}
			for k, v := range data {
				d[k] = v
			}
			params = map[string]any{"data": d}
		}
		vars := map[string]any{"request": req, "object": object, "oldObject": oldObject, "params": params,
			"namespaceObject": map[string]any{"metadata": map[string]any{"name": r.namespace}}}
		matched := true
		for _, mc := range vap.Spec.MatchConditions {
			if !eval(t, mc.Expression, vars) {
				matched = false
				break
			}
		}
		if !matched {
			continue
		}
		for _, v := range vap.Spec.Validations {
			if !eval(t, v.Expression, vars) {
				return false, vap.Name + ": " + v.Message
			}
		}
	}
	return true, ""
}

func matches(t *testing.T, mc *admissionregistrationv1.MatchResources, op string, objLabels, oldLabels map[string]string) bool {
	t.Helper()
	if mc.NamespaceSelector != nil && len(mc.NamespaceSelector.MatchLabels)+len(mc.NamespaceSelector.MatchExpressions) > 0 {
		t.Fatal("a key policy must apply in every namespace")
	}
	if mc.ObjectSelector != nil {
		sel, err := metav1.LabelSelectorAsSelector(mc.ObjectSelector)
		if err != nil {
			t.Fatal(err)
		}
		// The API server matches the object selector against the new
		// object and the old one, and a match on either is a match.
		if !sel.Matches(labels.Set(objLabels)) && !sel.Matches(labels.Set(oldLabels)) {
			return false
		}
	}
	for _, rule := range mc.ResourceRules {
		for _, o := range rule.Operations {
			if string(o) == op && len(rule.Resources) == 1 && rule.Resources[0] == "secrets" {
				return true
			}
		}
	}
	return false
}

func eval(t *testing.T, expr string, vars map[string]any) bool {
	t.Helper()
	env, err := cel.NewEnv(
		cel.Variable("request", cel.DynType),
		cel.Variable("object", cel.DynType),
		cel.Variable("oldObject", cel.DynType),
		cel.Variable("params", cel.DynType),
		cel.Variable("namespaceObject", cel.DynType),
	)
	if err != nil {
		t.Fatal(err)
	}
	ast, iss := env.Compile(expr)
	if iss.Err() != nil {
		t.Fatalf("%s: %v", expr, iss.Err())
	}
	prg, err := env.Program(ast)
	if err != nil {
		t.Fatal(err)
	}
	out, _, err := prg.Eval(vars)
	if err != nil {
		t.Fatalf("%s: %v", expr, err)
	}
	b, ok := out.Value().(bool)
	if !ok {
		t.Fatalf("%s is %T, not a bool", expr, out.Value())
	}
	return b
}

// The cases of the proposal's testing section.
func TestTheAdmissionPolicies(t *testing.T) {
	p := renderPolicies(t)
	platform := map[string]string{"mode": "platform", "state": "Active", "keyGeneration": "1"}
	external := map[string]string{"mode": "external", "state": "Active", "keyGeneration": "1"}
	managed := encryptionkey.Labels()
	key := encryptionkey.SecretName
	aside := encryptionkey.DisabledSecretName
	for _, tc := range []struct {
		name string
		req  request
		data map[string]string
		want bool
	}{
		{"the controller creates a key", request{user: controllerUser, operation: "CREATE", name: key, labels: managed}, platform, true},
		{"the controller moves a key aside", request{user: controllerUser, operation: "CREATE", name: aside, labels: managed}, platform, true},
		{"the controller deletes a key", request{user: controllerUser, operation: "DELETE", name: aside, labels: managed}, platform, true},
		{"the controller creates another Secret", request{user: controllerUser, operation: "CREATE", name: "kubeconfig"}, platform, false},
		{"the controller deletes another Secret", request{user: controllerUser, operation: "DELETE", name: "kubeconfig"}, platform, false},
		{"the controller creates a key in the external mode", request{user: controllerUser, operation: "CREATE", name: key, labels: managed}, external, false},
		{"the controller creates a key outside tenant namespaces", request{user: controllerUser, operation: "CREATE", namespace: "kube-system", name: key, labels: managed}, nil, false},
		{"anyone writes a Secret where no ConfigMap is", request{user: "system:serviceaccount:kube-system:token-cleaner", operation: "UPDATE", namespace: "kube-system", name: "bootstrap-token-abcdef"}, nil, true},
		{"the controller updates its own key", request{user: controllerUser, operation: "UPDATE", name: key, labels: managed, oldLabels: managed}, platform, false},
		{"someone else creates a platform key", request{user: externalSecretsSA, operation: "CREATE", name: key}, platform, false},
		{"someone else updates a platform key", request{user: externalSecretsSA, operation: "UPDATE", name: key, labels: managed, oldLabels: managed}, platform, false},
		{"someone else deletes a platform key", request{user: "admin", operation: "DELETE", name: aside, labels: managed}, platform, false},
		{"someone else deletes an unlabelled key name", request{user: "admin", operation: "DELETE", name: key}, platform, false},
		{"someone else creates a key in the external mode", request{user: externalSecretsSA, operation: "CREATE", name: key}, external, true},
		{"someone else updates an external key", request{user: externalSecretsSA, operation: "UPDATE", name: key}, external, true},
		{"someone else writes a key without the ConfigMap", request{user: externalSecretsSA, operation: "CREATE", name: key}, nil, true},
		{"someone else writes another Secret", request{user: externalSecretsSA, operation: "CREATE", name: "db-password"}, platform, true},
		{"a managed key is adopted after the mode flip", request{user: externalSecretsSA, operation: "UPDATE", name: key, labels: map[string]string{}, oldLabels: managed}, external, false},
		{"a managed key is deleted after the mode flip", request{user: "admin", operation: "DELETE", name: aside, labels: managed}, external, false},
		{"a managed label is put on another Secret", request{user: "admin", operation: "CREATE", name: "fake", labels: managed}, nil, false},
		{"the namespace controller deletes a platform key", request{user: namespaceDeleter, operation: "DELETE", name: key, labels: managed}, platform, true},
		{"the namespace controller deletes a key after the mode flip", request{user: namespaceDeleter, operation: "DELETE", name: aside, labels: managed}, external, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.req.namespace == "" {
				tc.req.namespace = "tenant-acme"
			}
			got, why := p.admit(t, tc.req, tc.data)
			if got != tc.want {
				t.Fatalf("admitted %v (%s), want %v", got, why, tc.want)
			}
		})
	}
}
