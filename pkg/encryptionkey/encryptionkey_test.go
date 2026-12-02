// SPDX-License-Identifier: Apache-2.0

package encryptionkey

import (
	"encoding/base64"
	"maps"
	"slices"
	"testing"
	"time"
	"unicode/utf8"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// A fresh key Secret holds exactly a random KEK and its ID as UTF-8 text,
// in the local source's shape the node plugin reads, and is labelled as the
// controller's own and out of Velero backups.
func TestNewSecret(t *testing.T) {
	a, err := NewSecret("tenant-acme")
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewSecret("tenant-acme")
	if err != nil {
		t.Fatal(err)
	}
	if a.Name != SecretName || a.Namespace != "tenant-acme" || a.Type != SecretType {
		t.Fatalf("secret %s/%s type %s", a.Namespace, a.Name, a.Type)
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
	if a.Annotations[KEKIDAnnotation] != string(a.Data[KEKIDKey]) {
		t.Errorf("KEK ID annotation %q, data %q", a.Annotations[KEKIDAnnotation], a.Data[KEKIDKey])
	}
	if !Ours(a.Name, a.Labels) || a.Labels[VeleroExcludeLabel] != "true" || VeleroExcludeLabel != "velero.io/exclude-from-backup" {
		t.Errorf("labels %v", a.Labels)
	}
}

func TestOurs(t *testing.T) {
	if Ours(SecretName, nil) {
		t.Error("an unlabelled Secret counted as the controller's")
	}
	if Ours("other", Labels()) {
		t.Error("a Secret of another name counted as a key")
	}
	if !Ours(DisabledSecretName, Labels()) {
		t.Error("the controller's disabled key not recognised")
	}
}

func TestSettingsFromValues(t *testing.T) {
	for _, tc := range []struct {
		values string
		want   Settings
		ok     bool
	}{
		{"", Settings{ModePlatform, Active}, true},
		{`{"etcd":true}`, Settings{ModePlatform, Active}, true},
		{`{"encryption":{}}`, Settings{ModePlatform, Active}, true},
		{`{"encryption":{"state":"Locked"}}`, Settings{ModePlatform, Locked}, true},
		{`{"encryption":{"mode":"external","state":"Destroyed"}}`, Settings{ModeExternal, Destroyed}, true},
		{`{"encryption":{"mode":"kms"}}`, Settings{}, false},
		{`{"encryption":{"state":"locked"}}`, Settings{}, false},
		{`not json`, Settings{}, false},
	} {
		got, err := SettingsFromValues([]byte(tc.values))
		if tc.ok && (err != nil || got != tc.want) {
			t.Errorf("%s: got %+v, %v", tc.values, got, err)
		}
		if !tc.ok && err == nil {
			t.Errorf("%s: accepted as %+v", tc.values, got)
		}
	}
}

func TestReasonReady(t *testing.T) {
	for _, r := range []Reason{ReasonKeyActive, ReasonExternal} {
		if !r.Ready() {
			t.Errorf("%s not ready", r)
		}
	}
	for _, r := range []Reason{ReasonKeyLocked, ReasonDestroyPending, ReasonVolumesOpen, ReasonKeyDestroyed, ReasonKeyMissing} {
		if r.Ready() {
			t.Errorf("%s ready", r)
		}
	}
}

func TestDeletionAt(t *testing.T) {
	at := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	got, ok := DeletionAt(map[string]string{DeletionAtAnnotation: at.Format(time.RFC3339)})
	if !ok || !got.Equal(at) {
		t.Errorf("deletion at %v %v", got, ok)
	}
	if _, ok := DeletionAt(map[string]string{DeletionAtAnnotation: "soon"}); ok {
		t.Error("read a deletion time that is not RFC 3339")
	}
}

func meta(name, uid, movedFrom string) *metav1.PartialObjectMetadata {
	m := &metav1.PartialObjectMetadata{}
	m.Name, m.UID = name, types.UID("uid-"+uid)
	if movedFrom != "" {
		m.Annotations = map[string]string{MovedFromAnnotation: "uid-" + movedFrom}
	}
	return m
}

func TestSettlePicksTheCopyOfACrashedMove(t *testing.T) {
	enabled := meta(SecretName, "e", "")
	disabled := meta(DisabledSecretName, "d", "e")
	rec, stale, ok := Settle(enabled, disabled)
	if !ok || rec != disabled || stale != enabled {
		t.Errorf("lock crashed: record %v stale %v ok %v", rec, stale, ok)
	}

	enabled = meta(SecretName, "e2", "d")
	rec, stale, ok = Settle(enabled, meta(DisabledSecretName, "d", ""))
	if !ok || rec != enabled || stale == nil || stale.Name != DisabledSecretName {
		t.Errorf("unlock crashed: record %v stale %v ok %v", rec, stale, ok)
	}

	if _, _, ok := Settle(meta(SecretName, "e", ""), meta(DisabledSecretName, "d", "")); ok {
		t.Error("two unrelated Secrets settled")
	}
	if rec, stale, ok := Settle(nil, disabled); !ok || rec != disabled || stale != nil {
		t.Error("a lone disabled Secret is not the record")
	}
	if rec, _, ok := Settle(nil, nil); !ok || rec != nil {
		t.Error("no Secret gave a record")
	}
}
