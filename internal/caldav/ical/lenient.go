package ical

import (
	"bytes"
	"strings"
)

// errMissingEqualSign is go-ical's error for a parameter without a value,
// "ATTENDEE;RSVP:mailto:…". sabre/vobject, which stored much of the data
// this server inherited, reads such a parameter as one with an empty value;
// go-ical refuses the whole object.
const errMissingEqualSign = "malformed param: missing equal sign"

// repairValuelessParams gives every parameter without "=" an empty value,
// the way sabre/vobject reads it, and a property whose line ends inside its
// parameters an empty value, so go-ical can decode the object. Lines
// are unfolded and written back unfolded, with CRLF; everything else on a
// line, quoted parameter values and the property value included, is left
// as it is. Only the decoder sees the result: stored data is not changed.
func repairValuelessParams(data []byte) []byte {
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	var lines []string
	for _, l := range strings.Split(text, "\n") {
		if len(lines) > 0 && l != "" && (l[0] == ' ' || l[0] == '\t') {
			lines[len(lines)-1] += l[1:]
			continue
		}
		lines = append(lines, l)
	}
	var out bytes.Buffer
	for i, l := range lines {
		out.WriteString(repairLine(l))
		if i < len(lines)-1 {
			out.WriteString("\r\n")
		}
	}
	return out.Bytes()
}

// repairLine is repairValuelessParams for one unfolded content line.
func repairLine(line string) string {
	i := strings.IndexAny(line, ";:")
	if i < 0 || line[i] == ':' {
		return line // no parameters
	}
	var b strings.Builder
	b.WriteString(line[:i])
	for i < len(line) && line[i] == ';' {
		i++
		start, hasEq, inQuote := i, false, false
	scan:
		for ; i < len(line); i++ {
			c := line[i]
			switch {
			case inQuote:
				if c == '"' {
					inQuote = false
				}
			case c == '"':
				inQuote = true
			case c == '=':
				hasEq = true
			case c == ';' || c == ':':
				break scan
			}
		}
		b.WriteByte(';')
		b.WriteString(line[start:i])
		if !hasEq && i > start {
			b.WriteByte('=')
		}
	}
	if i >= len(line) {
		// The line ended inside its parameters, with no ":" and value:
		// go-ical runs off its end and panics. Give it an empty value.
		b.WriteByte(':')
	}
	b.WriteString(line[i:])
	return b.String()
}
