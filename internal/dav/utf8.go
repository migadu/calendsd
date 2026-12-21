package dav

import (
	"bytes"
	"errors"
	"unicode/utf8"
)

// ErrNULInText is returned by EnsureUTF8 for a body holding a NUL byte.
var ErrNULInText = errors.New("the data contains a NUL byte")

// EnsureUTF8 returns a text body (iCalendar, vCard) as UTF-8 that a text
// column can hold. A body that is not valid UTF-8 is read as ISO-8859-1 and
// converted, as sabre/dav did (DAV\StringUtil::ensureUTF8): old clients send
// Latin-1 without saying so. A NUL byte is refused with ErrNULInText; no
// text format allows one and Postgres text cannot store it.
//
// The production schema keeps these bodies in text columns, where either
// kind used to fail in the database and come back as a 500. In the bytea
// columns of migration 0001 they were stored as sent.
func EnsureUTF8(data []byte) ([]byte, error) {
	if bytes.IndexByte(data, 0) >= 0 {
		return nil, ErrNULInText
	}
	if utf8.Valid(data) {
		return data, nil
	}
	out := make([]byte, 0, len(data)+len(data)/8)
	for _, b := range data {
		out = utf8.AppendRune(out, rune(b)) // ISO-8859-1 is Unicode's first 256 code points
	}
	return out, nil
}
