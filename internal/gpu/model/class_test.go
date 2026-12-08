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

package model

import (
	"reflect"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	cozyv1alpha1 "github.com/cozystack/cozystack/api/v1alpha1"
)

const (
	h100Name = corev1.ResourceName("nvidia.com/GH100_H100")
	l40sName = corev1.ResourceName("nvidia.com/NVIDIA_L40S-24C")
)

func TestEffectiveMaxCount(t *testing.T) {
	tests := []struct {
		name      string
		spec      cozyv1alpha1.GPUClassSpec
		want      int32
		wantLimit bool
	}{
		{"vgpu unset defaults to 1", cozyv1alpha1.GPUClassSpec{Mode: cozyv1alpha1.GPUModeVGPU}, 1, true},
		{"vgpu set", cozyv1alpha1.GPUClassSpec{Mode: cozyv1alpha1.GPUModeVGPU, MaxCount: ptr.To[int32](2)}, 2, true},
		{"passthrough unset is no limit", cozyv1alpha1.GPUClassSpec{Mode: cozyv1alpha1.GPUModePassthrough}, 0, false},
		{"passthrough set", cozyv1alpha1.GPUClassSpec{Mode: cozyv1alpha1.GPUModePassthrough, MaxCount: ptr.To[int32](4)}, 4, true},
	}
	for _, tc := range tests {
		got, limited := EffectiveMaxCount(&tc.spec)
		if got != tc.want || limited != tc.wantLimit {
			t.Errorf("%s: EffectiveMaxCount = (%d, %v), want (%d, %v)", tc.name, got, limited, tc.want, tc.wantLimit)
		}
	}
}

func TestClassFrom(t *testing.T) {
	class := &cozyv1alpha1.GPUClass{
		ObjectMeta: metav1.ObjectMeta{Name: "h100", UID: "h100-uid", CreationTimestamp: metav1.Unix(1000, 0)},
		Spec: cozyv1alpha1.GPUClassSpec{
			Mode: cozyv1alpha1.GPUModePassthrough,
			Tolerations: []cozyv1alpha1.GPUClassToleration{
				{Key: dedicatedTaint, Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule},
				{Key: "example.com/maintenance", Operator: corev1.TolerationOpEqual, Value: "planned", Effect: corev1.TaintEffectNoExecute},
			},
			Source: cozyv1alpha1.GPUClassSource{DevicePlugin: &cozyv1alpha1.DevicePluginSource{ResourceName: string(h100Name)}},
		},
	}
	want := Class{Name: "h100", UID: "h100-uid", Mode: cozyv1alpha1.GPUModePassthrough, ResourceName: h100Name, Tolerations: append(slices.Clone(tolerateDedicated),
		corev1.Toleration{Key: "example.com/maintenance", Operator: corev1.TolerationOpEqual, Value: "planned", Effect: corev1.TaintEffectNoExecute})}
	if got := ClassFrom(class); !reflect.DeepEqual(got, want) {
		t.Errorf("ClassFrom = %+v, want %+v", got, want)
	}
}
