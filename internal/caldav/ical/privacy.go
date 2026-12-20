package ical

import (
	"bytes"
	"strings"

	goical "github.com/emersion/go-ical"
)

// restrictedKeep is the set of properties preserved on a redacted
// CLASS:CONFIDENTIAL or CLASS:PRIVATE component — enough to place an opaque
// busy block (time and recurrence) without leaking any descriptive detail.
// Everything else (SUMMARY's real value, DESCRIPTION, LOCATION, ATTENDEE,
// ORGANIZER, URL, ATTACH, X-*, …) is dropped.
var restrictedKeep = map[string]bool{
	goical.PropUID:             true,
	"DTSTAMP":                  true,
	goical.PropDateTimeStart:   true,
	goical.PropDateTimeEnd:     true,
	goical.PropDuration:        true,
	goical.PropRecurrenceRule:  true,
	goical.PropRecurrenceDates: true,
	goical.PropExceptionDates:  true,
	goical.PropRecurrenceID:    true,
	"SEQUENCE":                 true,
	"STATUS":                   true,
	"TRANSP":                   true,
	goical.PropClass:           true,
	"CREATED":                  true,
	"LAST-MODIFIED":            true,
}

// RedactRestricted returns iCalendar bytes with every CLASS:CONFIDENTIAL or
// CLASS:PRIVATE VEVENT/VTODO/VJOURNAL reduced to an opaque busy block: only
// time and recurrence properties survive, SUMMARY becomes "Busy", and
// sub-components (VALARM, etc.) are removed. PUBLIC and unclassified components
// pass through untouched.
//
// The class is the event's, not the component's: a recurring event is a
// master plus one component per overridden instance, all sharing a UID, and
// clients write CLASS on the master only. So once any component of a UID is
// restricted, every component with that UID is redacted; an override without
// its own CLASS would otherwise serve its SUMMARY and LOCATION in full.
//
// This enforces the RFC 5545 CONFIDENTIAL and PRIVATE access classes when
// someone reads a calendar they do not own with read-only access: they still
// see that the time is busy (the event keeps DTSTART/DTEND and stays OPAQUE, so
// free/busy is unaffected) but learn nothing about it. Both classes are
// redacted identically and the event is kept rather than dropped, so the
// object stays present in collection listings, multiget, and sync-token deltas
// (removing it would read as a deletion and desynchronize clients). On a decode
// error the input is returned unchanged — stored objects are validated on PUT,
// so this is a fail-safe, not an expected path.
func RedactRestricted(data []byte) []byte {
	// Fast path: without a restricted-class token there is nothing to strip, so
	// skip the decode/encode round-trip that would otherwise touch every read.
	// A stray "PRIVATE"/"CONFIDENTIAL" in free text only costs a no-op
	// round-trip — isRestricted re-checks the actual CLASS value.
	if !mentionsRestrictedClass(data) {
		return data
	}
	cal, err := DecodeStored(data)
	if err != nil {
		return data
	}
	// First find the restricted events, then redact all their components.
	restrictedUIDs := map[string]bool{}
	for _, child := range cal.Children {
		if isRestricted(child) {
			restrictedUIDs[componentUID(child)] = true
		}
	}
	if len(restrictedUIDs) == 0 {
		return data
	}
	for _, child := range cal.Children {
		if classifiable(child) && restrictedUIDs[componentUID(child)] {
			redactComponent(child)
		}
	}
	return EncodeLenient(cal)
}

// mentionsRestrictedClass reports whether data contains either restricted
// class name, in any case. Line folds are skipped over first: a content line
// may be broken anywhere (RFC 5545 §3.1), so "CLASS:PRIV\r\n ATE" is a
// private event the parser reads as such, and the pre-check must not let it
// through unredacted.
func mentionsRestrictedClass(data []byte) bool {
	up := make([]byte, 0, len(data))
	for i := 0; i < len(data); i++ {
		c := data[i]
		if c == '\r' {
			continue
		}
		if c == '\n' && i+1 < len(data) && (data[i+1] == ' ' || data[i+1] == '\t') {
			i++
			continue
		}
		if c >= 'a' && c <= 'z' {
			c -= 'a' - 'A'
		}
		up = append(up, c)
	}
	return bytes.Contains(up, []byte("CONFIDENTIAL")) || bytes.Contains(up, []byte("PRIVATE"))
}

// classifiable reports whether comp is a component that carries an access
// class; VTIMEZONE and the like are never restricted.
func classifiable(comp *goical.Component) bool {
	switch comp.Name {
	case goical.CompEvent, goical.CompToDo, goical.CompJournal:
		return true
	}
	return false
}

// isRestricted reports whether comp itself is marked CLASS:CONFIDENTIAL or
// CLASS:PRIVATE. PUBLIC and unknown or extension classes are not restricted.
func isRestricted(comp *goical.Component) bool {
	if !classifiable(comp) {
		return false
	}
	class := comp.Props.Get(goical.PropClass)
	if class == nil {
		return false
	}
	switch strings.ToUpper(strings.TrimSpace(class.Value)) {
	case "CONFIDENTIAL", "PRIVATE":
		return true
	}
	return false
}

func componentUID(comp *goical.Component) string {
	if uid := comp.Props.Get(goical.PropUID); uid != nil {
		return uid.Value
	}
	return ""
}

// redactComponent strips a component in place down to an opaque busy block.
func redactComponent(comp *goical.Component) {
	for name := range comp.Props {
		if !restrictedKeep[name] {
			delete(comp.Props, name)
		}
	}
	comp.Props.SetText(goical.PropSummary, "Busy")
	comp.Children = nil // drop VALARM and any other sub-components
}
