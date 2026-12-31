/*
Copyright 2025 The Cozystack Authors.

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

package fluxinstall

import (
	"io/fs"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"
)

// The flux Deployment is a single replica. A toleration for the not-ready or
// unreachable taint with no tolerationSeconds keeps its pod bound to a node
// that is gone, so nothing is reconciled until that node returns. Kubernetes
// rejects tolerationSeconds on any effect but NoExecute, so the bound sits on
// a NoExecute entry and the NoSchedule entry stays without one. The
// bootstrap-only taints stay unbounded: they are cleared once the CNI and the
// cloud provider are up.
func TestFluxDeploymentBoundsNodeFailureTolerations(t *testing.T) {
	data, err := fs.ReadFile(embeddedFluxManifests, "manifests/fluxcd.yaml")
	if err != nil {
		t.Fatal(err)
	}

	var flux *appsv1.Deployment
	for _, doc := range strings.Split(string(data), "\n---") {
		var d appsv1.Deployment
		if err := yaml.Unmarshal([]byte(doc), &d); err != nil {
			continue
		}
		if d.Kind == "Deployment" && d.Name == "flux" {
			flux = &d
			break
		}
	}
	if flux == nil {
		t.Fatal("Deployment flux not found in manifests/fluxcd.yaml")
	}

	for _, key := range []string{"node.kubernetes.io/not-ready", "node.kubernetes.io/unreachable"} {
		var noSchedule, noExecute int
		for _, tol := range flux.Spec.Template.Spec.Tolerations {
			if tol.Key != key {
				continue
			}
			switch tol.Effect {
			case corev1.TaintEffectNoExecute:
				noExecute++
				if tol.TolerationSeconds == nil || *tol.TolerationSeconds != 300 {
					t.Errorf("%s NoExecute toleration must set tolerationSeconds: 300", key)
				}
			case corev1.TaintEffectNoSchedule:
				noSchedule++
				if tol.TolerationSeconds != nil {
					t.Errorf("%s NoSchedule toleration sets tolerationSeconds, which Kubernetes rejects", key)
				}
			default:
				t.Errorf("%s toleration has effect %q: an empty effect tolerates NoExecute forever, and tolerationSeconds is rejected unless the effect is NoExecute", key, tol.Effect)
			}
		}
		if noExecute != 1 || noSchedule != 1 {
			t.Errorf("%s: want one NoSchedule and one NoExecute toleration, got %d and %d", key, noSchedule, noExecute)
		}
	}
}
