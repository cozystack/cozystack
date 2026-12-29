//go:build envtest

// SPDX-License-Identifier: Apache-2.0

package workerclass

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"github.com/cozystack/cozystack/internal/gpuhost/policytest"
)

const templates = "../../packages/system/kubernetes-worker-classes/templates/"

const talosConfig = `
    version: v1.13.12
    schematicID: ce4c980550dd2ab1b17bbf2b08801c7eb59418eafe8f279833297925d67c7515
    imageFactoryURL: https://factory.talos.dev
    installerRepository: factory.talos.dev/installer`

func class(name, spec string) string {
	return "apiVersion: cozystack.io/v1alpha1\nkind: WorkerClass\nmetadata:\n  name: " + name + "\nspec:" + spec + "\n"
}

func talos(extra string) string {
	return "\n  bootstrapProvider: talos\n  bootstrapConfig:" + talosConfig + extra + "\n  infrastructureProvider: kubevirt"
}

func kairos(repository string) string {
	return "\n  bootstrapProvider: kairos\n  bootstrapConfig: {imageRepository: " + repository + "}\n  infrastructureProvider: kubevirt"
}

func manyMirrors(n int) string {
	var b strings.Builder
	b.WriteString("\n    registryMirrors:")
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "\n      r%d.example.org: {endpoints: [\"https://m.example.org\"]}", i)
	}
	return b.String()
}

func manySysctls(n int) string {
	var b strings.Builder
	b.WriteString("\n    sysctls:")
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "\n      net.example.k%d: \"1\"", i)
	}
	return b.String()
}

func manyEndpoints(n int) string {
	endpoints := make([]string, n)
	for i := range endpoints {
		endpoints[i] = fmt.Sprintf("\"https://m%d.example.org\"", i)
	}
	return "\n    registryMirrors:\n      docker.io: {endpoints: [" + strings.Join(endpoints, ", ") + "]}"
}

// providerProbes holds, per provider policy, a class that policy refuses and
// the other provider policies admit.
var providerProbes = map[string]string{
	"talos-policy.yaml":    talos("\n    unknown: x"),
	"kairos-policy.yaml":   "\n  bootstrapProvider: kairos\n  bootstrapConfig: {unknown: x}\n  infrastructureProvider: kubevirt",
	"kubevirt-policy.yaml": "\n  bootstrapProvider: example\n  infrastructureProvider: kubevirt\n  infrastructureConfig: {unknown: x}",
	"proxmox-policy.yaml":  "\n  bootstrapProvider: example\n  infrastructureProvider: proxmox",
}

