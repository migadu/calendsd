package carddav

import (
	"strings"
	"testing"
)

// A stored card without VERSION, which ValidateCard accepts, is converted
// like a 3.0 card. go-vcard would not encode it, and the whole filtered
// address-book query answered 400 (review-2026-12 A3).
func TestCardWithoutVersionConverts(t *testing.T) {
	data := []byte("BEGIN:VCARD\r\nUID:nv\r\nFN:No Version\r\nEMAIL:nv@example.org\r\nTEL:123\r\nEND:VCARD\r\n")
	for _, spec := range []*addressDataSpec{
		{props: []string{"EMAIL"}},
		{version: "4.0"},
		{version: "4.0", props: []string{"EMAIL"}},
	} {
		out, err := convertCardData(data, spec)
		if err != nil {
			t.Fatalf("%+v: %v", spec, err)
		}
		if !strings.Contains(string(out), "nv@example.org") || !strings.Contains(string(out), "VERSION:") {
			t.Errorf("%+v converted to:\n%s", spec, out)
		}
	}
}
