package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/runtime/schema"
)

func TestWorkerReadKindsRegistered(t *testing.T) {
	scheme, err := workerScheme()
	if err != nil {
		t.Fatal(err)
	}
	for _, gvk := range []schema.GroupVersionKind{
		{Version: "v1", Kind: "Secret"},
		{Version: "v1", Kind: "ConfigMap"},
		{Group: "cozystack.io", Version: "v1alpha1", Kind: "Package"},
		{Group: "cozystack.io", Version: "v1alpha1", Kind: "PackageSource"},
		{Group: "source.toolkit.fluxcd.io", Version: "v1", Kind: "ExternalArtifact"},
		{Group: "source.extensions.fluxcd.io", Version: "v1beta1", Kind: "ArtifactGenerator"},
	} {
		if _, err := scheme.New(gvk); err != nil {
			t.Error(err)
		}
	}
}

func TestOptions(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*options)
		want   bool
	}{
		{"defaults", func(*options) {}, true},
		{"a custom default", func(o *options) { o.defaultClasses = defaultClasses{"kubevirt": "hoster-default"} }, true},
		{"a default per substrate", func(o *options) { o.defaultClasses = defaultClasses{"kubevirt": "talos", "proxmox": "acme-proxmox"} }, true},
		{"no defaults", func(o *options) { o.defaultClasses = defaultClasses{} }, true},
		{"empty default", func(o *options) { o.defaultClasses = defaultClasses{"kubevirt": ""} }, false},
		{"invalid default", func(o *options) { o.defaultClasses = defaultClasses{"kubevirt": "Bad/Class"} }, false},
		{"empty substrate", func(o *options) { o.defaultClasses = defaultClasses{"": "talos"} }, false},
		{"invalid substrate", func(o *options) { o.defaultClasses = defaultClasses{"Bad.Site": "talos"} }, false},
		{"empty TLS directory", func(o *options) { o.certDir = "" }, false},
		{"invalid port", func(o *options) { o.port = 0 }, false},
		{"port above the range", func(o *options) { o.port = 65536 }, false},
		{"highest port", func(o *options) { o.port = 65535 }, true},
		{"both cleanup names", func(o *options) { o.removeMutating, o.removeValidating = "m", "v" }, true},
		{"only the mutating cleanup name", func(o *options) { o.removeMutating = "m" }, false},
		{"only the validating cleanup name", func(o *options) { o.removeValidating = "v" }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := defaultOptions()
			tc.mutate(&o)
			if err := o.validate(); (err == nil) != tc.want {
				t.Fatalf("validation=%v want valid=%v", err, tc.want)
			}
		})
	}
}

// The chart passes the defaults as one JSON object; the chart's values are
// their only source.
func TestDefaultClassesFlag(t *testing.T) {
	if got := defaultOptions().defaultClasses; len(got) != 0 {
		t.Fatalf("defaults without the flag %v", got)
	}
	o := defaultOptions()
	flags := flag.NewFlagSet("test", flag.ContinueOnError)
	flags.Var(&o.defaultClasses, "default-worker-classes", "")
	if err := flags.Parse([]string{`--default-worker-classes={"proxmox":"acme-proxmox"}`}); err != nil {
		t.Fatal(err)
	}
	if len(o.defaultClasses) != 1 || o.defaultClasses["proxmox"] != "acme-proxmox" {
		t.Fatalf("parsed %v, want only the proxmox default", o.defaultClasses)
	}
	for _, bad := range []string{`"talos"`, `{"kubevirt":1}`, `not json`} {
		if err := flags.Parse([]string{"--default-worker-classes=" + bad}); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
}

// The chart mounts the platform settings as a file; a value past the 128 KiB
// limit of one command-line argument has to start the controller too.
func TestPlatformTalosIsReadFromAFile(t *testing.T) {
	if platform, err := readPlatformTalos(""); err != nil || platform != nil {
		t.Fatalf("no file: %v, %v", platform, err)
	}
	ca := strings.Repeat("A", 200<<10)
	path := filepath.Join(t.TempDir(), "talos.json")
	if err := os.WriteFile(path, []byte(`{"imageFactoryCA":"`+ca+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	platform, err := readPlatformTalos(path)
	if err != nil || platform["imageFactoryCA"] != ca {
		t.Fatalf("read %d bytes, err %v", len(fmt.Sprint(platform["imageFactoryCA"])), err)
	}
	if err = os.WriteFile(path, []byte(`not json`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = readPlatformTalos(path); err == nil {
		t.Fatal("malformed settings accepted")
	}
}
