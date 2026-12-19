package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	workers "github.com/cozystack/cozystack/api/workers/v1alpha1"
)

func kairosClass(release string) *workers.WorkerClassSpec {
	return &workers.WorkerClassSpec{Bootstrap: workers.BootstrapKairos, Image: &workers.WorkerImage{
		KubernetesVersion: release,
		Reference:         "registry.example.com/kairos/worker@sha256:1111111111111111111111111111111111111111111111111111111111111111",
	}}
}

func TestAKairosPoolTakesItsReleaseFromTheClass(t *testing.T) {
	for _, pool := range []map[string]any{
		{ClassField: "acme-kairos", "version": "v1.35"},
		{ClassField: "acme-kairos", "version": "v1.35", "sshKeys": []any{"ssh-ed25519 AAAA one"}, "gpus": []any{}, "substrate": "kubevirt"},
	} {
		got, err := Resolve(kairosClass("v1.35.2"), pool)
		if err != nil {
			t.Fatalf("pool %v: %v", pool, err)
		}
		if got.Bootstrap != workers.BootstrapKairos || got.Source != "kairos" || got.KubernetesVersion != "v1.35.2" || got.Talos != nil || len(got.KernelModules) != 0 || len(got.OSImage) != 0 {
			t.Fatalf("pool %v resolved %+v", pool, got)
		}
	}
}

