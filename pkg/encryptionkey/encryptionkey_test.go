// SPDX-License-Identifier: Apache-2.0

package encryptionkey

import (
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

func TestValidatePassphrase(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   string
		ok   bool
	}{
		{"empty", "", false},
		{"one short", strings.Repeat("a", MinPassphraseLength-1), false},
		{"shortest", strings.Repeat("a", MinPassphraseLength), true},
		{"longest", strings.Repeat("a", MaxPassphraseLength), true},
		{"one long", strings.Repeat("a", MaxPassphraseLength+1), false},
	} {
		err := ValidatePassphrase([]byte(tc.in))
		if tc.ok && err != nil {
			t.Errorf("%s: refused: %v", tc.name, err)
		}
		if !tc.ok && !errors.Is(err, ErrPassphraseLength) {
			t.Errorf("%s: got %v, want ErrPassphraseLength", tc.name, err)
		}
	}
}

// Key IDs are what a tenant sees, so they must not repeat and must not be
// derived from anything: two IDs drawn in a row differ.
func TestKeyIDsAndSaltsAreRandom(t *testing.T) {
	a, err := NewKeyID()
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewKeyID()
	if err != nil {
		t.Fatal(err)
	}
	if a == b || len(a) != 2*keyIDSize {
		t.Fatalf("key IDs %q and %q", a, b)
	}
	s1, err := NewSalt()
	if err != nil {
		t.Fatal(err)
	}
	s2, err := NewSalt()
	if err != nil {
		t.Fatal(err)
	}
	if raw, err := base64.RawStdEncoding.DecodeString(string(s1)); err != nil || len(raw) != SaltSize || !utf8.Valid(s1) || string(s1) == string(s2) {
		t.Fatalf("salts of %d bytes, equal: %v", len(s1), string(s1) == string(s2))
	}
}

func TestVerifierRecognisesOnlyTheSamePassphrase(t *testing.T) {
	salt, err := NewVerifierSalt()
	if err != nil {
		t.Fatal(err)
	}
	v1, err := Verifier(salt, []byte("correct horse battery staple"))
	if err != nil {
		t.Fatal(err)
	}
	v2, err := Verifier(salt, []byte("correct horse battery staple"))
	if err != nil {
		t.Fatal(err)
	}
	other, err := Verifier(salt, []byte("another passphrase"))
	if err != nil {
		t.Fatal(err)
	}
	if v1 != v2 || v1 == other {
		t.Fatalf("verifiers %q %q %q", v1, v2, other)
	}
	vs := ParseVerifiers(FormatVerifiers(map[string]string{"a": v1, "b": other, "c": "dropped"}, []string{"a", "b"}))
	if len(vs) != 2 || MatchVerifier(vs, v2) != "a" || MatchVerifier(vs, "nothing") != "" {
		t.Fatalf("verifiers %v", vs)
	}
	if _, err := Verifier("", []byte("x")); err == nil {
		t.Fatal("an empty verifier salt was accepted")
	}
}

func TestStateOf(t *testing.T) {
	if s := StateOf(SecretName, nil); s != Enabled {
		t.Errorf("enabled Secret: %s", s)
	}
	if s := StateOf(DisabledSecretName, nil); s != Disabled {
		t.Errorf("disabled Secret: %s", s)
	}
	at := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	ann := map[string]string{DeletionAtAnnotation: at.Format(time.RFC3339)}
	if s := StateOf(DisabledSecretName, ann); s != PendingDeletion {
		t.Errorf("scheduled Secret: %s", s)
	}
	if got, ok := DeletionAt(ann); !ok || !got.Equal(at) {
		t.Errorf("deletion at %v %v", got, ok)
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
