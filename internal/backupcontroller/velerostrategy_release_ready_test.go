// SPDX-License-Identifier: Apache-2.0
package backupcontroller

import (
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestHelmReleaseOutcome(t *testing.T) {
	status := func(handled string, revision int64, revisionStatus, ready string, failures int64) map[string]any {
		return map[string]any{
			"lastHandledForceAt": handled,
			"history":            []any{map[string]any{"version": revision, "status": revisionStatus}},
			"failures":           failures,
			"conditions":         []any{map[string]any{"type": "Ready", "status": ready}},
		}
	}
	for _, tc := range []struct {
		name          string
		status        map[string]any
		ready, failed bool
	}{
		{name: "the request is not taken yet", status: status("earlier", 1, "deployed", "True", 0)},
		{name: "Ready from before the upgrade", status: status("token", 1, "deployed", "True", 0)},
		{name: "a new revision deployed", status: status("token", 2, "deployed", "True", 0), ready: true},
		{name: "a new revision still rolling out", status: status("token", 2, "deployed", "Unknown", 0)},
		{name: "a new revision failed", status: status("token", 2, "failed", "False", 0), failed: true},
		{name: "the upgrade failed to render and the old revision is Ready again", status: status("token", 1, "deployed", "True", 1), failed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hr := makeUnstructuredHelmRelease("vm-disk-data", "tenant-root", nil)
			hr.Object["status"] = status("earlier", 1, "deployed", "True", 0)
			hr.SetAnnotations(map[string]string{upgradeBaselineAnnotation: upgradeBaselineOf(hr, "token")})
			hr.Object["status"] = tc.status
			ready, failed, message := helmReleaseOutcome(hr, "token")
			if ready != tc.ready || failed != tc.failed {
				t.Fatalf("ready = %v, failed = %v (%s), want %v, %v", ready, failed, message, tc.ready, tc.failed)
			}
		})
	}

	// observedGeneration behind the release's generation is an older verdict.
	hr := makeUnstructuredHelmRelease("vm-disk-data", "tenant-root", nil)
	hr.Object["status"] = status("token", 2, "deployed", "True", 0)
	_ = unstructured.SetNestedField(hr.Object, int64(3), "metadata", "generation")
	if ready, failed, _ := helmReleaseOutcome(hr, "token"); ready || failed {
		t.Errorf("a verdict on an older generation counted: ready = %v, failed = %v", ready, failed)
	}
}
