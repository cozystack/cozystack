package application

import (
	"context"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/endpoints/request"

	cozyv1alpha1 "github.com/cozystack/cozystack/api/v1alpha1"
)

// A gpus entry names a device or a class, never both and never neither, and a
// count goes with a class only.
func TestGPUEntryNamesExactlyOneSelector(t *testing.T) {
	for _, tc := range gpuSelectorCases {
		t.Run(tc.name, func(t *testing.T) {
			writes := 0
			r := gpuProducerREST(t, vmInstanceKind, &writes, tenantHelmRelease(t, "root", rootTenantNamespace, nil), gpuClass("a"))
			app := gpuApplication(rootTenantNamespace, "example", `{"gpus":`+tc.gpus+`}`)
			_, err := r.Create(request.WithNamespace(context.Background(), rootTenantNamespace), app, nil, &metav1.CreateOptions{})
			if tc.denied {
				if !apierrors.IsInvalid(err) || writes != 0 || !strings.Contains(err.Error(), tc.detail) {
					t.Fatalf("err=%v writes=%d, want a refusal saying %q", err, writes, tc.detail)
				}
			} else if err != nil || writes != 1 {
				t.Fatalf("err=%v writes=%d, want the write admitted", err, writes)
			}
		})
	}
}

var gpuSelectorCases = []struct {
	name, gpus, detail string
	denied             bool
}{
	{name: "a class with a count", gpus: `[{"className":"a","count":2}]`},
	{name: "a device name alone", gpus: `[{"name":"nvidia.com/GH100_H100"}]`},
	{name: "a name and a class", gpus: `[{"name":"nvidia.com/GH100_H100","className":"a"}]`, denied: true, detail: `spec.gpus[0]: Invalid value: set exactly one of name and className`},
	{name: "neither a name nor a class", gpus: `[{"count":2}]`, denied: true, detail: `spec.gpus[0]: Invalid value: set exactly one of name and className`},
	{name: "an empty name beside a class", gpus: `[{"name":"","className":"a"}]`},
	{name: "an empty class beside a name", gpus: `[{"name":"nvidia.com/GH100_H100","className":""}]`},
	{name: "a count beside a name", gpus: `[{"name":"nvidia.com/GH100_H100","count":2}]`, denied: true, detail: `spec.gpus[0]: Invalid value: count applies to className entries only; drop count, or repeat the entry once per GPU`},
	{name: "a count beside a name after a valid entry", gpus: `[{"name":"nvidia.com/GH100_H100"},{"name":"nvidia.com/GH100_H100","count":2}]`, denied: true, detail: `spec.gpus[1]: Invalid value: count applies`},
	{name: "a name beside a class entry", gpus: `[{"className":"a"},{"name":"nvidia.com/GH100_H100"}]`, denied: true, detail: `spec.gpus: Invalid value: name entries and className entries cannot be mixed`},
	{name: "a count at the entry total", gpus: `[{"className":"a","count":1024}]`},
	{name: "a count above the entry total", gpus: `[{"className":"a","count":1025}]`, denied: true, detail: `spec.gpus[0]: Invalid value: count must be at least 1, and the className entries hold at most 1024 GPUs together`},
	{name: "counts that together pass the entry total", gpus: `[{"className":"a","count":1000},{"className":"b","count":25}]`, denied: true, detail: `spec.gpus[1]: Invalid value: count must be at least 1, and the className entries hold at most 1024 GPUs together`},
	{name: "a count that wraps an int32", gpus: `[{"className":"a","count":4294967297}]`, denied: true, detail: `spec.gpus[0]: Invalid value: count must be at least 1, and the className entries hold at most 1024 GPUs together`},
	{name: "a count written as a decimal", gpus: `[{"className":"a","count":2.0}]`},
	{name: "a count written with an exponent", gpus: `[{"className":"a","count":1e2}]`},
	{name: "a count beyond int64", gpus: `[{"className":"a","count":18446744073709551617}]`, denied: true, detail: `spec.gpus[0]: Invalid value: count must be at least 1, and the className entries hold at most 1024 GPUs together`},
	{name: "a null entry", gpus: `[null]`, denied: true, detail: `spec.gpus[0]: Invalid value: must be an object`},
	{name: "a className that is not a string beside a name", gpus: `[{"name":"nvidia.com/GH100_H100","className":false}]`, denied: true, detail: `spec.gpus[0]: Invalid value: className must be a string`},
	{name: "a className of 0 beside a name", gpus: `[{"name":"nvidia.com/GH100_H100","className":0}]`, denied: true, detail: `spec.gpus[0]: Invalid value: className must be a string`},
	{name: "a name that is not a string", gpus: `[{"name":1,"className":"a"}]`, denied: true, detail: `spec.gpus[0]: Invalid value: name must be a string`},
	{name: "a count with an exponent beyond the limit", gpus: `[{"className":"a","count":1e-1000000}]`, denied: true, detail: `spec.gpus[0]: Invalid value: count: a number is read with an exponent of at most 400`},
	{name: "a count of zero with an exponent beyond the limit", gpus: `[{"className":"a","count":0e-1000000}]`, denied: true, detail: `a number is read with an exponent of at most 400`},
	{name: "a count that is not a whole number", gpus: `[{"className":"a","count":1.5}]`, denied: true, detail: `spec.gpus[0]: Invalid value: count must be a whole number`},
	{name: "a string count beside a name", gpus: `[{"name":"nvidia.com/GH100_H100","count":"2"}]`, denied: true, detail: `spec.gpus[0]: Invalid value: count applies to className entries only; drop count`},
	{name: "a malformed className after a valid entry", gpus: `[{"className":"a"},{"className":"Bad_Class"}]`, denied: true, detail: `spec.gpus[1]: Invalid value: className: a lowercase RFC 1123 label`},
}

