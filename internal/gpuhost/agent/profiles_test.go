// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"reflect"
	"testing"

	"github.com/cozystack/cozystack/internal/gpuhost"
)

func TestDesiredProfiles(t *testing.T) {
	for _, tc := range []struct {
		name   string
		labels map[string]string
		want   map[string]string
	}{
		{
			name: "vGPU node takes its model profiles",
			labels: map[string]string{
				gpuhost.WorkloadLabel:              gpuhost.WorkloadVGPU,
				"cozystack.io/gpu-10de-26b9":       "NVIDIA_L40S-24C",
				"cozystack.io/gpu-10de-2330":       "NVIDIA_H100-40C",
				"cozystack.io/gpu-layout-pending":  "true",
				"kubernetes.io/hostname":           "node1",
				"cozystack.io/gpu-something-other": "x",
			},
			want: map[string]string{"10de:26b9": "NVIDIA_L40S-24C", "10de:2330": "NVIDIA_H100-40C"},
		},
		{
			name: "a model given whole on a vGPU node gets no profile",
			labels: map[string]string{
				gpuhost.WorkloadLabel:        gpuhost.WorkloadVGPU,
				"cozystack.io/gpu-10de-26b9": gpuhost.Passthrough,
			},
			want: map[string]string{},
		},
		{
			name: "passthrough node gets nothing",
			labels: map[string]string{
				gpuhost.WorkloadLabel:        gpuhost.WorkloadPassthrough,
				"cozystack.io/gpu-10de-26b9": "NVIDIA_L40S-24C",
			},
			want: map[string]string{},
		},
		{
			name:   "unlabelled node gets nothing",
			labels: map[string]string{"cozystack.io/gpu-10de-26b9": "NVIDIA_L40S-24C"},
			want:   map[string]string{},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := DesiredProfiles(tc.labels); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("DesiredProfiles() = %v, want %v", got, tc.want)
			}
		})
	}
}
