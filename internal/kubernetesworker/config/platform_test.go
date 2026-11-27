package config

import (
	"bytes"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	workers "github.com/cozystack/cozystack/api/workers/v1alpha1"
)

func TestThePlatformClassIsTheShippedDefaultsUnderThePlatformSettings(t *testing.T) {
	name, spec, err := PlatformClass(nil)
	if err != nil {
		t.Fatal(err)
	}
	if spec.Talos.Version != "v1.13.12" || spec.Talos.ImageFactoryURL != "https://factory.talos.dev" || spec.Talos.InstallerRepository != "factory.talos.dev/installer" {
		t.Fatalf("spec = %+v", spec.Talos)
	}
	airgap, spec, err := PlatformClass(map[string]any{
		"imageFactoryURL":     "https://factory.example.com",
		"installerRepository": "registry.example.com/installer",
		"registryMirrors":     map[string]any{"ghcr.io": map[string]any{"endpoints": []any{"https://registry.example.com"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if airgap == name || !strings.HasPrefix(airgap, "talos-") || len(airgap) != len("talos-")+40 {
		t.Fatalf("names %q and %q", name, airgap)
	}
	if spec.Talos.Version != "v1.13.12" || spec.Talos.ImageFactoryURL != "https://factory.example.com" || len(spec.Talos.RegistryMirrors) != 1 {
		t.Fatalf("spec = %+v", spec.Talos)
	}
	again, _, _ := PlatformClass(map[string]any{
		"imageFactoryURL":     "https://factory.example.com",
		"installerRepository": "registry.example.com/installer",
		"registryMirrors":     map[string]any{"ghcr.io": map[string]any{"endpoints": []any{"https://registry.example.com"}}},
	})
	if again != airgap {
		t.Fatalf("equal settings named %q and %q", airgap, again)
	}
}

func TestInvalidPlatformSettingsAreRefused(t *testing.T) {
	for name, platform := range map[string]map[string]any{
		"an unknown key":    {"kernelModules": []any{}},
		"a minor":           {"version": "v1.13"},
		"a URL without one": {"imageFactoryURL": "factory.example.com"},
		"an installer repository with shell syntax": {"installerRepository": "reg$(id)`x`/installer"},
	} {
		if _, _, err := PlatformClass(platform); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// The worker-classes chart refuses platform settings the controller would
// stop on, with copies of its patterns; every copy must stay equal.
func TestThePlatformChartChecksTheControllerPatterns(t *testing.T) {
	raw, err := os.ReadFile("../../../packages/system/kubernetes-worker-classes/templates/_helpers.tpl")
	if err != nil {
		t.Fatal(err)
	}
	line := regexp.MustCompile(`\$formats := dict (.*) -}}`).FindSubmatch(raw)
	if line == nil {
		t.Fatal("the chart declares no $formats")
	}
	pairs := regexp.MustCompile(`"((?:[^"\\]|\\.)*)"`).FindAllSubmatch(line[1], -1)
	if len(pairs) == 0 || len(pairs)%2 != 0 {
		t.Fatalf("cannot read $formats: %s", line[1])
	}
	controller := map[string]*regexp.Regexp{"version": fullVersion, "schematicID": schematic, "imageFactoryURL": factoryURL, "installerRepository": ociRepository}
	for i := 0; i < len(pairs); i += 2 {
		key := string(pairs[i][1])
		chart := strings.ReplaceAll(string(pairs[i+1][1]), `\\`, `\`)
		want, known := controller[key]
		if !known {
			t.Errorf("the chart checks %s, which has no controller pattern here", key)
			continue
		}
		if chart != want.String() {
			t.Errorf("%s: the chart checks %s, the controller %s", key, chart, want)
		}
		delete(controller, key)
	}
	for key := range controller {
		t.Errorf("the chart does not check %s", key)
	}
}

// A configuration the chart accepts in full starts the controller.
func TestThePlatformChartExampleStartsTheController(t *testing.T) {
	_, _, err := PlatformClass(map[string]any{
		"version": "v1.13.6", "schematicID": "ce4c980550dd2ab1b17bbf2b08801c7eb59418eafe8f279833297925d67c7515",
		"imageFactoryURL": "https://factory.example.com", "installerRepository": "registry.example.com/installer",
		"sysctls":         map[string]any{"vm.max_map_count": "262144"},
		"registryMirrors": map[string]any{"docker.io": map[string]any{"endpoints": []any{"https://mirror.example.com"}, "overridePath": true, "skipFallback": false}},
	})
	if err != nil {
		t.Fatal(err)
	}
}

// The pre-class chart let a pool that imports no disk over HTTP leave the
// Image Factory URL empty, and the platform forwards such a default here.
func TestAnEmptyPlatformSettingKeepsTheReleaseDefault(t *testing.T) {
	want, _, err := PlatformClass(nil)
	if err != nil {
		t.Fatal(err)
	}
	got, _, err := PlatformClass(map[string]any{"imageFactoryURL": ""})
	if err != nil || got != want {
		t.Fatalf("class %s, err %v; want %s", got, err, want)
	}
}

func TestAnIPv6LiteralImageFactoryURLStartsTheController(t *testing.T) {
	if _, _, err := PlatformClass(map[string]any{"imageFactoryURL": "http://[2001:db8::1]:8080"}); err != nil {
		t.Fatal(err)
	}
}

// The worker-classes chart lists the platform Talos settings it passes on;
// the controller decodes them into TalosSettings and refuses any other key.
func TestThePlatformChartKnowsEveryTalosSetting(t *testing.T) {
	raw, err := os.ReadFile("../../../packages/system/kubernetes-worker-classes/templates/_helpers.tpl")
	if err != nil {
		t.Fatal(err)
	}
	line := regexp.MustCompile(`\$known := list (.*) -}}`).FindSubmatch(raw)
	if line == nil {
		t.Fatal("the chart declares no $known")
	}
	var chart []string
	for _, m := range regexp.MustCompile(`"([^"]+)"`).FindAllSubmatch(line[1], -1) {
		chart = append(chart, string(m[1]))
	}
	var fields []string
	settings := reflect.TypeOf(workers.TalosSettings{})
	for i := range settings.NumField() {
		name, _, _ := strings.Cut(settings.Field(i).Tag.Get("json"), ",")
		fields = append(fields, name)
	}
	slices.Sort(chart)
	slices.Sort(fields)
	if !slices.Equal(chart, fields) {
		t.Fatalf("the chart knows %v, TalosSettings has %v", chart, fields)
	}
}

// The chart checks the registry mirror settings by its own list.
func TestThePlatformChartKnowsEveryMirrorSetting(t *testing.T) {
	raw, err := os.ReadFile("../../../packages/system/kubernetes-worker-classes/templates/_helpers.tpl")
	if err != nil {
		t.Fatal(err)
	}
	found := regexp.MustCompile(`the settings are ([a-zA-Z, ]+)"`).FindSubmatch(raw)
	if found == nil {
		t.Fatal("the chart names no mirror settings")
	}
	chart := strings.Split(string(found[1]), ", ")
	var fields []string
	mirror := reflect.TypeOf(workers.RegistryMirror{})
	for i := range mirror.NumField() {
		name, _, _ := strings.Cut(mirror.Field(i).Tag.Get("json"), ",")
		fields = append(fields, name)
	}
	slices.Sort(chart)
	slices.Sort(fields)
	if !slices.Equal(chart, fields) {
		t.Fatalf("the chart names %v, RegistryMirror has %v", chart, fields)
	}
	flags := regexp.MustCompile(`has \$key \(list ("[a-zA-Z]+"(?: "[a-zA-Z]+")*)\) -}}\n\{\{- if not \(kindIs "bool"`).FindSubmatch(raw)
	if flags == nil || !bytes.Contains(raw, []byte(`eq $key "endpoints"`)) {
		t.Fatal("the chart does not check the mirror settings it names")
	}
	checked := []string{"endpoints"}
	for _, m := range regexp.MustCompile(`"([a-zA-Z]+)"`).FindAllSubmatch(flags[1], -1) {
		checked = append(checked, string(m[1]))
	}
	slices.Sort(checked)
	if !slices.Equal(checked, fields) {
		t.Fatalf("the chart checks %v, RegistryMirror has %v", checked, fields)
	}
}
