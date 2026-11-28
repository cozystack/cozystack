package admission

import (
	"context"
	"strings"
	"testing"

	"github.com/cozystack/cozystack/internal/kubernetesworker/config"
	av1 "k8s.io/api/admission/v1"
)

func TestMalformedPoolScalarsFailClosed(t *testing.T) {
	fields := []struct {
		path string
		kind string
	}{
		{"version", "string"},
		{"substrate", "string"},
		{"osImage.factory", "object"},
		{"osImage.builtin", "object"},
		{"osImage.factory.version", "string"},
		{"osImage.factory.schematicID", "string"},
		{"osImage.factory.imageFactoryURL", "string"},
		{"talos.installerRepository", "string"},
		{"talos.imageFactoryCA", "string"},
		{"talos.registryMirrors", "object"},
	}
	values := []struct {
		name  string
		value any
	}{
		{"zero", 0},
		{"number", 123},
		{"false", false},
		{"true", true},
		{"list", []any{}},
		{"map", map[string]any{}},
	}
	validator := &Validator{Reader: reader(t)}
	for _, field := range fields {
		for _, value := range values {
			if field.kind == "object" && value.name == "map" {
				continue
			}
			t.Run(field.path+"/"+value.name, func(t *testing.T) {
				build := func(version string) map[string]any {
					pool := map[string]any{"version": version}
					current := pool
					path := strings.Split(field.path, ".")
					for _, key := range path[:len(path)-1] {
						next := map[string]any{}
						current[key] = next
						current = next
					}
					current[path[len(path)-1]] = value.value
					return pool
				}
				pool := build("v1.35")
				if _, err := config.Resolve(nil, pool); err == nil {
					t.Fatal("malformed consumed scalar silently resolved")
				}
				// The stored pool carries the same value and the update changes
				// only the version, so admission resolves the pool instead of
				// refusing an OS setting that changed.
				stored := build("v1.35")
				stored["version"] = "v1.34"
				want := field.path + " must be a " + field.kind
				if field.kind == "object" {
					want = field.path + " must be an object"
				}
				response := validator.Handle(context.Background(), req(av1.Update, pool, stored))
				if response.Allowed || !strings.Contains(response.Result.Message, want) {
					t.Fatalf("malformed consumed scalar: allowed=%v %q, want a denial containing %q", response.Allowed, response.Result.Message, want)
				}
			})
		}
	}
}

func TestPoolMinorDefaultsOnlyWhenUnspecified(t *testing.T) {
	validator := &Validator{Reader: reader(t, class("hoster-talos"))}
	for _, tc := range []struct {
		name  string
		pool  map[string]any
		allow bool
	}{
		{"omitted", map[string]any{"workerClassName": "hoster-talos"}, true},
		{"offered minor", map[string]any{"workerClassName": "hoster-talos", "version": "v1.35"}, true},
		{"explicit empty", map[string]any{"workerClassName": "hoster-talos", "version": ""}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := validator.Handle(context.Background(), req(av1.Update, tc.pool, tc.pool))
			if response.Allowed != tc.allow {
				t.Fatalf("allowed=%v result=%v, want %v", response.Allowed, response.Result, tc.allow)
			}
		})
	}
}