// The order form sends an empty string for an optional dropdown it cleared,
// so an empty className names no class, as gpuDemand reads it.
func TestRawGPUEntriesOnlyReadsAnEmptyClassNameAsUnset(t *testing.T) {
	for raw, want := range rawEntriesOnlyCases {
		if got := rawGPUEntriesOnly([]byte(raw)); got != want {
			t.Errorf("rawGPUEntriesOnly(%s) = %v, want %v", raw, got, want)
		}
	}
}

var rawEntriesOnlyCases = map[string]bool{
	`{"gpus":[{"name":"nvidia.com/GH100_H100","className":""}]}`:             true,
	`{"gpus":[{"name":"nvidia.com/GH100_H100","className":null}]}`:           true,
	`{"gpus":[{"name":"nvidia.com/GH100_H100"}]}`:                            true,
	`{"gpus":[{"name":"","className":"a"}]}`:                                 false,
	`{"gpus":[{"className":""}]}`:                                            true,
	`{"gpus":[{"className":null}]}`:                                          true,
	`{"gpus":[{"name":"nvidia.com/X"},{"className":""}]}`:                    true,
	`{"gpus":[{"name":"nvidia.com/X","className":"foo"}]}`:                   true,
	`{"gpus":[{"name":"nvidia.com/X","className":"foo"},{"className":"a"}]}`: false,
}

// An unusable worker maxReplicas is reported at its own field, not at gpus.
func TestGPUWorkerMaxReplicasErrorNamesItsField(t *testing.T) {
	for _, tc := range workerMaxReplicasCases {
		t.Run(tc.name, func(t *testing.T) {
			writes := 0
			class := &cozyv1alpha1.GPUClass{ObjectMeta: metav1.ObjectMeta{Name: "a"}, Spec: cozyv1alpha1.GPUClassSpec{Mode: cozyv1alpha1.GPUModePassthrough}}
			r := gpuProducerREST(t, kubernetesNodesKind, &writes, tenantHelmRelease(t, "root", rootTenantNamespace, nil))
			if err := r.w.Create(context.Background(), class); err != nil {
				t.Fatal(err)
			}
			writes = 0
			app := gpuApplication(rootTenantNamespace, "example", tc.values)
			_, err := r.Create(request.WithNamespace(context.Background(), rootTenantNamespace), app, nil, &metav1.CreateOptions{})
			if tc.denied {
				if !apierrors.IsInvalid(err) || writes != 0 || !strings.Contains(err.Error(), "spec.maxReplicas") || strings.Contains(err.Error(), "spec.gpus") {
					t.Fatalf("err=%v writes=%d, want a refusal at spec.maxReplicas", err, writes)
				}
			} else if err != nil || writes != 1 {
				t.Fatalf("err=%v writes=%d, want the write admitted", err, writes)
			}
		})
	}
}

var workerMaxReplicasCases = []struct {
	name, values string
	denied       bool
}{
	{name: "a whole number", values: `{"maxReplicas":3,"gpus":[{"className":"a"}]}`},
	{name: "a negative number", values: `{"maxReplicas":-1,"gpus":[{"className":"a"}]}`, denied: true},
	{name: "not a number", values: `{"maxReplicas":"many","gpus":[{"className":"a"}]}`, denied: true},
}
