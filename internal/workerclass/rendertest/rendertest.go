// SPDX-License-Identifier: Apache-2.0

// Package rendertest renders worker pool fixtures through the kubernetes-nodes
// chart for the render proofs in this module's tests.
package rendertest

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"testing"

	"sigs.k8s.io/yaml"
)

// Corpus runs a render.py on the fixtures in a corpus directory for modes,
// comma-separated, and returns its digests by case and mode; the chart's
// snapshots stay under temp. The proofs carry the promise that moving a pool
// onto its class does not roll it, so in CI a missing tool fails the test
// instead of skipping it.
func Corpus(t testing.TB, script, chart, fixtures, temp, modes string) []byte {
	t.Helper()
	for _, tool := range []string{"helm", "yq", "python3"} {
		if _, err := exec.LookPath(tool); err != nil {
			if os.Getenv("GITHUB_ACTIONS") != "" {
				t.Fatalf("%s is required for the render proof: %v", tool, err)
			}
			t.Skipf("%s is not installed", tool)
		}
	}
	paths := []string{script, chart, fixtures}
	for i, path := range paths {
		abs, err := filepath.Abs(path)
		if err != nil {
			t.Fatal(err)
		}
		paths[i] = abs
	}
	out, err := exec.Command("python3", "-I", paths[0], paths[1], paths[2], temp, modes).Output()
	if exit := (*exec.ExitError)(nil); errors.As(err, &exit) {
		t.Fatalf("render.py: %v\n%s", err, exit.Stderr)
	}
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// Require fails the test in CI when a tool is missing and skips it elsewhere.
func Require(t testing.TB, tools ...string) {
	t.Helper()
	for _, tool := range tools {
		if _, err := exec.LookPath(tool); err != nil {
			if os.Getenv("GITHUB_ACTIONS") != "" {
				t.Fatalf("%s is required for this test: %v", tool, err)
			}
			t.Skipf("%s is not installed", tool)
		}
	}
}

// Suite renders a helm-unittest suite against a copy of chart and returns its
// snapshot: each test's documents, in order. Only helm-unittest can fake the
// lookups a pool's templates make.
func Suite(t testing.TB, chart, suite string) map[string][]string {
	t.Helper()
	Require(t, "helm", "cp")
	dir := t.TempDir()
	copied := filepath.Join(dir, "chart")
	if out, err := exec.Command("cp", "-RL", chart, copied).CombinedOutput(); err != nil {
		t.Fatalf("copying the chart: %v\n%s", err, out)
	}
	tests := filepath.Join(copied, "tests")
	if err := os.RemoveAll(tests); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(tests, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tests, "render_test.yaml"), []byte(suite), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("helm", "unittest", copied).CombinedOutput(); err != nil {
		t.Fatalf("helm unittest: %v\n%s", err, out)
	}
	raw, err := os.ReadFile(filepath.Join(tests, "__snapshot__", "render_test.yaml.snap"))
	if err != nil {
		t.Fatal(err)
	}
	var snapshot map[string]map[string]string
	if err = yaml.Unmarshal(raw, &snapshot); err != nil {
		t.Fatal(err)
	}
	out := map[string][]string{}
	for name, documents := range snapshot {
		keys := make([]int, 0, len(documents))
		for key := range documents {
			n, err := strconv.Atoi(key)
			if err != nil {
				t.Fatalf("snapshot %s: document key %q", name, key)
			}
			keys = append(keys, n)
		}
		sort.Ints(keys)
		for _, n := range keys {
			out[name] = append(out[name], documents[strconv.Itoa(n)])
		}
	}
	return out
}
