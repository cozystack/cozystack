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

package gpu

import "testing"

func TestLicenseSecretName(t *testing.T) {
	if got := LicenseSecretName("l40s-24c"); got != "gpuclass-l40s-24c-license" {
		t.Errorf("LicenseSecretName = %q", got)
	}
}

func TestLicenseSecretClass(t *testing.T) {
	for _, tc := range []struct {
		name  string
		class string
		ok    bool
	}{
		{"gpuclass-l40s-license", "l40s", true},
		{"gpuclass-l40s-24c-license", "l40s-24c", true},
		{"l40s-license", "", false},
		{"gpuclass-l40s", "", false},
		{"gpuclass--license", "", false},
		{"gpuclass-license", "", false},
		{"", "", false},
	} {
		if class, ok := LicenseSecretClass(tc.name); ok != tc.ok || ok && class != tc.class {
			t.Errorf("LicenseSecretClass(%q) = %q, %v, want %q, %v", tc.name, class, ok, tc.class, tc.ok)
		}
	}
}
