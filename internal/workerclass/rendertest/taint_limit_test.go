// SPDX-License-Identifier: Apache-2.0

package rendertest

import (
	"bytes"
	"fmt"
	"os"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

const taintLimitSuite = `suite: taint count boundary
templates:
  - templates/nodegroup.yaml
release:
  name: kubernetes-nodes-myk8s-md0
  namespace: tenant-test
capabilities:
  apiVersions:
    - cozystack.io/v1alpha1/WorkerClass
set:
  cluster: myk8s
  _cluster: {cluster-domain: cozy.local}
  version: "v1.35"
  instanceType: ""
  resources: {cpu: "2", memory: 4Gi}
kubernetesProvider:
  scheme:
    "cozystack.io/v1alpha1/WorkerClass":
      gvr: {group: cozystack.io, version: v1alpha1, resource: workerclasses}
      namespaced: false
    "cluster.x-k8s.io/v1beta1/MachineSet":
      gvr: {group: cluster.x-k8s.io, version: v1beta1, resource: machinesets}
      namespaced: true
    "infrastructure.cluster.x-k8s.io/v1alpha1/KubevirtMachineTemplate":
      gvr: {group: infrastructure.cluster.x-k8s.io, version: v1alpha1, resource: kubevirtmachinetemplates}
      namespaced: true
  objects:
    - {kind: MachineSet, apiVersion: cluster.x-k8s.io/v1beta1, metadata: {name: s, namespace: s}, spec: {}}
    - {kind: KubevirtMachineTemplate, apiVersion: infrastructure.cluster.x-k8s.io/v1alpha1, metadata: {name: s, namespace: s}, spec: {}}
    - kind: WorkerClass
      apiVersion: cozystack.io/v1alpha1
      metadata: {name: acme-kairos}
      spec:
        bootstrapProvider: kairos
        bootstrapConfig: {imageRepository: registry.example.com/kairos}
        infrastructureProvider: kubevirt
    - kind: WorkerClass
      apiVersion: cozystack.io/v1alpha1
      metadata: {name: acme-talos}
      spec:
        bootstrapProvider: talos
        bootstrapConfig:
          version: v1.13.12
          schematicID: class123
          imageFactoryURL: https://factory.example.com
          installerRepository: registry.example.com/installer
        infrastructureProvider: kubevirt
tests:
  - it: kairos at the limit
    set: {workerClassName: acme-kairos, taints: %LIMIT%}
    documentSelector: {path: kind, value: MachineDeployment}
    asserts:
      - matchSnapshot: {}
  - it: kairos past the limit
    set: {workerClassName: acme-kairos, taints: %OVER%}
    asserts:
      - failedTemplate:
          errorPattern: 'taints: on a Kairos pool the bootstrap provider accepts at most %MAX% taints'
  - it: talos past the limit
    set: {workerClassName: acme-talos, taints: %OVER%}
    documentSelector: {path: kind, value: MachineDeployment}
    asserts:
      - matchSnapshot: {}
`

// The chart refuses more taints on a Kairos pool than the Kairos bootstrap
// provider's CRD accepts, so a pool fails at render rather than at the
// provider; Talos has no such limit.
func TestKairosTaintLimitIsTheBootstrapCRDLimit(t *testing.T) {
	limit := kairosTaintLimit(t)
	taints := func(n int) string {
		items := make([]string, n)
		for i := range items {
			items[i] = fmt.Sprintf("{key: example.com/t%d, effect: NoSchedule}", i)
		}
		return "[" + strings.Join(items, ", ") + "]"
	}
	suite := strings.NewReplacer("%LIMIT%", taints(limit), "%OVER%", taints(limit+1), "%MAX%", fmt.Sprint(limit)).Replace(taintLimitSuite)
	snapshot := Suite(t, "../../../packages/apps/kubernetes-nodes", suite)
	for name, want := range map[string]string{"kairos at the limit": "KairosConfigTemplate", "talos past the limit": "TalosConfigTemplate"} {
		documents := snapshot[name]
		if len(documents) != 1 {
			t.Fatalf("%s: want one MachineDeployment, got %d documents", name, len(documents))
		}
		var md struct {
			Spec struct {
				Template struct {
					Spec struct {
						Bootstrap struct {
							ConfigRef struct {
								Kind string `json:"kind"`
							} `json:"configRef"`
						} `json:"bootstrap"`
					} `json:"spec"`
				} `json:"template"`
			} `json:"spec"`
		}
		if err := yaml.Unmarshal([]byte(documents[0]), &md); err != nil {
			t.Fatal(err)
		}
		if got := md.Spec.Template.Spec.Bootstrap.ConfigRef.Kind; got != want {
			t.Errorf("%s: bootstrap %q, want %q", name, got, want)
		}
	}
}

func kairosTaintLimit(t *testing.T) int {
	t.Helper()
	raw, err := os.ReadFile("../../../packages/system/capi-providers-bootstrap/files/bootstrap-components-kairos.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, doc := range bytes.Split(raw, []byte("\n---")) {
		var crd struct {
			Kind     string `json:"kind"`
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Spec struct {
				Versions []struct {
					Name   string `json:"name"`
					Schema struct {
						OpenAPIV3Schema map[string]any `json:"openAPIV3Schema"`
					} `json:"schema"`
				} `json:"versions"`
			} `json:"spec"`
		}
		if yaml.Unmarshal(doc, &crd) != nil || crd.Kind != "CustomResourceDefinition" || crd.Metadata.Name != "kairosconfigtemplates.bootstrap.cluster.x-k8s.io" {
			continue
		}
		for _, version := range crd.Spec.Versions {
			if version.Name != "v1beta2" {
				continue
			}
			node := any(version.Schema.OpenAPIV3Schema)
			for _, field := range []string{"spec", "template", "spec", "kubeadm", "joinConfiguration", "nodeRegistration", "taints"} {
				m, _ := node.(map[string]any)
				props, _ := m["properties"].(map[string]any)
				node = props[field]
			}
			m, _ := node.(map[string]any)
			if max, ok := m["maxItems"].(float64); ok {
				return int(max)
			}
		}
	}
	t.Fatal("the Kairos bootstrap CRD no longer limits nodeRegistration.taints in v1beta2; update this test and the chart's check")
	return 0
}
