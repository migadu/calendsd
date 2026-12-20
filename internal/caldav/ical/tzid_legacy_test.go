package ical

import (
	"testing"
	"time"
)

// TZIDs found in production that no VTIMEZONE defines and time.LoadLocation
// cannot load: Outlook display names (localized), bare UTC offsets, and
// path-prefixed IANA names. Each made its object unparseable, out of
// calendar views and free-busy; each now resolves to the right instant.
func TestLegacyTZIDsResolve(t *testing.T) {
	// 11 July 2027, 10:00 wall clock.
	for tzid, wantUTC := range map[string]string{
		"(UTC+01:00) Amsterdam, Berlin, Bern, Rom, Stockholm, Wien": "08:00", // Europe/Amsterdam, summer
		"(UTC+01:00) Brussels, Copenhagen, Madrid, Paris":           "08:00",
		"(UTC+00:00) Dublin, Edinburgh, Lisbon, London":             "09:00", // Europe/Dublin, summer
		"Dublin, Edinburgh, Lisbon, London":                         "09:00",
		"UTC+01:00":                                                 "09:00", // fixed offsets
		"UTC+02:00":                                                 "08:00",
		"GMT-0500":                                                  "15:00",
		"GMT+0530":                                                  "04:30",
		"/freeassociation.sourceforge.net/Tzfile/Europe/Berlin":     "08:00",
		"/mozilla.org/20050126_1/America/New_York":                  "14:00",
	} {
		data := []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//t//EN\r\nBEGIN:VEVENT\r\nUID:u\r\n" +
			"DTSTAMP:20270101T000000Z\r\nDTSTART;TZID=\"" + tzid + "\":20270711T100000\r\n" +
			"DTEND;TZID=\"" + tzid + "\":20270711T110000\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")
		d, err := Denormalize(data)
		if err != nil {
			t.Errorf("%s: %v", tzid, err)
			continue
		}
		if d.FirstOccurrence == nil {
			t.Errorf("%s: no first occurrence", tzid)
			continue
		}
		if got := time.Unix(*d.FirstOccurrence, 0).UTC().Format("15:04"); got != wantUTC {
			t.Errorf("%s: starts at %s UTC, want %s", tzid, got, wantUTC)
		}
	}
}

func TestFixedOffsetTZID(t *testing.T) {
	for tzid, want := range map[string]int{
		"UTC+01:00": 3600, "GMT-0500": -18000, "GMT+0530": 19800, "UTC+2": 7200, "(UTC-03:30) Newfoundland": -12600, "UTC": 0,
	} {
		if got, ok := fixedOffsetTZID(tzid); !ok || got != want {
			t.Errorf("fixedOffsetTZID(%q) = %d, %v; want %d", tzid, got, ok, want)
		}
	}
	for _, tzid := range []string{"Europe/Berlin", "UTC+99", "GMTX", "W. Europe Standard Time"} {
		if _, ok := fixedOffsetTZID(tzid); ok {
			t.Errorf("fixedOffsetTZID(%q) accepted", tzid)
		}
	}
}
