// SPDX-License-Identifier: Apache-2.0

// Package policytest loads the admission policies of the gpu-host-layer chart
// into an envtest apiserver, for the tests that check them.
package policytest

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/yaml"
)

var templateComment = regexp.MustCompile(`(?s)\{\{-? */\*.*?\*/ *-?\}\}`)

// Install renders a policy template of the chart for namespace and creates
// its policy and binding. The templates use no Helm function besides the
// release namespace, so a substitution is enough.
func Install(t *testing.T, admin kubernetes.Interface, path, namespace string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := templateComment.ReplaceAllString(string(raw), "")
	text = strings.ReplaceAll(text, "{{ .Release.Namespace }}", namespace)
	if strings.Contains(text, "{{") {
		t.Fatalf("the policy template uses Helm beyond the release namespace:\n%s", text)
	}
	policy := &admissionv1.ValidatingAdmissionPolicy{}
	binding := &admissionv1.ValidatingAdmissionPolicyBinding{}
	decoder := utilyaml.NewDocumentDecoder(io.NopCloser(bytes.NewReader([]byte(text))))
	for _, into := range []any{policy, binding} {
		buf := make([]byte, len(text))
		n, err := decoder.Read(buf)
		if err != nil && !errors.Is(err, io.EOF) {
			t.Fatal(err)
		}
		if err := yaml.Unmarshal(buf[:n], into); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	if _, err := admin.AdmissionregistrationV1().ValidatingAdmissionPolicies().Create(ctx, policy, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Create(ctx, binding, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
}

// Refused reports whether an admission policy refused a request, as opposed
// to RBAC or field validation, which also answer Forbidden or Invalid.
func Refused(err error) bool {
	return (apierrors.IsForbidden(err) || apierrors.IsInvalid(err)) &&
		strings.Contains(err.Error(), "ValidatingAdmissionPolicy")
}

// WaitEnforced calls attempt, which makes a request the policy must refuse,
// until it is refused: the apiserver loads a new policy asynchronously, and
// until then a refused request still succeeds.
func WaitEnforced(t *testing.T, attempt func(i int) error) {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for i := 0; ; i++ {
		err := attempt(i)
		if Refused(err) {
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		if time.Now().After(deadline) {
			t.Fatal("the admission policy was never enforced")
		}
		time.Sleep(time.Second)
	}
}
