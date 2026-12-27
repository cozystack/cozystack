// SPDX-License-Identifier: Apache-2.0

package gpuhost

import "testing"

func TestParseModelLabel(t *testing.T) {
	for _, tc := range []struct {
		key            string
		vendor, device string
		ok             bool
	}{
		{key: "cozystack.io/gpu-10de-26b9", vendor: "10de", device: "26b9", ok: true},
		{key: "cozystack.io/gpu-layout-pending"},
		{key: "cozystack.io/gpu-10DE-26B9"},
		{key: "cozystack.io/gpu-10de-26b9x"},
		{key: "example.com/gpu-10de-26b9"},
		{key: "cozystack.io/gpu-10de"},
	} {
		vendor, device, ok := ParseModelLabel(tc.key)
		if ok != tc.ok || vendor != tc.vendor || device != tc.device {
			t.Errorf("ParseModelLabel(%q) = %q, %q, %v; want %q, %q, %v", tc.key, vendor, device, ok, tc.vendor, tc.device, tc.ok)
		}
	}
}
