// SPDX-License-Identifier: Apache-2.0

// Package rendertest renders worker pool fixtures through the kubernetes-nodes
// chart for the render proofs in this module's tests.
package rendertest

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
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
