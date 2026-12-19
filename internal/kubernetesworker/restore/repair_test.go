package restore

import (
	"os"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const renderedPool = `apiVersion: infrastructure.cluster.x-k8s.io/v1alpha1
kind: KubevirtMachineTemplate
metadata:
  name: kubernetes-k-md0-aaaaaa
  namespace: tenant-a
---
apiVersion: cluster.x-k8s.io/v1beta1
kind: MachineDeployment
metadata:
  name: kubernetes-k-md0
  namespace: tenant-a
spec:
  template:
    spec:
      bootstrap:
        configRef:
          name: kubernetes-k-md0-talos-bbbbbb
      infrastructureRef:
        name: kubernetes-k-md0-aaaaaa
`

func liveDeployment(annotations map[string]string, bootstrap, infrastructure string) *unstructured.Unstructured {
	md := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"template": map[string]any{"spec": map[string]any{
		"bootstrap":         map[string]any{"configRef": map[string]any{"name": bootstrap}},
		"infrastructureRef": map[string]any{"name": infrastructure},
	}}}}}
	md.SetAnnotations(annotations)
	return md
}

func TestRepairWritesBackOnlySettingsThatRenderTheLiveTemplates(t *testing.T) {
	desired, err := RenderedDeployment([]byte(renderedPool))
	if err != nil {
		t.Fatal(err)
	}
	if desired.GetNamespace() != "tenant-a" || desired.GetName() != "kubernetes-k-md0" {
		t.Fatalf("identity %s/%s", desired.GetNamespace(), desired.GetName())
	}
	marked := map[string]string{rendererAnnotation: "class-aware"}
	for _, tc := range []struct {
		name string
		live *unstructured.Unstructured
		want string
	}{
		{"the live templates", liveDeployment(marked, "kubernetes-k-md0-talos-bbbbbb", "kubernetes-k-md0-aaaaaa"), ""},
		{"another bootstrap template", liveDeployment(marked, "kubernetes-k-md0-talos-cccccc", "kubernetes-k-md0-aaaaaa"), "other templates"},
		{"another infrastructure template", liveDeployment(marked, "kubernetes-k-md0-talos-bbbbbb", "kubernetes-k-md0-cccccc"), "other templates"},
		{"a pool the earlier chart rendered", liveDeployment(nil, "kubernetes-k-md0-talos-bbbbbb", "kubernetes-k-md0-aaaaaa"), "not stopped at the template guard"},
		{"a pool already rendered with its class", liveDeployment(map[string]string{rendererAnnotation: "class-aware", classAnnotation: "legacy-x"}, "kubernetes-k-md0-talos-bbbbbb", "kubernetes-k-md0-aaaaaa"), "not stopped at the template guard"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := VerifyRepair(desired, tc.live)
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("err %v, want %q", err, tc.want)
			}
		})
	}
}

func TestRepairNeedsExactlyOneRenderedMachineDeployment(t *testing.T) {
	head := renderedPool[:strings.Index(renderedPool, "---")]
	for _, raw := range []string{head, renderedPool + "---\n" + renderedPool[strings.Index(renderedPool, "---")+4:]} {
		if _, err := RenderedDeployment([]byte(raw)); err == nil {
			t.Fatalf("accepted %q", raw)
		}
	}
}

// The marker and the class annotation are written by the charts and read
// here and by the migration controller under the same names.
func TestTheChartsWriteTheAnnotationsRestoreReads(t *testing.T) {
	for file, want := range map[string][]string{
		"../../../packages/apps/kubernetes-nodes/templates/nodegroup.yaml": {rendererAnnotation + ": class-aware", classAnnotation + ": "},
	} {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range want {
			if !strings.Contains(string(raw), w) {
				t.Errorf("%s does not write %q", file, w)
			}
		}
	}
}
