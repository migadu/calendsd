package carddav

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"unicode/utf8"

	vcard "github.com/emersion/go-vcard"

	"github.com/migadu/calendsd/internal/quota"
)

var (
	// ErrCardTooLarge is CheckCardSize refusing a body over the size limit.
	ErrCardTooLarge = errors.New("vCard exceeds the maximum resource size")
	// ErrNotSingleCard is ValidateCard refusing a body that is not exactly
	// one vCard: several, or text around the one.
	ErrNotSingleCard = errors.New("body must contain exactly one vCard")
	// ErrNoUID is ValidateCard refusing a card without a UID.
	ErrNoUID = errors.New("vCard has no UID")
	// ErrNotText is ValidateCard refusing a body that is not UTF-8 text:
	// bytes that are not UTF-8, or a NUL.
	ErrNotText = errors.New("vCard is not UTF-8 text")
)

// CheckCardSize refuses, with ErrCardTooLarge, a vCard of size bytes over
// the limit max ([limits] max_contact_bytes; zero: no limit), for every
// write path (DAV PUT and COPY, the contacts API). stored is the size of
// the card being replaced, zero for a new one: a card that was over the
// limit before there was one may be saved again as long as it does not
// grow.
func CheckCardSize(size, stored, max int64) error {
	if quota.ObjectTooLarge(size, stored, max) {
		return ErrCardTooLarge
	}
	return nil
}

// ValidateCard checks a vCard body a client submits, for every write path
// (DAV PUT and the contacts API): exactly one card and nothing else, and a
// UID. Anything else is a decode error. go-vcard's decoder stops at the
// first END:VCARD and skips lines it cannot parse, so without the
// single-card checks text around the card would be stored and served raw to
// every other client, unparsed by any of them. The body's size is not
// checked here but by CheckCardSize, which needs to know what is replaced.
func ValidateCard(data []byte) (vcard.Card, error) {
	// A text column cannot hold either; a PUT body has been through
	// dav.EnsureUTF8 by now, the contacts API's has not.
	if bytes.IndexByte(data, 0) >= 0 || !utf8.Valid(data) {
		return nil, ErrNotText
	}
	body := strings.ToUpper(strings.TrimSpace(string(data)))
	if !strings.HasPrefix(body, "BEGIN:VCARD") || !strings.HasSuffix(body, "END:VCARD") {
		return nil, ErrNotSingleCard
	}
	dec := vcard.NewDecoder(bytes.NewReader(data))
	card, err := dec.Decode()
	if err != nil {
		return nil, err
	}
	if _, err := dec.Decode(); !errors.Is(err, io.EOF) {
		return nil, ErrNotSingleCard
	}
	if strings.TrimSpace(card.Value(vcard.FieldUID)) == "" {
		return nil, ErrNoUID
	}
	return card, nil
}