func TestAKairosPoolRefusesWhatItsWorkersCannotRun(t *testing.T) {
	for _, tc := range []struct {
		name    string
		release string
		pool    map[string]any
		want    string
	}{
		{"two SSH keys", "v1.35.2", map[string]any{"sshKeys": []any{"ssh-ed25519 AAAA one", "ssh-ed25519 AAAA two"}}, "a Kairos worker authorizes a single key, got 2"},
		{"a multi-line SSH key", "v1.35.2", map[string]any{"sshKeys": []any{"ssh-ed25519 AAAA\nrm"}}, "a key must be a single non-empty line"},
		{"a GPU", "v1.35.2", map[string]any{"gpus": []any{map[string]any{"name": "nvidia.com/GA102GL_A10"}}}, "Kairos workers have no NVIDIA driver path"},
		{"the Proxmox substrate on a class without a template", "v1.35.2", map[string]any{"substrate": "proxmox"}, "substrate proxmox needs a WorkerClass with substrates.proxmox.templateTags"},
		{"an unknown substrate", "v1.35.2", map[string]any{"substrate": "vsphere"}, `requires substrate kubevirt or proxmox, not "vsphere"`},
		{"an image of another minor", "v1.34.3", map[string]any{"version": "v1.35"}, "image.kubernetesVersion v1.34.3 is not a release of the pool's version v1.35"},
		{"a pool below the Kairos minimum on a class above it", "v1.35.2", map[string]any{"version": "v1.34"}, "version v1.34: Kairos workers need Kubernetes v1.35 or later; raise the pool's version"},
		{"an image whose minor is a prefix of the pool's", "v1.3.2", map[string]any{"version": "v1.35"}, "is not a release of the pool's version v1.35"},
		{"an image below the Kairos minimum", "v1.34.3", map[string]any{"version": "v1.34"}, "version v1.34: Kairos workers need Kubernetes v1.35 or later"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := map[string]any{ClassField: "acme-kairos", "version": "v1.35"}
			for k, v := range tc.pool {
				pool[k] = v
			}
			if _, err := Resolve(kairosClass(tc.release), pool); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestAKairosPoolCarriesNoOSKey(t *testing.T) {
	for key, value := range map[string]any{"talos": map[string]any{}, "kernelModules": []any{}, "osImage": map[string]any{}, "proxmox": map[string]any{"templateTags": []any{}}} {
		_, err := Resolve(kairosClass("v1.35.2"), map[string]any{ClassField: "acme-kairos", "version": "v1.35", key: value})
		var own PoolError
		if !errors.As(err, &own) || !strings.Contains(err.Error(), "is set by the WorkerClass and cannot be set on a pool") {
			t.Fatalf("%s: err = %v", key, err)
		}
	}
}

func TestAClassMissingItsFamilySettingsIsRefused(t *testing.T) {
	pool := map[string]any{ClassField: "custom", "version": "v1.35"}
	if _, err := Resolve(&workers.WorkerClassSpec{Bootstrap: workers.BootstrapKairos}, pool); err == nil || !strings.Contains(err.Error(), "bootstrap kairos needs an image") {
		t.Fatalf("kairos without image: %v", err)
	}
	if _, err := Resolve(&workers.WorkerClassSpec{Bootstrap: workers.BootstrapTalos}, pool); err == nil || !strings.Contains(err.Error(), "bootstrap talos needs talos settings") {
		t.Fatalf("talos without settings: %v", err)
	}
}

// The platform publishes no Kairos class, so "kairos" is not an alias the
// mutator replaces; admission refuses it by name.
func TestKairosIsNotAnAlias(t *testing.T) {
	for name, want := range map[string]bool{"talos": true, "kairos": false, "acme-kairos": false, "": false} {
		if Alias(name) != want {
			t.Errorf("Alias(%q) = %v", name, !want)
		}
	}
}

func TestMinorsCompareNumerically(t *testing.T) {
	for _, tc := range []struct {
		version, minimum string
		want             bool
	}{
		{"v1.35", "v1.35", true},
		{"v1.100", "v1.35", true},
		{"v2.0", "v1.35", true},
		{"v1.9", "v1.35", false},
		{"v1.34", "v1.35", false},
		{"v1.35", "", false},
	} {
		if got := minorAtLeast(tc.version, tc.minimum); got != tc.want {
			t.Errorf("minorAtLeast(%q, %q) = %v", tc.version, tc.minimum, got)
		}
	}
}

func TestTheKairosMinimumIsAMinor(t *testing.T) {
	var defaults kairosDefaults
	if err := json.Unmarshal(kairosJSON, &defaults); err != nil {
		t.Fatal(err)
	}
	if !minorVersion.MatchString(defaults.MinimumKubernetesMinor) {
		t.Fatalf("kairosMinimumKubernetesMinor = %q", defaults.MinimumKubernetesMinor)
	}
}

// The migration waits for the defaults digest a pool was rendered with, so a
// Kairos setting in the digested file would hold every Talos pool back.
func TestTheDigestedDefaultsCarryNoKairosSetting(t *testing.T) {
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(defaultsJSON, &keys); err != nil {
		t.Fatal(err)
	}
	for key := range keys {
		if strings.HasPrefix(strings.ToLower(key), "kairos") {
			t.Fatalf("defaults.json carries %s", key)
		}
	}
}

// The chart reads the Kairos minimum from its copy of kairos.json.
func TestTheChartCopyOfTheKairosDefaultsIsCurrent(t *testing.T) {
	chart, err := os.ReadFile("../../../packages/apps/kubernetes-nodes/files/kairos-defaults.json")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(chart, kairosJSON) {
		t.Fatal("packages/apps/kubernetes-nodes/files/kairos-defaults.json differs from kairos.json; run hack/update-codegen.sh")
	}
}

func TestAKairosPoolOnProxmoxClonesTheClassTemplate(t *testing.T) {
	class := kairosClass("v1.35.2")
	class.Substrates = &workers.Substrates{Proxmox: &workers.ProxmoxSource{TemplateTags: []string{"kairos-worker-v1.35"}}}
	got, err := Resolve(class, map[string]any{ClassField: "acme-kairos", "version": "v1.35", "substrate": "proxmox"})
	if err != nil {
		t.Fatal(err)
	}
	if got.Bootstrap != workers.BootstrapKairos || got.KubernetesVersion != "v1.35.2" || !slices.Equal(got.TemplateTags, []string{"kairos-worker-v1.35"}) {
		t.Fatalf("resolved %+v", got)
	}
}
