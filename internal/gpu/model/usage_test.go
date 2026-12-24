// SPDX-License-Identifier: Apache-2.0

package model

import (
	"strings"
	"testing"
)

func TestUsageSnapshotValidation(t *testing.T) {
	valid := `[{"className":"a","classUID":"a-uid","count":1,"resourceName":"example.com/gpu"}]`
	item := strings.TrimSuffix(strings.TrimPrefix(valid, "["), "]")
	other := strings.NewReplacer(`"a"`, `"b"`, `"a-uid"`, `"b-uid"`).Replace(item)
	for _, tc := range []struct {
		name  string
		raw   string
		valid bool
	}{
		{"single class", valid, true},
		{"shared backend", "[" + item + "," + other + "]", true},
		{"duplicate class", "[" + item + "," + item + "]", false},
		{"missing UID", strings.Replace(valid, `"a-uid"`, `""`, 1), false},
		{"invalid class name", strings.Replace(valid, `"a"`, `"not.a.label"`, 1), false},
		{"zero count", strings.Replace(valid, `"count":1`, `"count":0`, 1), false},
		{"negative count", strings.Replace(valid, `"count":1`, `"count":-1`, 1), false},
		{"fractional count", strings.Replace(valid, `"count":1`, `"count":1.5`, 1), false},
		{"unit limit", strings.Replace(valid, `"count":1`, `"count":1025`, 1), false},
		{"summed unit limit", "[" + strings.Replace(item, `"count":1`, `"count":1024`, 1) + "," + other + "]", false},
		{"empty", "[]", false},
		{"null", "null", false},
		{"trailing value", valid + "{}", false},
		{"unknown field", strings.Replace(valid, `"count":1`, `"count":1,"other":true`, 1), false},
		{"invalid backend", strings.Replace(valid, "example.com/gpu", "not-a-resource", 1), false},
		{"budget backend", strings.Replace(valid, "example.com/gpu", "a.gpuclass.cozystack.io/devices", 1), false},
		{"requests backend", strings.Replace(valid, "example.com/gpu", "requests.example.com/gpu", 1), false},
		{"reserved backend", strings.Replace(valid, "example.com/gpu", "kubernetes.io/gpu", 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			usage, err := ParseUsageSnapshot(tc.raw)
			if tc.valid {
				if err != nil || len(usage) == 0 {
					t.Fatalf("valid snapshot = %v, error %v", usage, err)
				}
			} else if err == nil {
				t.Fatalf("invalid snapshot admitted: %s", tc.raw)
			}
		})
	}
}
