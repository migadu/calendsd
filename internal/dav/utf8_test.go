package dav

import (
	"errors"
	"testing"
)

func TestEnsureUTF8(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"ascii", "SUMMARY:Cafe", "SUMMARY:Cafe"},
		{"utf-8 is left alone", "SUMMARY:Café 🎉", "SUMMARY:Café 🎉"},
		{"latin-1 is converted", "SUMMARY:Caf\xe9 Z\xfcrich", "SUMMARY:Café Zürich"},
		{"a broken utf-8 sequence is read as latin-1", "A\xc3", "AÃ"},
		{"empty", "", ""},
	} {
		got, err := EnsureUTF8([]byte(tc.in))
		if err != nil || string(got) != tc.want {
			t.Errorf("%s: EnsureUTF8(%q) = %q, %v; want %q", tc.name, tc.in, got, err, tc.want)
		}
	}
	if _, err := EnsureUTF8([]byte("A\x00B")); !errors.Is(err, ErrNULInText) {
		t.Errorf("a NUL byte: err = %v, want ErrNULInText", err)
	}
}
