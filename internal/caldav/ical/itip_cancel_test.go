package ical

import (
	"strings"
	"testing"
)

// A CANCEL that names one occurrence cancels that occurrence in the stored
// copy and leaves the series standing. Every VEVENT used to be marked
// cancelled, so the attendee saw the whole series as cancelled.
func TestCancelOfOneOccurrenceKeepsTheSeries(t *testing.T) {
	master := []string{
		"BEGIN:VEVENT", "UID:c1", "DTSTAMP:20260101T000000Z",
		"DTSTART;TZID=Europe/Zurich:20260301T090000", "DTEND;TZID=Europe/Zurich:20260301T100000",
		"RRULE:FREQ=DAILY;COUNT=4", "SEQUENCE:1",
		"ORGANIZER:mailto:org@example.com",
		"ATTENDEE;PARTSTAT=ACCEPTED:mailto:a@example.com",
		"END:VEVENT",
	}
	override := []string{
		"BEGIN:VEVENT", "UID:c1", "DTSTAMP:20260101T000000Z",
		"RECURRENCE-ID;TZID=Europe/Zurich:20260303T090000",
		"DTSTART;TZID=Europe/Zurich:20260303T110000", "DTEND;TZID=Europe/Zurich:20260303T120000",
		"SEQUENCE:1", "ORGANIZER:mailto:org@example.com",
		"ATTENDEE;PARTSTAT=ACCEPTED:mailto:a@example.com",
		"END:VEVENT",
	}
	cancelOf := func(rids ...string) *Message {
		var parts [][]string
		for _, rid := range rids {
			parts = append(parts, []string{
				"BEGIN:VEVENT", "UID:c1", "DTSTAMP:20260102T000000Z", "RECURRENCE-ID:" + rid,
				"SEQUENCE:2", "ORGANIZER:mailto:org@example.com",
				"ATTENDEE:mailto:a@example.com", "END:VEVENT",
			})
		}
		cal, err := Decode([]byte(strings.Replace(wrapCal(parts...), "VERSION:2.0", "VERSION:2.0\r\nMETHOD:CANCEL", 1)))
		if err != nil {
			t.Fatal(err)
		}
		return &Message{Method: "CANCEL", Calendar: cal}
	}

	existing, err := Decode([]byte(wrapCal(master, override)))
	if err != nil {
		t.Fatal(err)
	}
	// The second occurrence (in UTC: 08:00Z), which has no override, and
	// the overridden third.
	got, err := ProcessMessage(cancelOf("20260302T080000Z", "20260303T080000Z"), existing)
	if err != nil || got == nil {
		t.Fatalf("ProcessMessage = %v, %v", got, err)
	}
	cancelled := map[string]bool{}
	var masterStatus string
	for _, comp := range got.Children {
		if comp.Name != "VEVENT" {
			continue
		}
		status := ""
		if p := comp.Props.Get("STATUS"); p != nil {
			status = p.Value
		}
		rid := comp.Props.Get("RECURRENCE-ID")
		if rid == nil {
			masterStatus = status
			continue
		}
		cancelled[rid.Value] = status == "CANCELLED"
	}
	if masterStatus == "CANCELLED" {
		t.Error("the series was cancelled, not the two occurrences")
	}
	want := map[string]bool{"20260302T090000": true, "20260303T090000": true}
	if len(cancelled) != len(want) {
		t.Fatalf("overrides = %v, want the two cancelled occurrences %v", cancelled, want)
	}
	for rid := range want {
		if !cancelled[rid] {
			t.Errorf("occurrence %s not cancelled (overrides %v)", rid, cancelled)
		}
	}

	// A CANCEL without RECURRENCE-ID still cancels the whole event.
	whole, err := Decode([]byte(strings.Replace(wrapCal([]string{
		"BEGIN:VEVENT", "UID:c1", "DTSTAMP:20260102T000000Z", "SEQUENCE:2",
		"ORGANIZER:mailto:org@example.com", "END:VEVENT",
	}), "VERSION:2.0", "VERSION:2.0\r\nMETHOD:CANCEL", 1)))
	if err != nil {
		t.Fatal(err)
	}
	existing, _ = Decode([]byte(wrapCal(master)))
	got, _ = ProcessMessage(&Message{Method: "CANCEL", Calendar: whole}, existing)
	if !strings.Contains(string(EncodeLenient(got)), "STATUS:CANCELLED") {
		t.Error("a CANCEL of the event did not cancel it")
	}
}
