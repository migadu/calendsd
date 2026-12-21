package ical

import (
	"fmt"
	"strings"
	"testing"
	"time"

	goical "github.com/emersion/go-ical"
)

func seriesICS(lines ...string) []byte {
	return []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//t//EN\r\nBEGIN:VEVENT\r\nUID:h\r\n" +
		"DTSTAMP:20270101T000000Z\r\nSUMMARY:Tick\r\n" + strings.Join(lines, "\r\n") +
		"\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")
}

// An hourly series begun more than the scan budget's worth of hours before
// the window expanded to nothing, though the time-range filter reported it,
// and its free-busy was the whole window (review-2026-12 C9).
func TestOldHourlySeriesExpands(t *testing.T) {
	data := seriesICS("DTSTART:20100101T000000Z", "DTEND:20100101T001500Z", "RRULE:FREQ=HOURLY")
	cal, err := Decode(data)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Date(2027, 1, 11, 0, 0, 0, 0, time.UTC)
	end := start.Add(24 * time.Hour)
	if in, err := EventInTimeRangeIn(cal, cal.Children[0], start, end, time.UTC); err != nil || !in {
		t.Fatalf("EventInTimeRange = %v, %v", in, err)
	}
	expanded, err := Expand(cal, start, end, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(expanded.Children); n != 24 {
		t.Fatalf("expanded to %d instances in a day, want 24", n)
	}
	if got := expanded.Children[0].Props.Get("DTSTART").Value; got != "20270111T000000Z" {
		t.Errorf("first instance starts %s, want 20270111T000000Z", got)
	}
	busy, err := BusyPeriods([][]byte{data}, start, end, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	if len(busy) != 24 || busy[0].End.Sub(busy[0].Start) != 15*time.Minute {
		t.Errorf("busy time = %d periods, first %v; want 24 of 15 minutes", len(busy), busy)
	}
}

// occurrencesIn lists the starts in [start, end) of the series in data: the
// ones recurrenceSetNear yields when near is set, else the ones the walk
// from DTSTART yields.
func occurrencesIn(t *testing.T, data []byte, loc *time.Location, start, end time.Time, near bool) []string {
	t.Helper()
	cal, err := Decode(data)
	if err != nil {
		t.Fatal(err)
	}
	comp := cal.Children[0]
	set, err := recurrenceSet(comp, loc)
	if near {
		set, err = recurrenceSetNear(comp, loc, start)
	}
	if err != nil {
		t.Fatal(err)
	}
	if near && set.GetDTStart().Equal(mustStart(t, comp, loc)) {
		t.Fatal("the rule was not re-anchored: the comparison would prove nothing")
	}
	var out []string
	next := set.Iterator()
	for {
		occ, ok := next()
		if !ok || !occ.Before(end) {
			return out
		}
		if !occ.Before(start) {
			out = append(out, occ.UTC().Format("20060102T150405Z"))
		}
	}
}

func mustStart(t *testing.T, comp *goical.Component, loc *time.Location) time.Time {
	t.Helper()
	dt, err := comp.Props.DateTime(goical.PropDateTimeStart, loc)
	if err != nil {
		t.Fatal(err)
	}
	return dt
}

// A re-anchored rule yields exactly the occurrences the walk from DTSTART
// does, for rules with intervals that do not divide the day, BY* filters,
// EXDATEs, an UNTIL, a COUNT, and across both time zone transitions.
func TestReanchoredRuleYieldsTheSameOccurrences(t *testing.T) {
	zurich, err := time.LoadLocation("Europe/Zurich")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		lines  []string
		window [2]string
	}{
		{"hourly", []string{"DTSTART:20260101T003000Z", "RRULE:FREQ=HOURLY"}, [2]string{"20260701T000000Z", "20260703T000000Z"}},
		{"every 7 hours", []string{"DTSTART:20260101T003000Z", "RRULE:FREQ=HOURLY;INTERVAL=7"}, [2]string{"20270301T000000Z", "20270308T000000Z"}},
		{"every 7 hours, zoned, spring", []string{"DTSTART;TZID=Europe/Zurich:20250101T013000", "RRULE:FREQ=HOURLY;INTERVAL=7"}, [2]string{"20260327T000000Z", "20260401T000000Z"}},
		{"hourly, zoned, autumn", []string{"DTSTART;TZID=Europe/Zurich:20250101T013000", "RRULE:FREQ=HOURLY"}, [2]string{"20261024T000000Z", "20261027T000000Z"}},
		{"hourly, zoned, window opens in the skipped hour", []string{"DTSTART;TZID=Europe/Zurich:20250101T023000", "RRULE:FREQ=HOURLY;INTERVAL=5"}, [2]string{"20260329T043000Z", "20260331T000000Z"}},
		{"working hours on weekdays", []string{"DTSTART;TZID=Europe/Zurich:20250106T090000", "RRULE:FREQ=HOURLY;BYHOUR=9,10,11,14;BYDAY=MO,TU,WE,TH,FR"}, [2]string{"20260323T000000Z", "20260406T000000Z"}},
		{"hourly with minutes", []string{"DTSTART:20250101T001000Z", "RRULE:FREQ=HOURLY;INTERVAL=3;BYMINUTE=0,10,50"}, [2]string{"20260301T000000Z", "20260302T000000Z"}},
		{"with exdates", []string{"DTSTART:20250101T000000Z", "RRULE:FREQ=HOURLY", "EXDATE:20260301T050000Z,20260301T060000Z"}, [2]string{"20260301T000000Z", "20260302T000000Z"}},
		{"until inside the window", []string{"DTSTART:20250101T000000Z", "RRULE:FREQ=HOURLY;UNTIL=20260301T120000Z"}, [2]string{"20260301T000000Z", "20260302T000000Z"}},
		{"count ending inside the window", []string{"DTSTART:20250101T000000Z", "RRULE:FREQ=HOURLY;COUNT=10190"}, [2]string{"20260301T000000Z", "20260302T000000Z"}},
		{"count ended before the window", []string{"DTSTART:20250101T000000Z", "RRULE:FREQ=HOURLY;COUNT=5000"}, [2]string{"20260301T000000Z", "20260302T000000Z"}},
		{"every 11 minutes", []string{"DTSTART:20260101T000500Z", "RRULE:FREQ=MINUTELY;INTERVAL=11"}, [2]string{"20260301T000000Z", "20260301T060000Z"}},
		{"minutely, zoned, spring", []string{"DTSTART;TZID=Europe/Zurich:20260101T000500", "RRULE:FREQ=MINUTELY;INTERVAL=11"}, [2]string{"20260329T000000Z", "20260329T040000Z"}},
		{"every 37 seconds", []string{"DTSTART:20260101T000005Z", "RRULE:FREQ=SECONDLY;INTERVAL=37"}, [2]string{"20260110T000000Z", "20260110T003000Z"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := seriesICS(tc.lines...)
			start, _ := time.Parse("20060102T150405Z", tc.window[0])
			end, _ := time.Parse("20060102T150405Z", tc.window[1])
			walked := occurrencesIn(t, data, zurich, start, end, false)
			near := occurrencesIn(t, data, zurich, start, end, true)
			if fmt.Sprint(near) != fmt.Sprint(walked) {
				t.Errorf("re-anchored:\n%v\nwalked from DTSTART:\n%v", near, walked)
			}
			if len(walked) == 0 && !strings.Contains(tc.name, "ended before") {
				t.Error("the window holds no occurrence: the case compares nothing")
			}
		})
	}
}

// A rule the re-anchoring does not apply to is iterated from its DTSTART.
func TestReanchorLeavesOtherRulesAlone(t *testing.T) {
	from := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	for name, lines := range map[string][]string{
		"daily":              {"DTSTART:20100101T000000Z", "RRULE:FREQ=DAILY"},
		"count with filters": {"DTSTART:20100101T000000Z", "RRULE:FREQ=HOURLY;COUNT=900000;BYHOUR=1,2"},
		"a recent series":    {"DTSTART:20261225T000000Z", "RRULE:FREQ=HOURLY"},
	} {
		cal, err := Decode(seriesICS(lines...))
		if err != nil {
			t.Fatal(err)
		}
		set, err := recurrenceSetNear(cal.Children[0], time.UTC, from)
		if err != nil {
			t.Fatal(err)
		}
		if !set.GetDTStart().Equal(mustStart(t, cal.Children[0], time.UTC)) {
			t.Errorf("%s: the rule was re-anchored to %s", name, set.GetDTStart())
		}
	}
}
