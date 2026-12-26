package model

import (
	"strings"
	"testing"
	"time"
)

func TestWholeNumber(t *testing.T) {
	for _, tc := range []struct {
		raw     string
		want    string
		wantErr bool
	}{
		{raw: `2`, want: "2"},
		{raw: `0`, want: "0"},
		{raw: `2.0`, want: "2"},
		{raw: `1e2`, want: "100"},
		{raw: `1E2`, want: "100"},
		{raw: `25e-1`, wantErr: true},
		{raw: `0.5`, wantErr: true},
		{raw: `-3`, want: "-3"},
		{raw: `0e-1000000`, wantErr: true},
		{raw: `1e-1000000`, wantErr: true},
		{raw: `0e1000000`, wantErr: true},
		{raw: `1e1000000`, wantErr: true},
		{raw: `1e400`, want: "1" + strings.Repeat("0", 400)},
		{raw: `1e401`, wantErr: true},
		{raw: `0e-401`, wantErr: true},
		{raw: `1e99999999999999999999999`, wantErr: true},
		{raw: `1e0000000000000000000000000000000000000000000000000000000001`, want: "10"},
		{raw: `"2"`, wantErr: true},
		{raw: `null`, wantErr: true},
		{raw: `true`, wantErr: true},
		{raw: `1.` + strings.Repeat("0", 400), wantErr: true},
		{raw: strings.Repeat("9", 320), want: strings.Repeat("9", 320)},
		{raw: strings.Repeat("9", 321), wantErr: true},
	} {
		start := time.Now()
		got, err := WholeNumber([]byte(tc.raw))
		if time.Since(start) > time.Second {
			t.Errorf("%.20s took %s", tc.raw, time.Since(start))
		}
		if (err != nil) != tc.wantErr {
			t.Errorf("%.30s: err=%v, wantErr %v", tc.raw, err, tc.wantErr)
			continue
		}
		if err == nil && got.String() != tc.want {
			t.Errorf("%.30s = %s, want %s", tc.raw, got, tc.want)
		}
	}
}
