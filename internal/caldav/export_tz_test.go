package caldav

import (
	"bytes"
	"strings"
	"testing"

	goical "github.com/emersion/go-ical"
)

// review-2026-12 C6: Outlook reuses TZID:Customized Time Zone with different
// rules in different objects, and the export kept only the first object's, so
// the second event came out at the wrong times.
func TestExportKeepsClashingTimezonesApart(t *testing.T) {
	object := func(uid, offset string) []byte {
		return []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//t//EN\r\n" +
			"BEGIN:VTIMEZONE\r\nTZID:Customized Time Zone\r\nBEGIN:STANDARD\r\n" +
			"DTSTART:16010101T000000\r\nTZOFFSETFROM:" + offset + "\r\nTZOFFSETTO:" + offset + "\r\n" +
			"END:STANDARD\r\nEND:VTIMEZONE\r\n" +
			"BEGIN:VEVENT\r\nUID:" + uid + "\r\nDTSTAMP:20260101T000000Z\r\n" +
			"DTSTART;TZID=Customized Time Zone:20260601T100000\r\n" +
			"DTEND;TZID=Customized Time Zone:20260601T110000\r\n" +
			"BEGIN:VALARM\r\nACTION:DISPLAY\r\nDESCRIPTION:x\r\nTRIGGER;VALUE=DATE-TIME:20260601T090000Z\r\nEND:VALARM\r\n" +
			"END:VEVENT\r\nEND:VCALENDAR\r\n")
	}
	merged, err := mergeCalendars(CalendarInfo{}, [][]byte{
		object("a", "+0100"), object("b", "-0500"), object("c", "+0100"), object("d", "-0500"),
	})
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := goical.NewEncoder(&buf).Encode(merged); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	if n := strings.Count(out, "BEGIN:VTIMEZONE"); n != 2 {
		t.Errorf("%d VTIMEZONEs exported, want 2:\n%s", n, out)
	}
	tzOf := map[string]string{}
	for _, ev := range merged.Children {
		if ev.Name != goical.CompEvent {
			continue
		}
		tzOf[ev.Props.Get("UID").Value] = ev.Props.Get("DTSTART").Params.Get("TZID")
	}
	if tzOf["a"] != "Customized Time Zone" || tzOf["c"] != tzOf["a"] {
		t.Errorf("the +0100 events: %v", tzOf)
	}
	if tzOf["b"] != "Customized Time Zone (2)" || tzOf["d"] != tzOf["b"] {
		t.Errorf("the -0500 events: %v", tzOf)
	}
	if !strings.Contains(out, "TZID:Customized Time Zone (2)\r\nBEGIN:STANDARD\r\nDTSTART:16010101T000000\r\nTZOFFSETFROM:-0500") {
		t.Errorf("the renamed zone does not carry the -0500 rules:\n%s", out)
	}
	if !strings.Contains(out, "DTEND;TZID=Customized Time Zone (2):20260601T110000") {
		t.Errorf("DTEND not renamed:\n%s", out)
	}
}

// An IANA TZID keeps its name whatever rules each object carries under it:
// clients and the server's own generated VTIMEZONEs differ in start year and
// names, and importers resolve the zone by name. A zone without a TZID is
// kept once and never renamed (it used to panic the export).
func TestExportKeepsIANAZoneNames(t *testing.T) {
	object := func(uid, tzid, start string) []byte {
		tzprop := ""
		if tzid != "" {
			tzprop = "TZID:" + tzid + "\r\n"
		}
		return []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//t//EN\r\n" +
			"BEGIN:VTIMEZONE\r\n" + tzprop + "BEGIN:STANDARD\r\n" +
			"DTSTART:" + start + "\r\nTZOFFSETFROM:+0200\r\nTZOFFSETTO:+0100\r\n" +
			"END:STANDARD\r\nEND:VTIMEZONE\r\n" +
			"BEGIN:VEVENT\r\nUID:" + uid + "\r\nDTSTAMP:20260101T000000Z\r\n" +
			"DTSTART;TZID=Europe/Zurich:20260601T100000\r\n" +
			"END:VEVENT\r\nEND:VCALENDAR\r\n")
	}
	merged, err := mergeCalendars(CalendarInfo{}, [][]byte{
		object("a", "Europe/Zurich", "19701025T030000"), object("b", "Europe/Zurich", "19811025T030000"),
		object("c", "", "19700101T000000"), object("d", "", "19800101T000000"),
	})
	if err != nil {
		t.Fatal(err)
	}
	zones := 0
	for _, c := range merged.Children {
		switch c.Name {
		case goical.CompTimezone:
			zones++
			if p := c.Props.Get("TZID"); p != nil && p.Value != "Europe/Zurich" {
				t.Errorf("zone exported as %q", p.Value)
			}
		case goical.CompEvent:
			if tz := c.Props.Get("DTSTART").Params.Get("TZID"); tz != "Europe/Zurich" {
				t.Errorf("event %s points at %q", c.Props.Get("UID").Value, tz)
			}
		}
	}
	if zones != 2 {
		t.Errorf("%d VTIMEZONEs exported, want 2 (one Europe/Zurich, one without TZID)", zones)
	}
}
