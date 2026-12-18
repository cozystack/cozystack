package config

import (
	"encoding/json"
	"errors"
	workers "github.com/cozystack/cozystack/api/workers/v1alpha1"
	"os"
	"reflect"
	"sigs.k8s.io/yaml"
	"strings"
	"testing"
)

func TestResolutionCorpus(t *testing.T) {
	raw, err := os.ReadFile("testdata/resolution.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Name             string                   `json:"name"`
		Class            *workers.WorkerClassSpec `json:"class"`
		Pool             map[string]any           `json:"pool"`
		Version          string                   `json:"version"`
		SchematicID      string                   `json:"schematicID"`
		Source           string                   `json:"source"`
		Modules          []string                 `json:"modules"`
		Mirrors          map[string]any           `json:"mirrors"`
		ImageFactoryCA   *string                  `json:"imageFactoryCA"`
		ImageFactoryURL  *string                  `json:"imageFactoryURL"`
		Installer        *string                  `json:"installerRepository"`
		ModuleParameters map[string][]string      `json:"moduleParameters"`
		Error            string                   `json:"error"`
	}
	if err = json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	for _, tc := range cases {
		t.Run(tc.Name, func(t *testing.T) {
			got, err := Resolve(tc.Class, tc.Pool)
			if tc.Error != "" {
				if err == nil || !strings.Contains(err.Error(), tc.Error) {
					t.Fatalf("error=%v, want %q", err, tc.Error)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got.TalosVersion != tc.Version || got.SchematicID != tc.SchematicID || got.Source != tc.Source {
				t.Fatalf("resolution=%+v, want version=%q schematic=%q source=%q", got, tc.Version, tc.SchematicID, tc.Source)
			}
			names := []string{}
			for _, m := range got.KernelModules {
				names = append(names, m.Name)
			}
			if !reflect.DeepEqual(names, tc.Modules) {
				t.Fatalf("modules=%v want %v", names, tc.Modules)
			}
			if tc.ModuleParameters != nil {
				gotParameters := map[string][]string{}
				for _, m := range got.KernelModules {
					if len(m.Parameters) > 0 {
						gotParameters[m.Name] = m.Parameters
					}
				}
				if !reflect.DeepEqual(gotParameters, tc.ModuleParameters) {
					t.Fatalf("module parameters=%v want %v", gotParameters, tc.ModuleParameters)
				}
			}
			if tc.ImageFactoryURL != nil && got.Talos["imageFactoryURL"] != *tc.ImageFactoryURL {
				t.Fatalf("imageFactoryURL=%v want %q", got.Talos["imageFactoryURL"], *tc.ImageFactoryURL)
			}
			if tc.Installer != nil && got.Talos["installerRepository"] != *tc.Installer {
				t.Fatalf("installerRepository=%v want %q", got.Talos["installerRepository"], *tc.Installer)
			}
			if tc.ImageFactoryCA != nil && got.Talos["imageFactoryCA"] != *tc.ImageFactoryCA {
				t.Fatalf("imageFactoryCA=%v want %q", got.Talos["imageFactoryCA"], *tc.ImageFactoryCA)
			}
			if tc.Mirrors != nil && !reflect.DeepEqual(got.Talos["registryMirrors"], tc.Mirrors) {
				t.Fatalf("mirrors=%v want %v", got.Talos["registryMirrors"], tc.Mirrors)
			}
		})
	}
}

// A WorkerClass is the whole OS profile of its pools: a pool with a class
// carries no OS key, and an empty value is refused like any other, since the
// key's presence is the choice.
func TestAPoolWithAClassCarriesNoOSKey(t *testing.T) {
	class := fullClass()
	for _, tc := range []struct {
		name string
		pool map[string]any
		key  string
	}{
		{"talos", map[string]any{"talos": map[string]any{"version": "v1.13.6"}}, "talos"},
		{"an empty talos", map[string]any{"talos": map[string]any{}}, "talos"},
		{"a null talos", map[string]any{"talos": nil}, "talos"},
		{"kernelModules", map[string]any{"kernelModules": []any{map[string]any{"name": "dm_crypt"}}}, "kernelModules"},
		{"empty kernelModules", map[string]any{"kernelModules": []any{}}, "kernelModules"},
		{"osImage", map[string]any{"osImage": map[string]any{"factory": map[string]any{}}}, "osImage"},
		{"an empty osImage", map[string]any{"osImage": map[string]any{}}, "osImage"},
		{"proxmox.templateTags", map[string]any{"substrate": "proxmox", "proxmox": map[string]any{"templateTags": []any{"talos-v1.13.12"}}}, "proxmox.templateTags"},
		{"empty proxmox.templateTags", map[string]any{"proxmox": map[string]any{"templateTags": []any{}}}, "proxmox.templateTags"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.pool[ClassField] = "custom"
			_, err := Resolve(class, tc.pool)
			var own PoolError
			if !errors.As(err, &own) || !strings.Contains(err.Error(), tc.key+" is set by the WorkerClass") {
				t.Fatalf("err = %v, want a PoolError naming %s", err, tc.key)
			}
		})
	}
	// Proxmox settings other than the template stay the pool's.
	if _, err := Resolve(proxmoxClass(), map[string]any{ClassField: "custom", "substrate": "proxmox", "proxmox": map[string]any{"storage": "local-lvm"}}); err != nil {
		t.Fatalf("a pool's own proxmox.storage was refused: %v", err)
	}
}

// Every Talos setting comes from the class, and a setting the class omits is
// empty rather than the chart's policy default, so a chart upgrade cannot
// change the Talos settings a classed pool resolves to.
func TestAClassIsTheWholeTalosConfiguration(t *testing.T) {
	class := fullClass()
	got, err := Resolve(class, map[string]any{ClassField: "custom", "version": "v1.35"})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"version":             "v1.13.9",
		"schematicID":         "class123",
		"imageFactoryURL":     "https://factory.example.com",
		"imageFactoryCA":      "",
		"installerRepository": "registry.example.com/installer",
		"registryMirrors":     map[string]any{},
		"sysctls":             map[string]any{},
	}
	if !reflect.DeepEqual(got.Talos, want) {
		t.Fatalf("talos = %#v, want %#v", got.Talos, want)
	}
	if got.TalosVersion != "v1.13.9" || got.SchematicID != "class123" || got.FactoryURL != "https://factory.example.com" || got.Source != "factory" {
		t.Fatalf("resolution = %+v", got)
	}
	class.Talos.Sysctls = map[string]string{"user.max_user_namespaces": "11255"}
	class.Talos.RegistryMirrors = map[string]workers.RegistryMirror{"docker.io": {Endpoints: &[]string{"https://mirror.example.com"}}}
	got, err = Resolve(class, map[string]any{ClassField: "custom", "version": "v1.35"})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Talos["sysctls"], map[string]any{"user.max_user_namespaces": "11255"}) {
		t.Fatalf("sysctls = %#v", got.Talos["sysctls"])
	}
	if !reflect.DeepEqual(got.Talos["registryMirrors"], map[string]any{"docker.io": map[string]any{"endpoints": []any{"https://mirror.example.com"}}}) {
		t.Fatalf("registryMirrors = %#v", got.Talos["registryMirrors"])
	}
}

