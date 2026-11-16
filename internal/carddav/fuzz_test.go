package carddav_test

// FuzzValidateCard feeds ValidateCard, which every vCard a client writes goes
// through, arbitrary bodies: it must not panic, and what it accepts must be
// one card, with nothing around it, that has a UID. `go test` replays the
// seeds; fuzz with
//
//	go test ./internal/carddav/ -run '^$' -fuzz FuzzValidateCard -fuzztime 5m

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"

	vcard "github.com/emersion/go-vcard"

	"github.com/migadu/calendsd/internal/carddav"
)

func FuzzValidateCard(f *testing.F) {
	for _, seed := range []string{
		"BEGIN:VCARD\r\nVERSION:3.0\r\nUID:a\r\nFN:Alice\r\nEND:VCARD\r\n",
		"BEGIN:VCARD\nVERSION:4.0\nUID:urn:uuid:1\nFN:Bob\nEMAIL;TYPE=work:bob@example.com\nEND:VCARD",
		"begin:vcard\r\nversion:3.0\r\nuid:lower\r\nend:vcard\r\n",
		"BEGIN:VCARD\r\nVERSION:3.0\r\nFN:No UID\r\nEND:VCARD\r\n",
		"BEGIN:VCARD\r\nVERSION:3.0\r\nUID:  \r\nEND:VCARD\r\n",
		"BEGIN:VCARD\r\nVERSION:3.0\r\nUID:a\r\nEND:VCARD\r\nBEGIN:VCARD\r\nVERSION:3.0\r\nUID:b\r\nEND:VCARD\r\n",
		"junk\r\nBEGIN:VCARD\r\nVERSION:3.0\r\nUID:a\r\nEND:VCARD\r\n",
		"BEGIN:VCARD\r\nVERSION:3.0\r\nUID:a\r\nNOTE:folded\r\n  line\r\nEND:VCARD\r\nEND:VCARD\r\n",
		"BEGIN:VCARD\r\nBEGIN:VCARD\r\nUID:a\r\nEND:VCARD\r\nEND:VCARD\r\n",
		"BEGIN:VCARD\r\nVERSION:3.0\r\nUID:a\r\nPHOTO;ENCODING=b;TYPE=JPEG:/9j/4AAQ\r\nEND:VCARD\r\n",
		"BEGIN:VCARD\r\nVERSION:3.0\r\nUID:a\r\nX-WEIRD;PARAM=\"quoted;value\":x\r\nEND:VCARD\r\n",
		"",
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		card, err := carddav.ValidateCard(data)
		if err != nil {
			if card != nil {
				t.Errorf("refused with %v but returned a card", err)
			}
			return
		}
		if strings.TrimSpace(card.Value(vcard.FieldUID)) == "" {
			t.Errorf("accepted a card without a UID: %q", data)
		}
		body := strings.ToUpper(strings.TrimSpace(string(data)))
		if !strings.HasPrefix(body, "BEGIN:VCARD") || !strings.HasSuffix(body, "END:VCARD") {
			t.Errorf("accepted text around the card: %q", data)
		}
		// Decoding what was accepted gives that one card and nothing more.
		dec := vcard.NewDecoder(bytes.NewReader(data))
		if _, err := dec.Decode(); err != nil {
			t.Errorf("accepted %q, which does not decode: %v", data, err)
		}
		if _, err := dec.Decode(); !errors.Is(err, io.EOF) {
			t.Errorf("accepted %q, which holds more than one card", data)
		}
	})
}
