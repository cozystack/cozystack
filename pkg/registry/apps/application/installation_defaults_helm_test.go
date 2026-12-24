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

package application

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	appsv1alpha1 "github.com/cozystack/cozystack/pkg/apis/apps/v1alpha1"
	"github.com/cozystack/cozystack/pkg/config"
	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	corev1 "k8s.io/api/core/v1"
	apiextv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/apiserver/pkg/registry/rest"
	"k8s.io/apiserver/pkg/warning"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

type nodeDefaultsRender struct{ name, diskURL, script, digest string }

func nodeDefaultsREST(t *testing.T, objects ...client.Object) *REST {
	t.Helper()
	return definitionDefaultsREST(t, "../../../../packages/system/kubernetes-nodes-rd/cozyrds/kubernetes-nodes.yaml", objects...)
}

// definitionDefaultsREST serves the application of a real ApplicationDefinition from the tree.
func definitionDefaultsREST(t *testing.T, path string, objects ...client.Object) *REST {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var definition struct {
		Spec struct {
			Application config.ApplicationConfig
			Release     struct{ Prefix string }
		}
	}
	if err := yaml.Unmarshal(raw, &definition); err != nil {
		t.Fatal(err)
	}
	r := defaultsREST(t, objects...)
	return NewREST(r.c, r.w, r.c, &config.Resource{
		Application: definition.Spec.Application,
		Release:     config.ReleaseConfig{Prefix: definition.Spec.Release.Prefix},
	})
}

func renderStoredNodeDefaults(t *testing.T, values *apiextv1.JSON) nodeDefaultsRender {
	t.Helper()
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm is required for the render integration test")
	}
	path := filepath.Join(t.TempDir(), "values.json")
	if err := os.WriteFile(path, values.Raw, 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("helm", "template", "kubernetes-nodes-demo-md0", "../../../../packages/apps/kubernetes-nodes",
		"--namespace", "tenant-test", "--values", path, "--set", "_cluster.cluster-domain=cozy.local")
	var stderr strings.Builder
	cmd.Stderr = &stderr
	raw, err := cmd.Output()
	if err != nil {
		t.Fatalf("render stored values: %v\n%s", err, stderr.String())
	}
	decoder := utilyaml.NewYAMLOrJSONDecoder(strings.NewReader(string(raw)), 4096)
	var result nodeDefaultsRender
	for {
		var doc map[string]any
		if err := decoder.Decode(&doc); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		if doc["kind"] == "KubevirtMachineTemplate" {
			result.name, _, _ = unstructured.NestedString(doc, "metadata", "name")
			volumes, _, err := unstructured.NestedSlice(doc, "spec", "template", "spec", "virtualMachineTemplate", "spec", "dataVolumeTemplates")
			if err != nil || len(volumes) != 1 {
				t.Fatalf("disk templates: %v, %v", volumes, err)
			}
			result.diskURL, _, _ = unstructured.NestedString(volumes[0].(map[string]any), "spec", "source", "http", "url")
		}
		if doc["kind"] == "MachineDeployment" {
			result.digest, _, _ = unstructured.NestedString(doc, "metadata", "annotations", "workerclasses.cozystack.io/input-digest")
		}
		if doc["kind"] == "Job" {
			containers, _, _ := unstructured.NestedSlice(doc, "spec", "template", "spec", "containers")
			for _, container := range containers {
				commands, _, _ := unstructured.NestedSlice(container.(map[string]any), "command")
				for _, command := range commands {
					if text, ok := command.(string); ok && strings.Contains(text, "TalosConfigTemplate") {
						result.script = text
					}
				}
			}
		}
	}
	if result.name == "" || result.diskURL == "" || result.script == "" || result.digest == "" {
		t.Fatalf("missing rendered node resources: %+v", result)
	}
	return result
}

