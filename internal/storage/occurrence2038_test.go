package storage_test

// Events past 19 January 2038, where Unix time leaves the range of the int4
// firstoccurence/lastoccurence columns: they must store, and time-range
// queries on either side of that date must still find them. Runs against
// real Postgres; skips when the dev DB is absent.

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

func TestEventsPast2038StoreAndQuery(t *testing.T) {
	db := storagetest.NewDB(t, "calserver_occurrence2038")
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

	event := func(uid, props string) []byte {
		return []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//t//EN\r\n" +
			"BEGIN:VEVENT\r\nUID:" + uid + "\r\nDTSTAMP:20260101T000000Z\r\n" + props +
			"END:VEVENT\r\nEND:VCALENDAR\r\n")
	}
	objects := map[string][]byte{
		"y2026.ics":     event("y2026", "DTSTART:20260715T120000Z\r\nDTEND:20260715T130000Z\r\n"),
		"y2040.ics":     event("y2040", "DTSTART:20400615T120000Z\r\nDTEND:20400615T130000Z\r\n"),
		"spanning.ics":  event("spanning", "DTSTART:20370601T000000Z\r\nDTEND:20450601T000000Z\r\n"),
		"allday.ics":    event("allday", "DTSTART;VALUE=DATE:20380210\r\nDTEND;VALUE=DATE:20380211\r\n"),
		"count30.ics":   event("count30", "DTSTART:20200301T090000Z\r\nDURATION:PT1H\r\nRRULE:FREQ=YEARLY;COUNT=30\r\n"),
		"until2045.ics": event("until2045", "DTSTART:20200401T090000Z\r\nDURATION:PT1H\r\nRRULE:FREQ=YEARLY;UNTIL=20450401T090000Z\r\n"),
		"forever.ics":   event("forever", "DTSTART:20200501T090000Z\r\nDURATION:PT1H\r\nRRULE:FREQ=YEARLY\r\n"),
	}
	for name, data := range objects {
		if _, err := backend.CreateCalendarObject(t.Context(), id, name, data); err != nil {
			t.Fatalf("storing %s: %v", name, err)
		}
	}
	// An update takes the same path as a create.
	if _, err := backend.UpdateCalendarObject(t.Context(), id, "y2040.ics", objects["y2040.ics"]); err != nil {
		t.Fatalf("updating y2040.ics: %v", err)
	}
	etag, err := backend.UpdateCalendarObject(t.Context(), id, "spanning.ics", objects["spanning.ics"])
	if err != nil {
		t.Fatalf("updating spanning.ics: %v", err)
	}
	if _, err := backend.UpdateCalendarObjectIfMatch(t.Context(), id, "spanning.ics", objects["spanning.ics"], etag); err != nil {
		t.Fatalf("conditionally updating spanning.ics: %v", err)
	}

	// The stored bounds fit the column; a clamped one sits at its maximum.
	var first, last int64
	if err := db.QueryRow(`SELECT firstoccurence, lastoccurence FROM calendarobjects WHERE uri = 'y2040.ics'`).Scan(&first, &last); err != nil {
		t.Fatal(err)
	}
	if first != 2147483647 || last != 2147483647 {
		t.Errorf("y2040.ics bounds = %d, %d; want both clamped to 2147483647", first, last)
	}

	// query answers a VEVENT time-range the way the calendar-query REPORT
	// does: the SQL prefilter picks candidates, the validator decides.
	query := func(start, end time.Time) []string {
		t.Helper()
		uris, err := backend.CalendarQuery(t.Context(), id, "VEVENT", start, end)
		if err != nil {
			t.Fatalf("CalendarQuery %v-%v: %v", start, end, err)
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
			ok, err := (&caldav.Validator{}).Validate(cal, filter)
			if err != nil {
				t.Fatalf("validating %s: %v", uri, err)
			}
			if ok {
				out = append(out, uri)
			}
		}
		slices.Sort(out)
		return out
	}
	day := func(y, m, d int) time.Time { return time.Date(y, time.Month(m), d, 0, 0, 0, 0, time.UTC) }
	for _, tc := range []struct {
		name       string
		start, end time.Time
		want       []string
	}{
		{"before 2038", day(2026, 7, 1), day(2026, 8, 1), []string{"y2026.ics"}},
		{"2037, before the column overflows", day(2037, 1, 1), day(2038, 1, 1),
			[]string{"count30.ics", "forever.ics", "spanning.ics", "until2045.ics"}},
		{"across 2038", day(2037, 12, 1), day(2038, 3, 1), []string{"allday.ics", "spanning.ics"}},
		{"after 2038", day(2040, 1, 1), day(2041, 1, 1),
			[]string{"count30.ics", "forever.ics", "spanning.ics", "until2045.ics", "y2040.ics"}},
		{"after every finite series", day(2050, 1, 1), day(2051, 1, 1), []string{"forever.ics"}},
		{"open start", time.Time{}, day(2027, 1, 1),
			[]string{"count30.ics", "forever.ics", "until2045.ics", "y2026.ics"}},
		{"open end", day(2046, 1, 1), time.Time{}, []string{"count30.ics", "forever.ics"}},
	} {
		if got := query(tc.start, tc.end); !slices.Equal(got, tc.want) {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}

	// A window that ends before the clamped events begin does not even list
	// them as candidates.
	uris, err := backend.CalendarQuery(t.Context(), id, "VEVENT", day(2026, 7, 1), day(2026, 8, 1))
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(uris, "y2040.ics") || slices.Contains(uris, "allday.ics") {
		t.Errorf("prefilter for a 2026 window lists events that start after 2038: %v", uris)
	}

	// The doctor re-derives the bounds; a clamped column is not stale.
	report, err := (&storage.AdminQueries{DB: db}).Doctor(t.Context(), 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range report.Findings {
		if f.Check == "stale-denormalized-columns" {
			t.Errorf("doctor reports a clamped bound as stale: %s: %s", f.Subject, f.Detail)
		}
	}
}
