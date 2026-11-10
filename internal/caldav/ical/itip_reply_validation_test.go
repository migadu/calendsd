package ical

import (
	"fmt"
	"testing"
	"time"

	goical "github.com/emersion/go-ical"
)

// longSeries is the organizer's copy of a daily series long enough to cut
// hundreds of occurrences out of, with attendee A invited.
func longSeries() []string {
	return []string{
		"BEGIN:VEVENT", "UID:rp", "DTSTAMP:20260101T000000Z",
		"DTSTART:20260301T090000Z", "DTEND:20260301T100000Z",
		"RRULE:FREQ=DAILY;COUNT=400",
		"ORGANIZER:mailto:org@example.org",
		"ATTENDEE;PARTSTAT=NEEDS-ACTION;RSVP=TRUE:mailto:a@example.org",
		"END:VEVENT",
	}
}

// replyForInstances is a REPLY from replier accepting n consecutive
// occurrences of longSeries, one VEVENT each.
func replyForInstances(t *testing.T, replier string, n int) *Message {
	t.Helper()
	parts := [][]string{{"METHOD:REPLY"}}
	first := time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)
	for i := 0; i < n; i++ {
		parts = append(parts, []string{
			"BEGIN:VEVENT", "UID:rp", "DTSTAMP:20260101T000000Z",
			"RECURRENCE-ID:" + first.AddDate(0, 0, i).Format("20060102T150405Z"),
			"ORGANIZER:mailto:org@example.org",
			fmt.Sprintf("ATTENDEE;PARTSTAT=ACCEPTED:%s", replier),
			"END:VEVENT",
		})
	}
	reply, err := Decode([]byte(wrapCal(parts...)))
	if err != nil {
		t.Fatal(err)
	}
	return &Message{Method: "REPLY", Sender: replier, Calendar: reply}
}

func countEvents(cal *goical.Calendar) int {
	n := 0
	for _, comp := range cal.Children {
		if comp.Name == goical.CompEvent {
			n++
		}
	}
	return n
}

// A REPLY from somebody the series does not invite used to add one VEVENT
// per occurrence it named to the organizer's copy.
func TestReplyFromNonAttendeeAddsNoOverrides(t *testing.T) {
	existing, err := Decode([]byte(wrapCal(longSeries())))
	if err != nil {
		t.Fatal(err)
	}
	updated, err := ProcessMessage(replyForInstances(t, "mailto:mallory@example.org", 300), existing)
	if err != nil || updated == nil {
		t.Fatalf("ProcessMessage = %v, %v", updated, err)
	}
	if n := countEvents(updated); n != 1 {
		t.Errorf("stored series has %d VEVENTs after a non-attendee's reply, want 1", n)
	}
}

// An attendee's reply is applied to at most maxReplyInstances occurrences.
func TestReplyInstancesAreCapped(t *testing.T) {
	existing, err := Decode([]byte(wrapCal(longSeries())))
	if err != nil {
		t.Fatal(err)
	}
	updated, err := ProcessMessage(replyForInstances(t, "mailto:a@example.org", 300), existing)
	if err != nil || updated == nil {
		t.Fatalf("ProcessMessage = %v, %v", updated, err)
	}
	if n := countEvents(updated); n != 1+maxReplyInstances {
		t.Errorf("stored series has %d VEVENTs, want the master plus %d overrides", n, maxReplyInstances)
	}
	// The ones that were cut carry the answer, each for its own occurrence.
	if ps := partStatAt(t, updated, "20260301T090000Z"); ps != "ACCEPTED" {
		t.Errorf("first replied occurrence PARTSTAT = %q, want ACCEPTED", ps)
	}
	if ps, _ := attendeePartStat(eventByRID(updated, ""), "a@example.org"); ps != "NEEDS-ACTION" {
		t.Errorf("master PARTSTAT = %q, want it untouched", ps)
	}
}

// One reply naming the same occurrence twice, and one the series does not
// have, cuts exactly the occurrences that exist, once.
func TestReplyCutsEachOccurrenceOnce(t *testing.T) {
	existing, err := Decode([]byte(wrapCal(longSeries())))
	if err != nil {
		t.Fatal(err)
	}
	ev := func(rid string) []string {
		return []string{
			"BEGIN:VEVENT", "UID:rp", "DTSTAMP:20260101T000000Z", "RECURRENCE-ID" + rid,
			"ORGANIZER:mailto:org@example.org", "ATTENDEE;PARTSTAT=DECLINED:mailto:a@example.org", "END:VEVENT",
		}
	}
	reply, err := Decode([]byte(wrapCal([]string{"METHOD:REPLY"},
		ev(":20260305T090000Z"),
		ev(";TZID=Europe/Zurich:20260305T100000"), // the same instant, written differently
		ev(":20260306T120000Z"),                   // no such occurrence
		ev(":20260310T090000Z"),
	)))
	if err != nil {
		t.Fatal(err)
	}
	updated, err := ProcessMessage(&Message{Method: "REPLY", Sender: "mailto:a@example.org", Calendar: reply}, existing)
	if err != nil || updated == nil {
		t.Fatalf("ProcessMessage = %v, %v", updated, err)
	}
	if n := countEvents(updated); n != 3 {
		t.Errorf("stored series has %d VEVENTs, want the master plus 2 overrides", n)
	}
	for _, rid := range []string{"20260305T090000Z", "20260310T090000Z"} {
		if ps := partStatAt(t, updated, rid); ps != "DECLINED" {
			t.Errorf("occurrence %s PARTSTAT = %q, want DECLINED", rid, ps)
		}
	}
}

// A reply whose ATTENDEE is not its sender would answer for someone else.
func TestReplyForAnotherAttendeeIsNotApplied(t *testing.T) {
	existing, err := Decode([]byte(wrapCal(longSeries())))
	if err != nil {
		t.Fatal(err)
	}
	msg := replyForInstances(t, "mailto:a@example.org", 1)
	msg.Sender = "mailto:mallory@example.org"
	updated, err := ProcessMessage(msg, existing)
	if err != nil {
		t.Fatal(err)
	}
	if updated != nil {
		t.Errorf("a reply sent by mallory for a@example.org was applied")
	}
	if n := countEvents(existing); n != 1 {
		t.Errorf("stored series has %d VEVENTs, want 1", n)
	}
}