func TestInstallationDefaultsKubernetesNodesPersistedRender(t *testing.T) {
	r := nodeDefaultsREST(t, defaultsConfig(`{"kubernetesnodeses":{"storageClass":"platform-class"}}`))
	ctx := request.WithNamespace(context.Background(), "tenant-test")
	app := defaultsApp(`{"cluster":"demo","version":"v1.35","instanceType":"","resources":{"cpu":"2","memory":"4Gi"}}`)
	app.Name = "demo-md0"
	if _, err := r.Create(ctx, app, nil, &metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	key := client.ObjectKey{Namespace: "tenant-test", Name: "kubernetes-nodes-demo-md0"}
	hr := &helmv2.HelmRelease{}
	if err := r.c.Get(ctx, key, hr); err != nil {
		t.Fatal(err)
	}
	before := renderStoredNodeDefaults(t, hr.Spec.Values)
	if stored := jsonValue(t, hr.Spec.Values.Raw).(map[string]any); stored["storageClass"] != "platform-class" {
		t.Fatalf("stored defaults not applied: %v", stored)
	}
	cm := &corev1.ConfigMap{}
	if err := r.c.Get(ctx, client.ObjectKeyFromObject(defaultsConfig("")), cm); err != nil {
		t.Fatal(err)
	}
	cm.Data["defaults.json"] = `{"kubernetesnodeses":{"storageClass":"new-class"}}`
	if err := r.c.Update(ctx, cm); err != nil {
		t.Fatal(err)
	}
	obj, err := r.Get(ctx, app.Name, &metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.Update(ctx, app.Name, rest.DefaultUpdatedObjectInfo(obj), nil, nil, false, &metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := r.c.Get(ctx, key, hr); err != nil {
		t.Fatal(err)
	}
	after := renderStoredNodeDefaults(t, hr.Spec.Values)
	if before.name != after.name || before.diskURL != after.diskURL || before.script != after.script {
		t.Fatalf("existing pool changed after configuration update: before=%+v after=%+v", before, after)
	}
	app.Name = "demo-new"
	created, err := r.Create(ctx, app, nil, &metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	values := jsonValue(t, created.(*appsv1alpha1.Application).Spec.Raw).(map[string]any)
	if values["storageClass"] != "new-class" {
		t.Fatalf("new pool did not use new defaults: %v", values)
	}
}

// A pool takes its class from the installation default when it names none,
// and an entry that also sets a key the pool schema no longer declares, an OS
// setting, is skipped as a whole, so the pool gets no class from it either.
func TestInstallationDefaultsKubernetesNodesWorkerClass(t *testing.T) {
	create := func(entry, spec string) (map[string]any, recordedWarnings) {
		t.Helper()
		var warnings recordedWarnings
		r := nodeDefaultsREST(t, defaultsConfig(entry))
		ctx := request.WithNamespace(warning.WithWarningRecorder(context.Background(), &warnings), "tenant-test")
		app := defaultsApp(spec)
		app.Name = "demo-md0"
		created, err := r.Create(ctx, app, nil, &metav1.CreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return jsonValue(t, created.(*appsv1alpha1.Application).Spec.Raw).(map[string]any), warnings
	}
	const pool = `{"cluster":"demo","version":"v1.35","instanceType":"","resources":{"cpu":"2","memory":"4Gi"}`
	if got, _ := create(`{"kubernetesnodeses":{"workerClassName":"talos"}}`, pool+`}`); got["workerClassName"] != "talos" {
		t.Fatalf("a pool naming no class did not get the default one: %v", got)
	}
	if got, _ := create(`{"kubernetesnodeses":{"workerClassName":"talos"}}`, pool+`,"workerClassName":"gvisor"}`); got["workerClassName"] != "gvisor" {
		t.Fatalf("the default replaced the class the pool named: %v", got)
	}
	got, warnings := create(`{"kubernetesnodeses":{"workerClassName":"talos","talos":{"imageFactoryURL":"https://factory.example.com"}}}`, pool+`}`)
	if _, ok := got["workerClassName"]; ok || len(warnings) == 0 {
		t.Fatalf("an entry with an OS setting was applied: %v, warnings %v", got, warnings)
	}
	if _, ok := got["talos"]; ok {
		t.Fatalf("an entry with an OS setting wrote it into the pool: %v", got)
	}
}

// An object whose children exclude each other is one value: its chart refuses a spec
// that sets two of them, and an entry that sets one passes validation, so the marker
// on the real schema is all that keeps the merge from building that object.
func TestInstallationDefaultsExclusiveChoicesAreAtomic(t *testing.T) {
	for _, tc := range []struct{ name, definition, entry, user, whole, omitted string }{
		{
			"vm-disk source", "vm-disk-rd/cozyrds/vm-disk.yaml",
			`{"vmdisks":{"source":{"image":{"name":"ubuntu"}}}}`,
			`{"storage":"5Gi","source":{"http":{"url":"https://example.com/a.img"}}}`,
			`{"storage":"5Gi","source":{"image":{"name":"ubuntu"}}}`,
			`{"storage":"5Gi"}`,
		},
		{
			"kubernetes oidc custom config", "kubernetes-rd/cozyrds/kubernetes.yaml",
			`{"kuberneteses":{"oidc":{"mode":"CustomConfig","customConfig":{"config":"inline"}}}}`,
			`{"oidc":{"mode":"CustomConfig","customConfig":{"secretRef":{"name":"my-oidc"}}}}`,
			`{"oidc":{"mode":"CustomConfig","customConfig":{"config":"inline"}}}`,
			`{}`,
		},
		{
			"monitoring oidc custom config", "monitoring-rd/cozyrds/monitoring.yaml",
			`{"monitorings":{"oidc":{"mode":"CustomConfig","customConfig":{"secretRef":{"name":"shared-ini"}}}}}`,
			`{"oidc":{"mode":"CustomConfig","customConfig":{"config":{"client_id":"grafana"}}}}`,
			`{"oidc":{"mode":"CustomConfig","customConfig":{"secretRef":{"name":"shared-ini"}}}}`,
			`{}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := definitionDefaultsREST(t, "../../../../packages/system/"+tc.definition, defaultsConfig(tc.entry))
			omitted := defaultsApp(tc.omitted)
			if err := r.applyInstallationDefaults(context.Background(), omitted); err != nil {
				t.Fatal(err)
			}
			assertSpec(t, omitted.Spec, tc.whole)
			chosen := defaultsApp(tc.user)
			if err := r.applyInstallationDefaults(context.Background(), chosen); err != nil {
				t.Fatal(err)
			}
			assertSpec(t, chosen.Spec, tc.user)
		})
	}
}

// The marker is for a choice between alternatives that are each complete on their own.
// A pair that has to be set together is the opposite case: the chart refuses cpu without
// memory, so an atomic object would turn a user's cpu on top of a default memory from a
// completed spec into an incomplete one. The pair must stay unmarked and merge field by field.
func TestInstallationDefaultsPairSetTogetherIsCompletedFieldByField(t *testing.T) {
	r := nodeDefaultsREST(t, defaultsConfig(`{"kubernetesnodeses":{"resources":{"cpu":"4","memory":"8Gi"}}}`))
	app := defaultsApp(`{"cluster":"demo","version":"v1.35","instanceType":"","resources":{"cpu":"8"}}`)
	if err := r.applyInstallationDefaults(context.Background(), app); err != nil {
		t.Fatal(err)
	}
	assertSpec(t, app.Spec, `{"cluster":"demo","version":"v1.35","instanceType":"","resources":{"cpu":"8","memory":"8Gi"}}`)
}

func TestInstallationDefaultsLegacyKubernetesNodesRender(t *testing.T) {
	r := nodeDefaultsREST(t)
	ctx := request.WithNamespace(context.Background(), "tenant-test")
	app := defaultsApp(`{"cluster":"demo","version":"v1.35","instanceType":"","resources":{"cpu":"2","memory":"4Gi"}}`)
	app.Name = "demo-md0"
	old, err := r.Create(ctx, app, nil, &metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	key := client.ObjectKey{Namespace: "tenant-test", Name: "kubernetes-nodes-demo-md0"}
	hr := &helmv2.HelmRelease{}
	if err := r.c.Get(ctx, key, hr); err != nil {
		t.Fatal(err)
	}
	stored := hr.Spec.Values.DeepCopy()
	before := renderStoredNodeDefaults(t, stored)
	if err := r.c.Create(ctx, defaultsConfig(`{"kubernetesnodeses":{"storageClass":"platform-class"}}`)); err != nil {
		t.Fatal(err)
	}
	current, err := r.Get(ctx, app.Name, &metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	assertSpec(t, current.(*appsv1alpha1.Application).Spec, string(old.(*appsv1alpha1.Application).Spec.Raw))
	if err := r.c.Get(ctx, key, hr); err != nil {
		t.Fatal(err)
	}
	assertSpec(t, hr.Spec.Values, string(stored.Raw))
	if _, _, err := r.Update(ctx, app.Name, rest.DefaultUpdatedObjectInfo(current), nil, nil, false, &metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := r.c.Get(ctx, key, hr); err != nil {
		t.Fatal(err)
	}
	after := renderStoredNodeDefaults(t, hr.Spec.Values)
	if before != after {
		t.Fatalf("legacy pool changed after installation defaults were introduced: before=%+v after=%+v", before, after)
	}
}