// installProviderPolicies installs the named provider policies and returns
// once each of them refuses its probe.
func installProviderPolicies(t *testing.T, admin kubernetes.Interface, classes dynamic.ResourceInterface, names ...string) {
	t.Helper()
	for _, name := range names {
		policytest.Install(t, admin, templates+name, "cozy-system")
	}
	for _, name := range names {
		probe := providerProbes[name]
		policytest.WaitEnforced(t, func(i int) error {
			_, err := classes.Create(context.Background(), object(t, class(fmt.Sprintf("probe-%d", i), probe)), metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
			return err
		})
	}
}

func TestEnvtestProviderPolicies(t *testing.T) {
	cfg := startAPIServer(t)
	admin := kubernetes.NewForConfigOrDie(cfg)
	classes := dynamic.NewForConfigOrDie(cfg).Resource(workerClasses)
	installProviderPolicies(t, admin, classes, "talos-policy.yaml", "kairos-policy.yaml", "kubevirt-policy.yaml", "proxmox-policy.yaml")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	create := func(name, spec string) error {
		obj := object(t, class(name, spec))
		_, err := classes.Create(ctx, obj, metav1.CreateOptions{})
		if err == nil {
			if err := classes.Delete(ctx, name, metav1.DeleteOptions{}); err != nil {
				t.Errorf("delete %s: %v", name, err)
			}
		}
		return err
	}
	cases := []struct {
		name    string
		spec    string
		refused bool
	}{
		{"talos-complete", talos(""), false},
		{"talos-everything", talos(`
    imageFactoryCA: "-----BEGIN CERTIFICATE-----"
    registryMirrors:
      docker.io: {endpoints: ["https://m.example.org"], skipFallback: true, overridePath: false}
    sysctls: {user.max_user_namespaces: "11255"}
    kernelModules: [{name: nvidia, parameters: [NVreg_NvLinkDisable=1]}, {name: nbd}]`), false},
		{"talos-empty-factory-url", strings.Replace(talos(""), "imageFactoryURL: https://factory.talos.dev", `imageFactoryURL: ""`, 1), false},
		{"talos-no-modules", talos("\n    kernelModules: []"), false},
		{"talos-no-config", "\n  bootstrapProvider: talos\n  infrastructureProvider: kubevirt", true},
		{"talos-no-version", strings.Replace(talos(""), "version: v1.13.12", "", 1), true},
		{"talos-no-schematic", strings.Replace(talos(""), "schematicID: ce4c980550dd2ab1b17bbf2b08801c7eb59418eafe8f279833297925d67c7515", "", 1), true},
		{"talos-no-factory-url", strings.Replace(talos(""), "imageFactoryURL: https://factory.talos.dev", "", 1), true},
		{"talos-no-installer", strings.Replace(talos(""), "installerRepository: factory.talos.dev/installer", "", 1), true},
		{"talos-empty-version", strings.Replace(talos(""), "version: v1.13.12", `version: ""`, 1), true},
		{"talos-numeric-version", strings.Replace(talos(""), "version: v1.13.12", "version: 1", 1), true},
		{"talos-installer-shell", strings.Replace(talos(""), "installerRepository: factory.talos.dev/installer", `installerRepository: "$(id)/installer"`, 1), true},
		{"talos-unknown-key", talos("\n    unknown: x"), true},
		{"talos-unknown-mirror-key", talos("\n    registryMirrors:\n      docker.io: {endpoints: [\"https://m.example.org\"], unknown: x}"), true},
		{"talos-mirror-not-object", talos("\n    registryMirrors:\n      docker.io: [\"https://m.example.org\"]"), true},
		{"talos-mirror-endpoint-number", talos("\n    registryMirrors:\n      docker.io: {endpoints: [1]}"), true},
		{"talos-mirror-fallback-string", talos("\n    registryMirrors:\n      docker.io: {skipFallback: \"true\"}"), true},
		{"talos-64-mirrors", talos(manyMirrors(64)), false},
		{"talos-65-mirrors", talos(manyMirrors(65)), true},
		{"talos-32-endpoints", talos(manyEndpoints(32)), false},
		{"talos-33-endpoints", talos(manyEndpoints(33)), true},
		{"talos-128-sysctls", talos(manySysctls(128)), false},
		{"talos-129-sysctls", talos(manySysctls(129)), true},
		{"talos-sysctl-number", talos("\n    sysctls: {vm.max_map_count: 262144}"), true},
		{"talos-unknown-module-key", talos("\n    kernelModules: [{name: nbd, unknown: x}]"), true},
		{"talos-module-without-name", talos("\n    kernelModules: [{parameters: [a=1]}]"), true},
		{"talos-module-name", talos("\n    kernelModules: [{name: \"nbd;id\"}]"), true},
		{"talos-module-parameter", talos("\n    kernelModules: [{name: nbd, parameters: [\"a=$(id)\"]}]"), true},
		{"talos-modules-not-list", talos("\n    kernelModules: {name: nbd}"), true},

		{"kairos-complete", kairos("registry.example.org/kairos"), false},
		{"kairos-port-and-path", kairos("registry.example.org:5000/cozystack/kairos-worker"), false},
		{"kairos-ipv6-host", kairos("\"[2001:db8::1]:5000/kairos\""), false},
		{"kairos-no-config", "\n  bootstrapProvider: kairos\n  infrastructureProvider: kubevirt", true},
		{"kairos-empty", kairos(`""`), true},
		{"kairos-number", kairos("1"), true},
		{"kairos-tag", kairos("registry.example.org/kairos:v1.35.6"), true},
		{"kairos-digest", kairos("registry.example.org/kairos@sha256:1111111111111111111111111111111111111111111111111111111111111111"), true},
		{"kairos-no-path", kairos("kairos"), true},
		{"kairos-uppercase-path", kairos("registry.example.org/Kairos"), true},
		{"kairos-shell", kairos(`"registry.example.org/$(id)"`), true},
		{"kairos-too-long", kairos("registry.example.org/" + strings.Repeat("k", 250)), true},
		{"kairos-unknown-key", "\n  bootstrapProvider: kairos\n  bootstrapConfig: {imageRepository: registry.example.org/kairos, version: v1.35}\n  infrastructureProvider: kubevirt", true},
		{"kairos-is-not-talos", "\n  bootstrapProvider: kairos\n  bootstrapConfig:" + talosConfig + "\n  infrastructureProvider: kubevirt", true},

		{"kubevirt-no-config", talos(""), false},
		{"kubevirt-factory", talos("") + "\n  infrastructureConfig:\n    osImage: {factory: {version: v1.13.12, schematicID: abc, imageFactoryURL: https://f.example.org}}", false},
		{"kubevirt-builtin", talos("") + "\n  infrastructureConfig:\n    osImage: {builtin: {version: v1.13.12, schematicID: abc}}", false},
		{"kubevirt-unknown-key", talos("") + "\n  infrastructureConfig: {templateTags: [a]}", true},
		{"kubevirt-both-sources", talos("") + "\n  infrastructureConfig:\n    osImage: {factory: {}, builtin: {version: v1.13.12, schematicID: abc}}", true},
		{"kubevirt-no-source", talos("") + "\n  infrastructureConfig:\n    osImage: {}", true},
		{"kubevirt-unknown-source", talos("") + "\n  infrastructureConfig:\n    osImage: {http: {}}", true},
		{"kubevirt-unknown-factory-key", talos("") + "\n  infrastructureConfig:\n    osImage: {factory: {url: x}}", true},
		{"kubevirt-builtin-version", talos("") + "\n  infrastructureConfig:\n    osImage: {builtin: {version: v1.13, schematicID: abc}}", true},
		{"kubevirt-builtin-schematic", talos("") + "\n  infrastructureConfig:\n    osImage: {builtin: {version: v1.13.12, schematicID: ABC}}", true},
		{"kubevirt-builtin-unknown-key", talos("") + "\n  infrastructureConfig:\n    osImage: {builtin: {version: v1.13.12, schematicID: abc, url: x}}", true},

		{"proxmox-tags", strings.Replace(talos(""), "kubevirt", "proxmox", 1) + "\n  infrastructureConfig: {templateTags: [talos-v1.13.12]}", false},
		{"proxmox-no-config", strings.Replace(talos(""), "kubevirt", "proxmox", 1), true},
		{"proxmox-no-tags", strings.Replace(talos(""), "kubevirt", "proxmox", 1) + "\n  infrastructureConfig: {templateTags: []}", true},
		{"proxmox-unknown-key", strings.Replace(talos(""), "kubevirt", "proxmox", 1) + "\n  infrastructureConfig: {templateTags: [a], osImage: {}}", true},

		// A policy judges only the provider it names.
		{"other-bootstrap", "\n  bootstrapProvider: example\n  bootstrapConfig: {version: 1, unknown: x}\n  infrastructureProvider: kubevirt", false},
		{"other-infrastructure", strings.Replace(talos(""), "kubevirt", "elsewhere", 1) + "\n  infrastructureConfig: {anything: [1]}", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := create(tc.name, tc.spec)
			if tc.refused != policytest.Refused(err) || (!tc.refused && err != nil) {
				t.Fatalf("refused=%v, want %v: %v", policytest.Refused(err), tc.refused, err)
			}
		})
	}

	t.Run("edit", func(t *testing.T) {
		if _, err := classes.Create(ctx, object(t, class("edited", talos(""))), metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		live, err := classes.Get(ctx, "edited", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		bad := object(t, class("edited", talos("\n    unknown: x")))
		bad.SetResourceVersion(live.GetResourceVersion())
		if _, err := classes.Update(ctx, bad, metav1.UpdateOptions{}); !policytest.Refused(err) {
			t.Fatalf("an edit to an unknown key was not refused: %v", err)
		}
		good := object(t, class("edited", talos("\n    sysctls: {user.max_user_namespaces: \"11255\"}")))
		good.SetResourceVersion(live.GetResourceVersion())
		if _, err := classes.Update(ctx, good, metav1.UpdateOptions{}); err != nil {
			t.Fatalf("a valid edit was refused: %v", err)
		}
	})

	t.Run("platform-classes", func(t *testing.T) {
		for _, template := range []string{"templates/talos-class.yaml", "templates/kairos-class.yaml"} {
			for _, doc := range renderDocuments(t, "../../packages/system/kubernetes-worker-classes", template) {
				if _, err := classes.Create(ctx, doc, metav1.CreateOptions{}); err != nil {
					t.Fatalf("%s: the class the package renders was refused: %v", template, err)
				}
			}
		}
	})

	t.Run("edit-kairos", func(t *testing.T) {
		if _, err := classes.Create(ctx, object(t, class("kairos-edited", kairos("registry.example.org/kairos"))), metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		live, err := classes.Get(ctx, "kairos-edited", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		bad := object(t, class("kairos-edited", kairos("registry.example.org/kairos:v1.35.6")))
		bad.SetResourceVersion(live.GetResourceVersion())
		if _, err := classes.Update(ctx, bad, metav1.UpdateOptions{}); !policytest.Refused(err) {
			t.Fatalf("an edit to a tagged repository was not refused: %v", err)
		}
		good := object(t, class("kairos-edited", kairos("mirror.example.org/kairos")))
		good.SetResourceVersion(live.GetResourceVersion())
		if _, err := classes.Update(ctx, good, metav1.UpdateOptions{}); err != nil {
			t.Fatalf("a valid edit was refused: %v", err)
		}
	})
}
