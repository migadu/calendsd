package ical

import (
	"strings"
	"testing"
	"time"

	goical "github.com/emersion/go-ical"
)

func boundsOf(t *testing.T, components ...string) (first, last time.Time) {
	t.Helper()
	data := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//t//EN\r\n" + strings.Join(components, "") + "END:VCALENDAR\r\n"
	d, err := Denormalize([]byte(data))
	if err != nil {
		t.Fatal(err)
	}
	return time.Unix(*d.FirstOccurrence, 0).UTC(), time.Unix(*d.LastOccurrence, 0).UTC()
}

func vevent(lines ...string) string {
	return "BEGIN:VEVENT\r\nUID:s\r\nDTSTAMP:20270101T000000Z\r\n" + strings.Join(lines, "\r\n") + "\r\nEND:VEVENT\r\n"
}

var (
	weeklyMaster  = vevent("DTSTART:20270111T100000Z", "DTEND:20270111T110000Z", "RRULE:FREQ=WEEKLY")
	movedOverride = vevent("RECURRENCE-ID:20270118T100000Z", "DTSTART:20270119T100000Z", "DTEND:20270119T110000Z")
)

// The series is bounded by its master wherever the override is written
// (review-2026-12 C3: an override first made the series one hour long, and
// the prefilter dropped it from every other window).
func TestBoundsComeFromTheMasterWhateverTheOrder(t *testing.T) {
	for name, comps := range map[string][]string{
		"master first":   {weeklyMaster, movedOverride},
		"override first": {movedOverride, weeklyMaster},
	} {
		first, last := boundsOf(t, comps...)
		if !first.Equal(time.Date(2027, 1, 11, 10, 0, 0, 0, time.UTC)) || !last.Equal(maxDate) {
			t.Errorf("%s: bounds %v – %v, want 2027-01-11 10:00 – the 2038 cap", name, first, last)
		}
	}

	d, err := Denormalize([]byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//t//EN\r\n" + movedOverride + weeklyMaster + "END:VCALENDAR\r\n"))
	if err != nil || d.UID != "s" || d.ComponentType != "VEVENT" {
		t.Errorf("Denormalize = %+v, %v", d, err)
	}
}

// An object of overrides only (an attendee invited to some occurrences) is
// bounded by all of them.
func TestBoundsOfOverridesOnly(t *testing.T) {
	first, last := boundsOf(t,
		vevent("RECURRENCE-ID:20270125T100000Z", "DTSTART:20270125T100000Z", "DTEND:20270125T110000Z"),
		vevent("RECURRENCE-ID:20270111T100000Z", "DTSTART:20270111T090000Z", "DTEND:20270111T100000Z"),
		vevent("RECURRENCE-ID:20270118T100000Z", "DTSTART:20270118T100000Z", "DTEND:20270118T120000Z"))
	if !first.Equal(time.Date(2027, 1, 11, 9, 0, 0, 0, time.UTC)) || !last.Equal(time.Date(2027, 1, 25, 11, 0, 0, 0, time.UTC)) {
		t.Errorf("bounds %v – %v, want 2027-01-11 09:00 – 2027-01-25 11:00", first, last)
	}
}

// An occurrence moved before the series start, or an RDATE before DTSTART,
// starts the object (review-2026-12 C4: the first occurrence was always
// DTSTART, and a query for the moved occurrence's day missed it).
func TestFirstOccurrenceBeforeDTSTART(t *testing.T) {
	early := vevent("RECURRENCE-ID:20270111T100000Z", "DTSTART:20270108T100000Z", "DTEND:20270108T110000Z")
	for name, comps := range map[string][]string{
		"infinite rule, override moved earlier": {weeklyMaster, early},
		"finite rule, override moved earlier": {vevent("DTSTART:20270111T100000Z", "DTEND:20270111T110000Z",
			"RRULE:FREQ=WEEKLY;COUNT=4"), early},
		"infinite rule, RDATE before DTSTART": {vevent("DTSTART:20270111T100000Z", "DTEND:20270111T110000Z",
			"RRULE:FREQ=WEEKLY", "RDATE:20270108T100000Z")},
	} {
		if first, _ := boundsOf(t, comps...); !first.Equal(time.Date(2027, 1, 8, 10, 0, 0, 0, time.UTC)) {
			t.Errorf("%s: first occurrence %v, want 2027-01-08 10:00", name, first)
		}
	}
}

// An occurrence an override moves to another day matches its new day only,
// not the one it was moved from.
func TestMovedOccurrenceMatchesOnlyItsNewDay(t *testing.T) {
	cal, err := Decode([]byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//t//EN\r\n" +
		vevent("DTSTART:20270111T100000Z", "DTEND:20270111T110000Z", "RRULE:FREQ=WEEKLY;COUNT=4") +
		vevent("RECURRENCE-ID:20270118T100000Z", "DTSTART:20270120T100000Z", "DTEND:20270120T110000Z") +
		"END:VCALENDAR\r\n"))
	if err != nil {
		t.Fatal(err)
	}
	master := masterComponent(cal)
	day := func(d int) (time.Time, time.Time) {
		s := time.Date(2027, 1, d, 0, 0, 0, 0, time.UTC)
		return s, s.AddDate(0, 0, 1)
	}
	for d, want := range map[int]bool{11: true, 18: false, 25: true} {
		s, e := day(d)
		if got, err := EventInTimeRangeIn(cal, master, s, e, time.UTC); err != nil || got != want {
			t.Errorf("master on the %dth = %v, %v; want %v", d, got, err, want)
		}
	}
	// Without the calendar the master still matches every rule occurrence.
	if s, e := day(18); !mustMatch(t, master, s, e) {
		t.Error("EventInTimeRange without the calendar should match the 18th")
	}
}

func mustMatch(t *testing.T, comp *goical.Component, s, e time.Time) bool {
	t.Helper()
	ok, err := EventInTimeRange(comp, s, e, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

// An infinite series with an RDATE;VALUE=PERIOD, which the recurrence set
// can't be built from, is stored with DTSTART as its first occurrence, as
// before RDATEs were looked at; it was refused.
func TestInfiniteSeriesWithPeriodRDATE(t *testing.T) {
	first, last := boundsOf(t, vevent("DTSTART:20270111T100000Z", "DTEND:20270111T110000Z",
		"RRULE:FREQ=WEEKLY", "RDATE;VALUE=PERIOD:20270113T100000Z/20270113T120000Z"))
	if !first.Equal(time.Date(2027, 1, 11, 10, 0, 0, 0, time.UTC)) || !last.Equal(maxDate) {
		t.Errorf("bounds %v – %v, want 2027-01-11 10:00 – the 2038 cap", first, last)
	}
}

// The last occurrence ends when the latest-ending one does: an early
// occurrence overridden to run for two weeks outlasts the later ones.
func TestLastOccurrenceIsTheLatestEnd(t *testing.T) {
	_, last := boundsOf(t,
		vevent("DTSTART:20270101T100000Z", "DTEND:20270101T110000Z", "RRULE:FREQ=DAILY;COUNT=3"),
		vevent("RECURRENCE-ID:20270101T100000Z", "DTSTART:20270101T100000Z", "DTEND:20270115T110000Z"))
	if want := time.Date(2027, 1, 15, 11, 0, 0, 0, time.UTC); !last.Equal(want) {
		t.Errorf("last occurrence ends %v, want %v", last, want)
	}
}
