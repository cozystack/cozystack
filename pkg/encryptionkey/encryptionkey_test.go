// SPDX-License-Identifier: Apache-2.0

package encryptionkey

import (
	"encoding/base64"
	"maps"
	"slices"
	"testing"
	"unicode/utf8"
)

// A fresh key Secret holds exactly a random KEK and its ID as UTF-8 text, in
// the local source's shape the node plugin reads, and is marked as the key
// controller's and kept out of Velero backups.
func TestNewSecret(t *testing.T) {
	a, err := NewSecret("tenant-acme", 2)
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewSecret("tenant-acme", 2)
	if err != nil {
		t.Fatal(err)
	}
	if a.Name != SecretName || a.Namespace != "tenant-acme" {
		t.Fatalf("secret %s/%s", a.Namespace, a.Name)
	}
	if got := slices.Sorted(maps.Keys(a.Data)); !slices.Equal(got, []string{KEKKey, KEKIDKey}) {
		t.Fatalf("data keys %v", got)
	}
	for k, v := range a.Data {
		if !utf8.Valid(v) {
			t.Errorf("data %s is not UTF-8", k)
		}
	}
	kek, err := base64.StdEncoding.DecodeString(string(a.Data[KEKKey]))
	if err != nil || len(kek) != KEKSize {
		t.Fatalf("kek is %d bytes: %v", len(kek), err)
	}
	if string(a.Data[KEKKey]) == string(b.Data[KEKKey]) || string(a.Data[KEKIDKey]) == string(b.Data[KEKIDKey]) {
		t.Fatal("two keys share a KEK or an ID")
	}
	if g, ok := GenerationOf(string(a.Data[KEKIDKey])); !ok || g != 2 {
		t.Errorf("KEK ID %q is of generation %d, %v", a.Data[KEKIDKey], g, ok)
	}
	if !Ours(a.Labels) || a.Labels[VeleroExcludeLabel] != "true" {
		t.Errorf("labels %v", a.Labels)
	}
}

func TestGenerationOf(t *testing.T) {
	for id, want := range map[string]int{"g1-0123abcd": 1, "g12-ff": 12} {
		if g, ok := GenerationOf(id); !ok || g != want {
			t.Errorf("%s: %d %v", id, g, ok)
		}
	}
	for _, id := range []string{"", "kek1", "g-12", "g0-ab", "g01-ab", "g2-", "gx-ab", "1-ab"} {
		if g, ok := GenerationOf(id); ok {
			t.Errorf("%q read as generation %d", id, g)
		}
	}
}

func TestSettingsFromConfigMap(t *testing.T) {
	for _, tc := range []struct {
		data map[string]string
		want Settings
		ok   bool
	}{
		{nil, Settings{ModePlatform, Active, 1}, true},
		{map[string]string{"state": "Locked"}, Settings{ModePlatform, Locked, 1}, true},
		{map[string]string{"mode": "external", "state": "Destroyed", "keyGeneration": "4"}, Settings{ModeExternal, Destroyed, 4}, true},
		{map[string]string{"mode": "kms"}, Settings{}, false},
		{map[string]string{"state": "locked"}, Settings{}, false},
		{map[string]string{"keyGeneration": "0"}, Settings{}, false},
		{map[string]string{"keyGeneration": "two"}, Settings{}, false},
	} {
		got, err := SettingsFromConfigMap(tc.data)
		if tc.ok && (err != nil || got != tc.want) {
			t.Errorf("%v: got %+v, %v", tc.data, got, err)
		}
		if !tc.ok && err == nil {
			t.Errorf("%v: accepted as %+v", tc.data, got)
		}
	}
}

func TestReasonReady(t *testing.T) {
	for _, r := range []Reason{ReasonKeyActive, ReasonExternal} {
		if !r.Ready() {
			t.Errorf("%s not ready", r)
		}
	}
	for _, r := range []Reason{ReasonKeyLocked, ReasonDestroyPending, ReasonVolumesOpen, ReasonKeyDestroyed,
		ReasonNewKeyBlocked, ReasonModeChangeBlocked, ReasonStateNotSupported, ReasonKeyMissing, ReasonKmsAccessDenied} {
		if r.Ready() {
			t.Errorf("%s ready", r)
		}
	}
}
