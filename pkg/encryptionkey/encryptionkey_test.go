// SPDX-License-Identifier: Apache-2.0

package encryptionkey

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"maps"
	"slices"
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

// KEK IDs are what a tenant sees, so they must not repeat and must not be
// derived from anything: two IDs drawn in a row differ. Salts are base64 text,
// because kubelet refuses a Secret value that is not UTF-8.
func TestIDsAndSaltsAreRandomText(t *testing.T) {
	a, err := NewKEKID()
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewKEKID()
	if err != nil {
		t.Fatal(err)
	}
	if a == b || len(a) != 2*kekIDSize {
		t.Fatalf("KEK IDs %q and %q", a, b)
	}
	s1, err := NewSalt()
	if err != nil {
		t.Fatal(err)
	}
	s2, err := NewSalt()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := base64.StdEncoding.DecodeString(s1)
	if err != nil || len(raw) != SaltSize || s1 == s2 || !utf8.ValidString(s1) {
		t.Fatalf("salts %q %q: %v", s1, s2, err)
	}
}

func rawKey(b byte) []byte {
	return []byte(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{b}, RawKeySize)))
}

func wrapped(t *testing.T, kek []byte, kekID string, s Secret) Wrapping {
	t.Helper()
	salt, err := NewSalt()
	if err != nil {
		t.Fatal(err)
	}
	key, err := DeriveWrapKey(s, salt)
	if err != nil {
		t.Fatalf("%s: %v", s.Wrap, err)
	}
	w, err := Seal(kek, kekID, s.Wrap, salt, key)
	if err != nil {
		t.Fatalf("%s: %v", s.Wrap, err)
	}
	return w
}

// The Secret holds the wrap key and never the passphrase or raw key it came
// from. The KEK comes back from the stored wrap key alone and only under its
// own ID, and a repeated set of the same secret is recognised while another
// is not.
func TestWrapUnwrap(t *testing.T) {
	kek, err := NewKEK()
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []Secret{
		{Wrap: WrapPassphrase, Value: []byte("correct horse battery staple")},
		{Wrap: WrapRawKey, Value: rawKey(7)},
	} {
		data := wrapped(t, kek, "0123456789abcdef", s).Data()
		if got := slices.Sorted(maps.Keys(data)); !slices.Equal(got, []string{KEKIDKey, SaltKey, WrapMethodKey, WrapKeyKey, WrappedKEKKey}) {
			t.Errorf("%s: data keys %v", s.Wrap, got)
		}
		for k, v := range data {
			if !utf8.Valid(v) {
				t.Errorf("%s: data %s is not UTF-8", s.Wrap, k)
			}
			if bytes.Contains(v, s.Value) {
				t.Errorf("%s: data %s holds the secret", s.Wrap, k)
			}
		}
		got, err := Unwrap(data)
		if err != nil || !bytes.Equal(got, kek) {
			t.Fatalf("%s: unwrap %v", s.Wrap, err)
		}

		other := maps.Clone(data)
		other[KEKIDKey] = []byte("fedcba9876543210")
		if _, err := Unwrap(other); !errors.Is(err, ErrUnwrap) {
			t.Errorf("%s: opened under another KEK ID: %v", s.Wrap, err)
		}
		other = maps.Clone(data)
		other[WrapKeyKey] = []byte(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{9}, WrapKeySize)))
		if _, err := Unwrap(other); !errors.Is(err, ErrUnwrap) {
			t.Errorf("%s: opened with another wrap key: %v", s.Wrap, err)
		}
		delete(other, WrapKeyKey)
		if _, err := Unwrap(other); !errors.Is(err, ErrUnwrap) {
			t.Errorf("%s: opened without a wrap key: %v", s.Wrap, err)
		}

		again, err := DeriveWrapKey(s, string(data[SaltKey]))
		if err != nil || !Matches(data, s.Wrap, again) {
			t.Errorf("%s: the same secret is not recognised: %v", s.Wrap, err)
		}
		var another Secret
		if s.Wrap == WrapPassphrase {
			another = Secret{Wrap: WrapPassphrase, Value: []byte("another passphrase")}
		} else {
			another = Secret{Wrap: WrapRawKey, Value: rawKey(8)}
		}
		k, err := DeriveWrapKey(another, string(data[SaltKey]))
		if err != nil || Matches(data, another.Wrap, k) {
			t.Errorf("%s: another secret matched: %v", s.Wrap, err)
		}
		if Matches(data, "other-method", again) {
			t.Errorf("%s: matched under another method", s.Wrap)
		}
	}
}

// The v2 shape, with the passphrase or raw key and no wrap key, does not
// open: nothing derives on read.
func TestUnwrapRefusesASecretWithoutAWrapKey(t *testing.T) {
	data := map[string][]byte{
		KEKIDKey: []byte("kek-golden-1"), SaltKey: []byte(base64.StdEncoding.EncodeToString(span(0x00, 32))),
		WrapMethodKey: []byte(WrapPassphrase), "passphrase": []byte("correct horse battery staple"),
		WrappedKEKKey: []byte(goldenPassphraseWrapped),
	}
	if _, err := Unwrap(data); !errors.Is(err, ErrUnwrap) {
		t.Errorf("unwrapped a Secret without a wrap key: %v", err)
	}
}