// A class without kernel modules keeps the automatic NVIDIA rule for a pool
// with an NVIDIA GPU, so pools that differ only in their GPUs share a class;
// a class's own list, empty included, replaces the rule.
func TestTheNVIDIARuleAppliesOnlyWhenTheClassSetsNoModules(t *testing.T) {
	pool := map[string]any{ClassField: "custom", "version": "v1.35", "gpus": []any{map[string]any{"name": "nvidia.com/GA102GL_A10"}}}
	got, err := Resolve(fullClass(), pool)
	if err != nil {
		t.Fatal(err)
	}
	if names := moduleNames(got); !reflect.DeepEqual(names, []string{"nvidia", "nvidia_uvm", "nvidia_drm", "nvidia_modeset"}) {
		t.Fatalf("modules = %v", names)
	}
	none := fullClass()
	none.KernelModules = &[]workers.KernelModule{}
	if got, err = Resolve(none, pool); err != nil || len(got.KernelModules) != 0 {
		t.Fatalf("an empty class list: modules = %v, err = %v", got, err)
	}
	own := fullClass()
	own.KernelModules = &[]workers.KernelModule{{Name: "dm_crypt"}}
	if got, err = Resolve(own, pool); err != nil || !reflect.DeepEqual(moduleNames(got), []string{"dm_crypt"}) {
		t.Fatalf("a class list: modules = %v, err = %v", got, err)
	}
}

