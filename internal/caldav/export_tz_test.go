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
