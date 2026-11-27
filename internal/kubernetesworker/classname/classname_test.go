package classname

import (
	"encoding/json"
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

// The hash is a contract between controller versions: a new spec field
// without omitempty would appear here as a zero value and rename every
// generated class.
func TestTheCanonicalSpecIsPinned(t *testing.T) {
	raw, err := json.Marshal(platformTalos())
	if err != nil {
		t.Fatal(err)
	}
	var tree any
	if err = json.Unmarshal(raw, &tree); err != nil {
		t.Fatal(err)
	}
	canonical, _ := json.Marshal(tree)
	want := `{"bootstrap":"talos","talos":{"imageFactoryURL":"https://factory.example.com","installerRepository":"registry.example.com/installer","registryMirrors":{"ghcr.io":{"endpoints":["https://registry.example.com"]}},"schematicID":"ce4c980550dd2ab1b17bbf2b08801c7eb59418eafe8f279833297925d67c7515","version":"v1.13.12"}}`
	if string(canonical) != want {
		t.Fatalf("canonical spec changed:\n got %s\nwant %s", canonical, want)
	}
}

// Names already given to classes must not change: a different hash for the
// same spec would make the controller create a second class for it.
func TestHashIsStable(t *testing.T) {
	got, err := Hash(platformTalos())
	if err != nil {
		t.Fatal(err)
	}
	if got != "87da041c87bc568fe9bd2e206ce6e1e3dbdca822" {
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

func TestMeaningfulEmptyValuesChangeTheName(t *testing.T) {
	base := platformTalos()
	for name, edit := range map[string]func(*workers.WorkerClassSpec){
		"empty factory discriminator": func(s *workers.WorkerClassSpec) {
			s.Substrates = &workers.Substrates{KubeVirt: &workers.KubeVirtSource{OSImage: &workers.TalosImageSource{Factory: &workers.FactorySource{}}}}
		},
		"empty sysctl": func(s *workers.WorkerClassSpec) {
			s.Talos.Sysctls = map[string]string{"net.ipv4.ip_local_reserved_ports": ""}
		},
		"zero sysctl": func(s *workers.WorkerClassSpec) {
			s.Talos.Sysctls = map[string]string{"net.ipv4.ip_local_reserved_ports": "0"}
		},
		"explicit false": func(s *workers.WorkerClassSpec) {
			value := false
			mirror := s.Talos.RegistryMirrors["ghcr.io"]
			mirror.SkipFallback = &value
			s.Talos.RegistryMirrors["ghcr.io"] = mirror
		},
	} {
		t.Run(name, func(t *testing.T) {
			a, err := Hash(base)
			if err != nil {
				t.Fatal(err)
			}
			changed := base.DeepCopy()
			edit(changed)
			b, err := Hash(*changed)
			if err != nil {
				t.Fatal(err)
			}
			if a == b {
				t.Fatalf("different settings have the same name: %s", a)
			}
		})
	}
}

func TestMapInsertionOrderDoesNotChangeTheName(t *testing.T) {
	a, b := platformTalos(), platformTalos()
	a.Talos.Sysctls = map[string]string{}
	a.Talos.Sysctls["b"] = "2"
	a.Talos.Sysctls["a"] = "1"
	b.Talos.Sysctls = map[string]string{}
	b.Talos.Sysctls["a"] = "1"
	b.Talos.Sysctls["b"] = "2"
	x, _ := Hash(a)
	y, _ := Hash(b)
	if x != y {
		t.Fatalf("map insertion order changed the name: %s != %s", x, y)
	}
}

func TestOnlyTypedOmissionsShareAName(t *testing.T) {
	for _, modules := range []bool{false, true} {
		a, b := platformTalos(), platformTalos()
		a.Talos.RegistryMirrors, a.Talos.Sysctls = nil, nil
		b.Talos.RegistryMirrors, b.Talos.Sysctls = map[string]workers.RegistryMirror{}, map[string]string{}
		if modules {
			a.KernelModules = &[]workers.KernelModule{{Name: "nvme_tcp"}}
			b.KernelModules = &[]workers.KernelModule{{Name: "nvme_tcp", Parameters: []string{}}}
		}
		x, _ := Hash(a)
		y, _ := Hash(b)
		if x != y {
			t.Fatalf("equivalent typed omissions changed the name: %s != %s", x, y)
		}
	}
}
