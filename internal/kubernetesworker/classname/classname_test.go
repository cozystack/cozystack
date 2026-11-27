package classname

import (
	"testing"

	workers "github.com/cozystack/cozystack/api/workers/v1alpha1"
)

func platformTalos() workers.WorkerClassSpec {
	mirrors := []string{"https://registry.example.com"}
	return workers.WorkerClassSpec{Bootstrap: workers.BootstrapTalos, Talos: workers.TalosSettings{
		Version:             "v1.13.12",
		SchematicID:         "ce4c980550dd2ab1b17bbf2b08801c7eb59418eafe8f279833297925d67c7515",
		ImageFactoryURL:     "https://factory.example.com",
		InstallerRepository: "registry.example.com/installer",
		RegistryMirrors:     map[string]workers.RegistryMirror{"ghcr.io": {Endpoints: &mirrors}},
	}}
}

// Names already given to classes must not change: a different hash for the
// same spec would make the controller create a second class for it.
func TestHashIsStable(t *testing.T) {
	got, err := Hash(platformTalos())
	if err != nil {
		t.Fatal(err)
	}
	if got != "87da041c" {
		t.Fatalf("Hash = %s", got)
	}
}

func TestEmptyMembersDoNotChangeTheName(t *testing.T) {
	bare := platformTalos()
	padded := platformTalos()
	padded.Talos.ImageFactoryCA = ""
	padded.Talos.Sysctls = map[string]string{}
	a, _ := Hash(bare)
	b, _ := Hash(padded)
	if a != b {
		t.Fatalf("empty members changed the name: %s != %s", a, b)
	}
}

func TestEveryDifferenceChangesTheName(t *testing.T) {
	base, _ := Hash(platformTalos())
	for name, edit := range map[string]func(*workers.WorkerClassSpec){
		"release":       func(s *workers.WorkerClassSpec) { s.Talos.Version = "v1.13.11" },
		"sysctl":        func(s *workers.WorkerClassSpec) { s.Talos.Sysctls = map[string]string{"a": "1"} },
		"empty modules": func(s *workers.WorkerClassSpec) { s.KernelModules = &[]workers.KernelModule{} },
		"template": func(s *workers.WorkerClassSpec) {
			s.Substrates = &workers.Substrates{Proxmox: &workers.ProxmoxSource{TemplateTags: []string{"talos-v1.13.12"}}}
		},
	} {
		spec := platformTalos()
		edit(&spec)
		if got, _ := Hash(spec); got == base {
			t.Errorf("%s: name unchanged", name)
		}
	}
}