func TestLabelsKeepTheKeyOutOfVelero(t *testing.T) {
	l := Labels()
	if l[KeyLabel] != "true" || l[VeleroExcludeLabel] != "true" || VeleroExcludeLabel != "velero.io/exclude-from-backup" {
		t.Errorf("labels %v", l)
	}
}

func span(from byte, n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = from + byte(i)
	}
	return b
}

const (
	goldenPassphraseWrapped = "AAAAAAAAAAAAAAAAUbbs/e7iUH1YXaIXWQGpeU7oqR5nsMQepeKW5Sx2OnnwkqxS3eDa7rey1ZJ23g6p"
	goldenRawWrapped        = "AAAAAAAAAAAAAAAAywQIMSjCO2Q3vV/LK/RcyXC4PF1kZWF+Zi1qEJ3oVbW00BZ2LjrCzC1QgSNgxptZ"
)

// The golden vector blockstor-csi pins in pkg/luks/keys_test.go: the wrap
// key derived here is the one the Secret stores, and the golden wrapped KEK
// opens from the stored wrap key alone, as the node plugin opens it.
func TestUnwrapMatchesTheNodePlugin(t *testing.T) {
	salt := base64.StdEncoding.EncodeToString(span(0x00, 32))
	kek := span(0xa0, 32)
	for _, tc := range []struct {
		s                Secret
		wrapKey, wrapped string
	}{
		{Secret{Wrap: WrapPassphrase, Value: []byte("correct horse battery staple")},
			"CyIGN7Lx6gQl48Pk6lxcFP2RsPJrVyaDmgTy44f3X3M=", goldenPassphraseWrapped},
		{Secret{Wrap: WrapRawKey, Value: []byte(base64.StdEncoding.EncodeToString(span(0x40, 32)))},
			"utq8DP8pacpuWpnjxiB5nViuarCsbxONVKdXlpzcVvo=", goldenRawWrapped},
	} {
		k, err := DeriveWrapKey(tc.s, salt)
		if err != nil || base64.StdEncoding.EncodeToString(k) != tc.wrapKey {
			t.Errorf("%s: wrap key %x, %v", tc.s.Wrap, k, err)
		}
		data := map[string][]byte{
			KEKIDKey: []byte("kek-golden-1"), WrapKeyKey: []byte(tc.wrapKey), WrappedKEKKey: []byte(tc.wrapped),
		}
		got, err := Unwrap(data)
		if err != nil || !bytes.Equal(got, kek) {
			t.Errorf("%s: unwrapped %x, %v", tc.s.Wrap, got, err)
		}
		data[SaltKey], data[WrapMethodKey] = []byte(salt), []byte(tc.s.Wrap)
		if !Matches(data, tc.s.Wrap, k) {
			t.Errorf("%s: the golden secret does not match its own wrap key", tc.s.Wrap)
		}
	}
}

func TestDecodeRawKey(t *testing.T) {
	if _, err := DecodeRawKey(string(rawKey(1))); err != nil {
		t.Error(err)
	}
	for _, bad := range []string{"", "not base64!", base64.StdEncoding.EncodeToString(make([]byte, RawKeySize-1))} {
		if _, err := DecodeRawKey(bad); !errors.Is(err, ErrRawKey) {
			t.Errorf("%q: %v", bad, err)
		}
	}
}

// The wrap key derivations are pinned, because the node plugin derives the
// same keys in another repository: a change here would lock every volume.
func TestWrapKeyDerivationIsStable(t *testing.T) {
	salt := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, SaltSize))
	for _, tc := range []struct {
		s    Secret
		want string
	}{
		{Secret{Wrap: WrapPassphrase, Value: []byte("correct horse battery staple")}, wantPassphraseWrapKey},
		{Secret{Wrap: WrapRawKey, Value: rawKey(2)}, wantRawWrapKey},
	} {
		k, err := DeriveWrapKey(tc.s, salt)
		if err != nil {
			t.Fatal(err)
		}
		if got := hex.EncodeToString(k); got != tc.want {
			t.Errorf("%s: wrap key %s, want %s", tc.s.Wrap, got, tc.want)
		}
	}
	if WrapParams() != "argon2id;t=3;m=65536;p=4" {
		t.Errorf("wrap params %q", WrapParams())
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

const (
	wantPassphraseWrapKey = "72181a5fca0238c1435cc001a32b27aea4e3ece796d7922f0bf2dbad6766fe95"
	wantRawWrapKey        = "70086cc8837526517760940a3138e7eff4cdb96e385d28869de6857a8c40a85e"
)
