// SPDX-License-Identifier: Apache-2.0

package gpuhost

import (
	"reflect"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func testLayout() *Layout {
	return &Layout{Nodes: []NodeProfiles{
		{
			Selector: metav1.LabelSelector{MatchLabels: map[string]string{"pool": "empty"}},
			Profiles: map[string]string{},
		},
		{
			Selector: metav1.LabelSelector{MatchLabels: map[string]string{"pool": "vgpu-24"}},
			Profiles: map[string]string{"10de:26b9": "NVIDIA_L40S-24C"},
		},
		{
			Selector: metav1.LabelSelector{MatchLabels: map[string]string{"pool": "mixed"}},
			Profiles: map[string]string{"10de:26b9": "NVIDIA_L40S-12C", "10de:2330": "NVIDIA_H100-40C"},
		},
		{
			Selector: metav1.LabelSelector{MatchLabels: map[string]string{"pool": "vgpu-24"}},
			Profiles: map[string]string{"10de:26b9": "NVIDIA_L40S-48C"},
		},
	}}
}

func TestLayoutDesiredLabels(t *testing.T) {
	l := testLayout()
	if err := l.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		node map[string]string
		want map[string]string
	}{
		{
			name: "the first selector that covers the node wins",
			node: map[string]string{"pool": "vgpu-24"},
			want: map[string]string{
				WorkloadLabel:                WorkloadVGPU,
				"cozystack.io/gpu-10de-26b9": "NVIDIA_L40S-24C",
				"cozystack.io/gpu-10de-2330": Passthrough,
			},
		},
		{
			name: "every model the layout names gets a label",
			node: map[string]string{"pool": "mixed"},
			want: map[string]string{
				WorkloadLabel:                WorkloadVGPU,
				"cozystack.io/gpu-10de-26b9": "NVIDIA_L40S-12C",
				"cozystack.io/gpu-10de-2330": "NVIDIA_H100-40C",
			},
		},
		{
			name: "a covering selector with no profiles leaves the node passthrough",
			node: map[string]string{"pool": "empty"},
			want: map[string]string{
				WorkloadLabel:                WorkloadPassthrough,
				"cozystack.io/gpu-10de-26b9": Passthrough,
				"cozystack.io/gpu-10de-2330": Passthrough,
			},
		},
		{
			name: "a node outside every selector is passthrough",
			node: map[string]string{"pool": "other"},
			want: map[string]string{
				WorkloadLabel:                WorkloadPassthrough,
				"cozystack.io/gpu-10de-26b9": Passthrough,
				"cozystack.io/gpu-10de-2330": Passthrough,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := l.DesiredLabels(tc.node)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("DesiredLabels() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestLayoutValidate(t *testing.T) {
	for _, tc := range []struct {
		name    string
		layout  Layout
		wantErr string
	}{
		{
			name:    "model key not vendor:device",
			layout:  Layout{Nodes: []NodeProfiles{{Profiles: map[string]string{"10DE:26B9": "NVIDIA_L40S-24C"}}}},
			wantErr: "10DE:26B9",
		},
		{
			name:    "profile not a label value",
			layout:  Layout{Nodes: []NodeProfiles{{Profiles: map[string]string{"10de:26b9": "NVIDIA L40S-24C"}}}},
			wantErr: "NVIDIA L40S-24C",
		},
		{
			name:    "profile spelled as passthrough",
			layout:  Layout{Nodes: []NodeProfiles{{Profiles: map[string]string{"10de:26b9": Passthrough}}}},
			wantErr: Passthrough,
		},
		{
			name:    "empty profile",
			layout:  Layout{Nodes: []NodeProfiles{{Profiles: map[string]string{"10de:26b9": ""}}}},
			wantErr: "10de:26b9",
		},
		{
			name: "selector on a label the labeler writes",
			layout: Layout{Nodes: []NodeProfiles{{
				Selector: metav1.LabelSelector{MatchLabels: map[string]string{LayoutPendingLabel: "true"}},
				Profiles: map[string]string{"10de:26b9": "NVIDIA_L40S-24C"},
			}}},
			wantErr: LayoutPendingLabel,
		},
		{
			name: "selector expression on a model label",
			layout: Layout{Nodes: []NodeProfiles{{
				Selector: metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "cozystack.io/gpu-10de-26b9", Operator: metav1.LabelSelectorOpExists}}},
				Profiles: map[string]string{"10de:26b9": "NVIDIA_L40S-24C"},
			}}},
			wantErr: "cozystack.io/gpu-10de-26b9",
		},
		{
			name: "invalid selector",
			layout: Layout{Nodes: []NodeProfiles{{
				Selector: metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "pool", Operator: "Bogus"}}},
				Profiles: map[string]string{"10de:26b9": "NVIDIA_L40S-24C"},
			}}},
			wantErr: "Bogus",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.layout.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("Validate() = %v, want an error naming %q", err, tc.wantErr)
			}
		})
	}
}

func TestParseLayout(t *testing.T) {
	l, err := ParseLayout([]byte(`nodes:
- selector:
    matchLabels:
      pool: vgpu-24
  profiles:
    "10de:26b9": NVIDIA_L40S-24C
`))
	if err != nil {
		t.Fatal(err)
	}
	if got := l.Nodes[0].Profiles["10de:26b9"]; got != "NVIDIA_L40S-24C" {
		t.Errorf("profile = %q", got)
	}
	// Helm's toYaml writes model keys unquoted; an all-digit one must still be
	// read as a string, not as a YAML 1.1 base-60 number.
	l, err = ParseLayout([]byte("nodes:\n- profiles:\n    1002:7408: P1\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got := l.Nodes[0].Profiles["1002:7408"]; got != "P1" {
		t.Errorf("all-digit model key read as %v", l.Nodes[0].Profiles)
	}
	if _, err := ParseLayout([]byte("nodes:\n- profile:\n    \"10de:26b9\": NVIDIA_L40S-24C\n")); err == nil {
		t.Error("a misspelled field parsed without error, which would silently drop its profiles")
	}
	if _, err := ParseLayout([]byte("nodes:\n- profiles:\n    \"10de:26b9\": \"a b\"\n")); err == nil {
		t.Error("an invalid layout parsed without error")
	}
}

func TestModelLabelRoundTrips(t *testing.T) {
	vendor, device, ok := ParseModelLabel(ModelLabel("10de", "26b9"))
	if !ok || vendor != "10de" || device != "26b9" {
		t.Fatalf("round trip gave %q, %q, %v", vendor, device, ok)
	}
}
