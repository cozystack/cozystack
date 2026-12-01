package v1alpha1

import (
	"encoding/json"
	coreapi "github.com/cozystack/cozystack/api/v1alpha1"
	"k8s.io/apimachinery/pkg/runtime"
	"testing"
)

func TestPresenceSurvivesJSON(t *testing.T) {
	for _, raw := range []string{
		`{"bootstrap":"talos","talos":{"version":"v1.13.9","schematicID":"s","imageFactoryURL":"https://f.example.com","installerRepository":"r.example.com/installer"}}`,
		`{"bootstrap":"talos","kernelModules":[],"talos":{"version":"v1.13.9","schematicID":"s","imageFactoryURL":"https://f.example.com","installerRepository":"r.example.com/installer"}}`,
		`{"bootstrap":"talos","talos":{"version":"v1.13.9","schematicID":"s","imageFactoryURL":"https://f.example.com","installerRepository":"r.example.com/installer","sysctls":{"user.max_user_namespaces":"11255"}}}`,
		`{"bootstrap":"talos","talos":{"version":"v1.13.9","schematicID":"s","imageFactoryURL":"https://f.example.com","installerRepository":"r.example.com/installer","registryMirrors":{"ghcr.io":{"endpoints":[],"skipFallback":false,"overridePath":false}}}}`,
		`{"bootstrap":"kairos","image":{"kubernetesVersion":"v1.35.2","reference":"registry.example.com/kairos/worker@sha256:1111111111111111111111111111111111111111111111111111111111111111"}}`,
	} {
		var spec WorkerClassSpec
		if err := json.Unmarshal([]byte(raw), &spec); err != nil {
			t.Fatal(err)
		}
		encoded, err := json.Marshal(spec)
		if err != nil {
			t.Fatal(err)
		}
		var got, want map[string]any
		if err = json.Unmarshal(encoded, &got); err != nil {
			t.Fatal(err)
		}
		if err = json.Unmarshal([]byte(raw), &want); err != nil {
			t.Fatal(err)
		}
		gotJSON, _ := json.Marshal(got)
		wantJSON, _ := json.Marshal(want)
		if string(gotJSON) != string(wantJSON) {
			t.Errorf("round-trip %s = %s", raw, gotJSON)
		}
	}
}

func TestIndependentScheme(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	obj, err := scheme.New(GroupVersion.WithKind("WorkerClass"))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := obj.(*WorkerClass); !ok {
		t.Fatalf("registered type %T", obj)
	}
}

func TestCoreSchemeDoesNotRegisterWorkerClasses(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := coreapi.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if _, err := scheme.New(GroupVersion.WithKind("WorkerClass")); !runtime.IsNotRegisteredError(err) {
		t.Fatalf("core unexpectedly registered WorkerClass: %v", err)
	}
}
