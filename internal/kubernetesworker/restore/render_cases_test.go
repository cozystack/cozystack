package restore

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	workers "github.com/cozystack/cozystack/api/workers/v1alpha1"
	"github.com/cozystack/cozystack/internal/kubernetesworker/config"
	"github.com/cozystack/cozystack/internal/kubernetesworker/rendertest"
	"k8s.io/apimachinery/pkg/api/equality"
	"sigs.k8s.io/yaml"
)

// The render oracle consumes these values, so pin them to the production
// restore function rather than a second implementation in the test script.
// UPDATE_RESTORE_CASES=1 regenerates the fixtures after Prepare changes.
func TestRestoreRenderCasesMatchPrepare(t *testing.T) {
	const dir = "testdata/restore-render/"
	type renderCase struct {
		Name      string         `json:"name"`
		Values    map[string]any `json:"values"`
		UnusedURL string         `json:"unusedURL"`
	}
	type migration struct {
		Name   string                  `json:"name"`
		Spec   workers.WorkerClassSpec `json:"spec"`
		Remove []string                `json:"remove"`
	}
	cases := []renderCase{}
	classes := map[string]migration{}
	for _, source := range []struct{ name, url string }{
		{"empty", ""}, {"non-http", "ftp://unused.example.com"}, {"valid", "https://unused.example.com"},
	} {
		for _, ca := range []struct{ name, pem string }{
			{"no-ca", ""}, {"ca", "-----BEGIN CERTIFICATE-----\nTUlJQg==\n-----END CERTIFICATE-----"},
		} {
			label := source.name + "-url-" + ca.name
			spec := &workers.WorkerClassSpec{Bootstrap: workers.BootstrapTalos, Talos: &workers.TalosSettings{
				Version: "v1.13.12", SchematicID: "ce4c980550dd2ab1b17bbf2b08801c7eb59418eafe8f279833297925d67c7515",
				ImageFactoryURL: source.url, ImageFactoryCA: ca.pem, InstallerRepository: "factory.talos.dev/installer",
			}, Substrates: &workers.Substrates{Proxmox: &workers.ProxmoxSource{TemplateTags: []string{"talos-v1.13.12"}}}}
			name := "hoster-restore-" + label
			pool := map[string]any{config.ClassField: name, "cluster": "k", "version": "v1.35", "substrate": "proxmox", "proxmox": map[string]any{
				"network": map[string]any{"bridge": "vmbr0"}, "dnsServers": []any{"192.0.2.53"}, "full": false,
			}}
			prepared, err := Prepare(spec, pool)
			if err != nil {
				t.Fatalf("%s: %v", label, err)
			}
			cases = append(cases, renderCase{label, prepared, source.url})
			classes[label] = migration{name, *spec, config.OSSettings(prepared)}
		}
	}
	for file, want := range map[string]any{"cases.json": cases, "classes.json": classes} {
		wantJSON, err := json.MarshalIndent(want, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if os.Getenv("UPDATE_RESTORE_CASES") == "1" {
			if err = os.WriteFile(dir+file, append(wantJSON, '\n'), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		raw, err := os.ReadFile(dir + file)
		if err != nil {
			t.Fatal(err)
		}
		var got, expected any
		if err = json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		if err = json.Unmarshal(wantJSON, &expected); err != nil {
			t.Fatal(err)
		}
		if !equality.Semantic.DeepEqual(got, expected) {
			t.Fatalf("%s differs from production Prepare; regenerate with UPDATE_RESTORE_CASES=1", file)
		}
	}
}

// A Proxmox pool restored for a rollback renders through the previous chart
// what it renders on its class through the current one, with the unused Image
// Factory URL and the optional CA kept out of runtime output.
// legacy-digests.json holds the previous chart's digest of each case; a chart
// change meant to change these renders retakes them as the comment on
// config.TestPoolsRenderAsBeforeWorkerClass shows, with these fixtures.
func TestProxmoxRestorationRendersAsThePreviousChart(t *testing.T) {
	const dir = "testdata/restore-render/"
	temp := t.TempDir()
	raw := rendertest.Corpus(t, "../config/testdata/legacy-render/render.py", "../../../packages/apps/kubernetes-nodes", dir, temp)
	var actual map[string]map[string]string
	if err := json.Unmarshal(raw, &actual); err != nil {
		t.Fatal(err)
	}
	var expected map[string]string
	readJSON(t, dir+"legacy-digests.json", &expected)
	var list []struct {
		Name      string `json:"name"`
		UnusedURL string `json:"unusedURL"`
		Values    struct {
			Talos struct {
				ImageFactoryURL string `json:"imageFactoryURL"`
			} `json:"talos"`
		} `json:"values"`
	}
	readJSON(t, dir+"cases.json", &list)
	var snapshots map[string]map[string]string
	readYAML(t, filepath.Join(temp, "chart/tests/__snapshot__/legacy_test.yaml.snap"), &snapshots)
	if len(list) == 0 || len(actual) != len(list) || len(expected) != len(list) {
		t.Fatalf("incomplete restore corpus: %d cases, %d rendered, %d digests", len(list), len(actual), len(expected))
	}
	for _, tc := range list {
		if actual[tc.Name]["classed"] != expected[tc.Name] || actual[tc.Name]["legacy"] != expected[tc.Name] {
			t.Errorf("%s: differs from the previous chart", tc.Name)
			continue
		}
		current, previous := documents(snapshots[tc.Name+" / classed"]), documents(snapshots[tc.Name+" / legacy"])
		if !strings.Contains(current, "kind: ProxmoxMachineTemplate\n") || strings.Contains(current, "kind: KubevirtMachineTemplate\n") || strings.Contains(current, "kind: DataVolume\n") {
			t.Errorf("%s: the classed render is not a Proxmox pool without a disk import", tc.Name)
		}
		for _, url := range []string{tc.UnusedURL, tc.Values.Talos.ImageFactoryURL} {
			if url != "" && (strings.Contains(current, url) || strings.Contains(previous, url)) {
				t.Errorf("%s: unused URL %s reached runtime output", tc.Name, url)
			}
		}
		if err := VerifyRendered([]byte(current), []byte(previous)); err != nil {
			t.Errorf("%s: %v", tc.Name, err)
		}
	}
	if !t.Failed() {
		t.Logf("%d Proxmox restorations render as the previous chart", len(list))
	}
}

// documents joins a snapshot's documents in their order.
func documents(snapshot map[string]string) string {
	keys := make([]string, 0, len(snapshot))
	for key := range snapshot {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		a, _ := strconv.Atoi(keys[i])
		b, _ := strconv.Atoi(keys[j])
		return a < b
	})
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		parts = append(parts, snapshot[key])
	}
	return strings.Join(parts, "\n---\n")
}

func readJSON(t *testing.T, path string, into any) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(data, into); err != nil {
		t.Fatal(err)
	}
}

func readYAML(t *testing.T, path string, into any) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = yaml.Unmarshal(data, into); err != nil {
		t.Fatal(err)
	}
}
