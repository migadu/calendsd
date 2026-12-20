package ical

import (
	"strings"
	"testing"
	"time"
)

// An hourly series begun more than the scan budget's worth of hours before
// the window expanded to nothing, though EventInTimeRange calls it a match.
// It now comes back as stored (review-2026-12 C9).
func TestOldHourlySeriesIsNotExpandedToNothing(t *testing.T) {
	data := []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//t//EN\r\nBEGIN:VEVENT\r\nUID:h\r\n" +
		"DTSTAMP:20270101T000000Z\r\nDTSTART:20100101T000000Z\r\nDTEND:20100101T001500Z\r\n" +
		"RRULE:FREQ=HOURLY\r\nSUMMARY:Tick\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")
	cal, err := Decode(data)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Date(2027, 1, 11, 0, 0, 0, 0, time.UTC)
	end := start.Add(24 * time.Hour)
	in, err := EventInTimeRangeIn(cal, cal.Children[0], start, end, time.UTC)
	if err != nil || !in {
		t.Fatalf("EventInTimeRange = %v, %v", in, err)
	}
	expanded, err := Expand(cal, start, end, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	got := string(EncodeLenient(expanded))
	if !strings.Contains(got, "SUMMARY:Tick") {
		t.Errorf("the series expanded to nothing:\n%s", got)
	}

	// A series the walk does reach still expands into instances.
	recent := strings.Replace(string(data), "DTSTART:20100101T000000Z\r\nDTEND:20100101T001500Z", "DTSTART:20261201T000000Z\r\nDTEND:20261201T001500Z", 1)
	cal, err = Decode([]byte(recent))
	if err != nil {
		t.Fatal(err)
	}
	expanded, err = Expand(cal, start, end, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(expanded.Children); n != 24 {
		t.Errorf("a recent hourly series expanded to %d instances in a day, want 24", n)
	}
}