// Proxmox workers boot the template the class names.
func TestAProxmoxPoolTakesTheClassTemplate(t *testing.T) {
	got, err := Resolve(proxmoxClass(), map[string]any{ClassField: "custom", "version": "v1.35", "substrate": "proxmox"})
	if err != nil {
		t.Fatal(err)
	}
	if got.Source != "proxmox" || !reflect.DeepEqual(got.TemplateTags, []string{"talos-v1.13.9"}) {
		t.Fatalf("resolution = %+v", got)
	}
	if _, err = Resolve(fullClass(), map[string]any{ClassField: "custom", "substrate": "proxmox"}); err == nil || !strings.Contains(err.Error(), "needs a WorkerClass with substrates.proxmox.templateTags") {
		t.Fatalf("a class without a template: err = %v", err)
	}
}

// A class is checked like the settings it replaces, and a refusal names the
// class, not the pool.
func TestAnInvalidClassIsRefusedAsTheClass(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*workers.WorkerClassSpec)
		pool map[string]any
		want string
	}{
		{"a schematic", func(c *workers.WorkerClassSpec) { c.Talos.SchematicID = "Bad_ID" }, nil, `talos.schematicID "Bad_ID" is invalid`},
		{"a factory URL", func(c *workers.WorkerClassSpec) { c.Talos.ImageFactoryURL = "ftp://factory.example.com" }, nil, "must be an HTTP(S) URL"},
		{"an installer repository", func(c *workers.WorkerClassSpec) { c.Talos.InstallerRepository = "registry.example.com/$(id)" }, nil, `talos.installerRepository "registry.example.com/$(id)" is not an OCI repository`},
		{"an installer repository on Proxmox", func(c *workers.WorkerClassSpec) {
			c.Talos.InstallerRepository = "registry.example.com/installer;id"
			c.Substrates = &workers.Substrates{Proxmox: &workers.ProxmoxSource{TemplateTags: []string{"talos-v1.13.9"}}}
		}, map[string]any{"substrate": "proxmox"}, `talos.installerRepository "registry.example.com/installer;id" is not an OCI repository`},
		{"a module name", func(c *workers.WorkerClassSpec) { c.KernelModules = &[]workers.KernelModule{{Name: "bad name"}} }, nil, `invalid kernelModules name "bad name"`},
		{"a Proxmox template for another Talos release", func(c *workers.WorkerClassSpec) {
			c.Substrates = &workers.Substrates{Proxmox: &workers.ProxmoxSource{TemplateTags: []string{"talos-v1.13.6"}}}
		}, map[string]any{"substrate": "proxmox"}, `selects a template tagged "talos-v1.13.6", but talos.version is "v1.13.9"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			class := fullClass()
			tc.edit(class)
			pool := map[string]any{ClassField: "custom", "version": "v1.35"}
			for k, v := range tc.pool {
				pool[k] = v
			}
			_, err := Resolve(class, pool)
			var own PoolError
			if err == nil || errors.As(err, &own) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want a class error containing %q", err, tc.want)
			}
		})
	}
}

func fullClass() *workers.WorkerClassSpec {
	return &workers.WorkerClassSpec{Bootstrap: workers.BootstrapTalos, Talos: &workers.TalosSettings{
		Version:             "v1.13.9",
		SchematicID:         "class123",
		ImageFactoryURL:     "https://factory.example.com",
		InstallerRepository: "registry.example.com/installer",
	}}
}

func proxmoxClass() *workers.WorkerClassSpec {
	class := fullClass()
	class.Substrates = &workers.Substrates{Proxmox: &workers.ProxmoxSource{TemplateTags: []string{"talos-v1.13.9"}}}
	return class
}

func moduleNames(r *Resolved) []string {
	names := []string{}
	for _, m := range r.KernelModules {
		names = append(names, m.Name)
	}
	return names
}

func TestResolveRefusesWhatTheChartCannotRender(t *testing.T) {
	unsupported := fullClass()
	unsupported.Talos.Version = "v1.13.6"
	classed := map[string]any{"workerClassName": "custom"}
	with := func(base map[string]any, k string, v any) map[string]any {
		out := map[string]any{k: v}
		for key, val := range base {
			out[key] = val
		}
		return out
	}
	for _, tc := range []struct {
		name  string
		class *workers.WorkerClassSpec
		pool  map[string]any
		want  string
	}{
		{"a Talos release that does not support the pool's Kubernetes", unsupported, with(classed, "version", "v1.30"), "talos.version v1.13.6 does not support Kubernetes v1.30"},
		{"a version without the v prefix", fullClass(), with(classed, "version", "1.35"), `version "1.35" must be a Kubernetes minor`},
		{"a patch version", fullClass(), with(classed, "version", "v1.35.0"), `version "v1.35.0" must be a Kubernetes minor`},
		{"an unknown bootstrap", &workers.WorkerClassSpec{Bootstrap: "flatcar"}, classed, `unsupported bootstrap "flatcar"`},
		{"an unknown substrate", fullClass(), with(classed, "substrate", "vsphere"), `unsupported substrate "vsphere"`},
		{"a Proxmox pool whose class has no template", fullClass(), with(classed, "substrate", "proxmox"), "substrate proxmox needs a WorkerClass with substrates.proxmox.templateTags"},
		{"a null kernelModules", nil, map[string]any{"kernelModules": nil}, "kernelModules: got null, want array"},
		{"an osImage on Proxmox", nil, map[string]any{"substrate": "proxmox", "osImage": map[string]any{"factory": map[string]any{"version": "v1.12.6"}}, "proxmox": map[string]any{"templateTags": []any{"template"}}}, "osImage is not a Proxmox source"},
		{"Proxmox without template tags", nil, map[string]any{"substrate": "proxmox", "proxmox": map[string]any{"templateTags": []any{}}}, "proxmox.templateTags must not be empty"},
		{"a null osImage.builtin", nil, map[string]any{"osImage": map[string]any{"builtin": nil}}, "osImage.builtin: got null, want object"},
		{"a null osImage.factory", nil, map[string]any{"osImage": map[string]any{"factory": nil}}, "osImage.factory: got null, want object"},
		{"a null osImage.factory.version", nil, map[string]any{"osImage": map[string]any{"factory": map[string]any{"version": nil}}}, "osImage.factory.version: got null, want string"},
		{"a null osImage.factory.schematicID", nil, map[string]any{"osImage": map[string]any{"factory": map[string]any{"schematicID": nil}}}, "osImage.factory.schematicID: got null, want string"},
		{"a null osImage.factory.imageFactoryURL", nil, map[string]any{"osImage": map[string]any{"factory": map[string]any{"imageFactoryURL": nil}}}, "osImage.factory.imageFactoryURL: got null, want string"},
		{"a null osImage.builtin.version", nil, map[string]any{"osImage": map[string]any{"builtin": map[string]any{"version": nil}}}, "osImage.builtin.version: got null, want string"},
		{"a null osImage.builtin.schematicID", nil, map[string]any{"osImage": map[string]any{"builtin": map[string]any{"schematicID": nil}}}, "osImage.builtin.schematicID: got null, want string"},
		{"a null talos.version", nil, map[string]any{"talos": map[string]any{"version": nil}}, "talos.version: got null, want string"},
		{"a null talos.schematicID", nil, map[string]any{"talos": map[string]any{"schematicID": nil}}, "talos.schematicID: got null, want string"},
		{"a null talos.imageFactoryURL", nil, map[string]any{"talos": map[string]any{"imageFactoryURL": nil}}, "talos.imageFactoryURL: got null, want string"},
		{"a null talos.installerRepository", nil, map[string]any{"talos": map[string]any{"installerRepository": nil}}, "talos.installerRepository: got null, want string"},
		{"an installer repository with shell syntax", nil, map[string]any{"talos": map[string]any{"installerRepository": "reg$(id)`x`/installer"}}, "talos.installerRepository \"reg$(id)`x`/installer\" is not an OCI repository"},
		{"Proxmox template tags that are not a list", nil, map[string]any{"substrate": "proxmox", "proxmox": map[string]any{"templateTags": "template"}}, "proxmox.templateTags: must be a string list"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Resolve(tc.class, tc.pool)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

// Every path the typed Go client writes as null (listed by that module's own
// test) resolves exactly as if it were absent on a pool without a class. A
// pool with a class may carry none of these keys, null or not.
func TestTypedClientNullsResolveAsUnset(t *testing.T) {
	raw, err := os.ReadFile("../../../api/apps/v1alpha1/kubernetesnodes/testdata/null-paths.json")
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	if err = json.Unmarshal(raw, &paths); err != nil {
		t.Fatal(err)
	}
	for _, p := range paths {
		want, err := Resolve(nil, map[string]any{})
		if err != nil {
			t.Fatalf("%s without the null: %v", p, err)
		}
		pool := map[string]any{}
		node := pool
		parts := strings.Split(p, ".")
		for _, part := range parts[:len(parts)-1] {
			next := map[string]any{}
			node[part] = next
			node = next
		}
		node[parts[len(parts)-1]] = nil
		got, err := Resolve(nil, pool)
		if err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s resolved %+v, want %+v", p, got, want)
		}
	}
}

// A pool stored before WorkerClass may carry imageFactoryCA: null; it takes
// the empty default, as it did then.
func TestStoredNullImageFactoryCAIsTheEmptyDefault(t *testing.T) {
	got, err := Resolve(nil, map[string]any{"talos": map[string]any{"imageFactoryCA": nil}})
	if err != nil {
		t.Fatal(err)
	}
	if ca := got.Talos["imageFactoryCA"]; ca != "" {
		t.Fatalf("imageFactoryCA %#v, want the empty string", ca)
	}
}

// A pool stored with osImage: null or proxmox.templateTags: null before
// WorkerClass rendered, since Helm dropped the null against the chart
// default; it still resolves as if unset.
func TestStoredNullOSImageAndTemplateTagsResolveAsUnset(t *testing.T) {
	for _, tc := range []struct {
		name string
		pool map[string]any
		key  string
		null any
	}{
		{"osImage on kubevirt", map[string]any{}, "osImage", nil},
		{"osImage on proxmox", map[string]any{"substrate": "proxmox", "proxmox": map[string]any{"templateTags": []any{"talos-worker"}}}, "osImage", nil},
		{"templateTags on kubevirt", map[string]any{}, "proxmox", map[string]any{"templateTags": nil}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want, err := Resolve(nil, tc.pool)
			if err != nil {
				t.Fatal(err)
			}
			tc.pool[tc.key] = tc.null
			got, err := Resolve(nil, tc.pool)
			if err != nil {
				t.Fatalf("with a stored null: %v", err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("with a stored null resolved %+v, want %+v", got, want)
			}
		})
	}
}

func TestResourceDescriptorTracksGeneratedApplication(t *testing.T) {
	raw, err := os.ReadFile("../../../packages/system/kubernetes-nodes-rd/cozyrds/kubernetes-nodes.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var definition struct {
		Spec struct{ Application struct{ Kind, Plural string } }
	}
	if err = yaml.Unmarshal(raw, &definition); err != nil {
		t.Fatal(err)
	}
	descriptor := PoolResource()
	if descriptor.Kind != definition.Spec.Application.Kind || descriptor.Resource != definition.Spec.Application.Plural {
		t.Fatalf("stale resource descriptor: %+v vs %v", descriptor, definition.Spec.Application)
	}
}

// The worker-classes chart ships its own copy of the descriptor; a copy that
// differs from the one embedded here would make the two match different
// resources.
func TestChartPoolResourceEqualsTheEmbeddedDescriptor(t *testing.T) {
	raw, err := os.ReadFile("../../../packages/system/kubernetes-worker-classes/files/pool-resource.json")
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != string(resourceJSON) {
		t.Fatalf("packages/system/kubernetes-worker-classes/files/pool-resource.json differs from resource.json; run make -C packages/apps/kubernetes-nodes generate")
	}
}

// Talos runs no SSH server, on a pool with a class or without one; a key is
// a single line in either family.
func TestSSHKeysAreRefusedOnTalos(t *testing.T) {
	for _, class := range []*workers.WorkerClassSpec{nil, fullClass()} {
		_, err := Resolve(class, map[string]any{ClassField: "custom", "sshKeys": []any{"ssh-ed25519 AAAA"}})
		var pool PoolError
		if err == nil || !strings.Contains(err.Error(), "Talos has no SSH server") || !errors.As(err, &pool) {
			t.Fatalf("class %v: err = %v", class != nil, err)
		}
	}
	if _, err := Resolve(nil, map[string]any{"sshKeys": []any{"ssh-ed25519 AAAA\nssh-ed25519 BBBB"}}); err == nil || !strings.Contains(err.Error(), "a key must be a single non-empty line") {
		t.Fatalf("a multi-line key: err = %v", err)
	}
	if _, err := Resolve(nil, map[string]any{"sshKeys": "ssh-ed25519 AAAA"}); err == nil || !strings.HasPrefix(err.Error(), "sshKeys: ") {
		t.Fatalf("keys that are not a list: err = %v", err)
	}
}
