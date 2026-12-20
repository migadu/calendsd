package storage_test

// The time-range prefilter must keep every object a query could match
// (review-2026-12 C3, C4, C5): a series whose override is written before its
// master, an occurrence moved before the series start, and a floating event
// queried for its day in the calendar's zone. Runs against real Postgres;
// skips when the dev DB is absent.

import (
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/migadu/calendsd/internal/caldav"
	"github.com/migadu/calendsd/internal/caldav/ical"
	"github.com/migadu/calendsd/internal/storage"
	"github.com/migadu/calendsd/internal/storage/storagetest"
)

func TestTimeRangeFindsEveryOccurrence(t *testing.T) {
	db := storagetest.NewDB(t, "calserver_occurrence_bounds")
	mustExec(t, db,
		`INSERT INTO calendars (synctoken, components) VALUES (1, 'VEVENT,VTODO');
		 INSERT INTO calendarinstances (calendarid, principaluri, access, uri)
		 VALUES (currval('calendars_id_seq'), 'principals/admin', 1, 'default')`)
	var calID int64
	if err := db.QueryRow(`SELECT id FROM calendars LIMIT 1`).Scan(&calID); err != nil {
		t.Fatal(err)
	}
	backend := &storage.CalDAV{DB: db}
	id := caldav.CalendarID{Calendar: strconv.FormatInt(calID, 10)}

	vevent := func(uid, props string) string {
		return "BEGIN:VEVENT\r\nUID:" + uid + "\r\nDTSTAMP:20270101T000000Z\r\n" + props + "END:VEVENT\r\n"
	}
	vcal := func(components ...string) []byte {
		out := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//t//EN\r\n"
		for _, c := range components {
			out += c
		}
		return []byte(out + "END:VCALENDAR\r\n")
	}
	objects := map[string][]byte{
		// The override comes first.
		"override-first.ics": vcal(
			vevent("of", "RECURRENCE-ID:20270118T100000Z\r\nDTSTART:20270119T100000Z\r\nDTEND:20270119T110000Z\r\n"),
			vevent("of", "DTSTART:20270111T100000Z\r\nDTEND:20270111T110000Z\r\nRRULE:FREQ=WEEKLY\r\n")),
		// The first occurrence moved three days earlier.
		"moved-early.ics": vcal(
			vevent("me", "DTSTART:20270111T100000Z\r\nDTEND:20270111T110000Z\r\nRRULE:FREQ=WEEKLY;COUNT=4\r\n"),
			vevent("me", "RECURRENCE-ID:20270111T100000Z\r\nDTSTART:20270108T100000Z\r\nDTEND:20270108T110000Z\r\n")),
		// 01:00-02:00 floating: 06:00-07:00Z in New York.
		"floating.ics": vcal(vevent("fl", "DTSTART:20270111T010000\r\nDTEND:20270111T020000\r\n")),
	}
	for name, data := range objects {
		if _, err := backend.CreateCalendarObject(t.Context(), id, name, data); err != nil {
			t.Fatalf("storing %s: %v", name, err)
		}
	}

	newYork, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	// query answers a VEVENT time-range as the calendar-query REPORT does for
	// a calendar whose calendar-timezone is New York.
	query := func(start, end time.Time) []string {
		t.Helper()
		uris, err := backend.CalendarQuery(t.Context(), id, "VEVENT", start, end)
		if err != nil {
			t.Fatal(err)
		}
		filter := caldav.CompFilter{Name: "VCALENDAR", CompFilters: []caldav.CompFilter{{
			Name: "VEVENT", TimeRange: &caldav.TimeRange{Start: start, End: end},
		}}}
		var out []string
		for _, uri := range uris {
			cal, err := ical.Decode(objects[uri])
			if err != nil {
				t.Fatal(err)
			}
			if ok, err := (&caldav.Validator{Loc: newYork}).Validate(cal, filter); err != nil {
				t.Fatalf("validating %s: %v", uri, err)
			} else if ok {
				out = append(out, uri)
			}
		}
		slices.Sort(out)
		return out
	}
	nyDay := func(m time.Month, d int) (time.Time, time.Time) {
		s := time.Date(2027, m, d, 0, 0, 0, 0, newYork)
		return s, s.AddDate(0, 0, 1)
	}
	for _, tc := range []struct {
		name  string
		month time.Month
		day   int
		want  []string
	}{
		{"a later week of the series whose override comes first", time.February, 8, []string{"override-first.ics"}},
		{"the occurrence moved before the series start", time.January, 8, []string{"moved-early.ics"}},
		// moved-early's occurrence of the 11th was moved to the 8th.
		{"the floating event's own day in New York", time.January, 11, []string{"floating.ics", "override-first.ics"}},
	} {
		start, end := nyDay(tc.month, tc.day)
		if got := query(start, end); !slices.Equal(got, tc.want) {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}
