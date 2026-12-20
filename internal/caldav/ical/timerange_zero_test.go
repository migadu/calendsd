package ical

import (
	"testing"
	"time"
)

// A zero-length event (DTEND = DTSTART, or no DTEND and a DATE-TIME
// DTSTART) at the very start of the window is in it: RFC 4791 §9.9 asks
// start <= DTSTART. It used to ask start < DTSTART (review-2026-12 C7).
func TestZeroLengthEventAtWindowStart(t *testing.T) {
	event := func(extra string) []byte {
		return []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//t//EN\r\nBEGIN:VEVENT\r\nUID:z\r\n" +
			"DTSTAMP:20270101T000000Z\r\nDTSTART:20270111T100000Z\r\n" + extra + "END:VEVENT\r\nEND:VCALENDAR\r\n")
	}
	at := time.Date(2027, 1, 11, 10, 0, 0, 0, time.UTC)
	for name, data := range map[string][]byte{
		"no DTEND":        event(""),
		"DTEND = DTSTART": event("DTEND:20270111T100000Z\r\n"),
		"DURATION PT0S":   event("DURATION:PT0S\r\n"),
		"daily, no DTEND": event("RRULE:FREQ=DAILY;COUNT=5\r\n"),
	} {
		cal, err := Decode(data)
		if err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			start, end time.Time
			want       bool
		}{
			{at, at.Add(time.Hour), true},                   // starts the window
			{at.Add(-time.Hour), at, false},                 // ends the window: excluded
			{at.Add(time.Minute), at.Add(time.Hour), false}, // after it
		} {
			got, err := EventInTimeRangeIn(cal, cal.Children[0], tc.start, tc.end, time.UTC)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("%s in [%s, %s) = %v, want %v", name, tc.start.Format("15:04"), tc.end.Format("15:04"), got, tc.want)
			}
		}
	}
}
