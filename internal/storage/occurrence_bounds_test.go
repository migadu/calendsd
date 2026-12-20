package storage_test

// The time-range prefilter must keep every object a query could match
// (review-2026-12 C3, C4, C5): a series whose override is written before its
// master, an occurrence moved before the series start, and a floating event
// queried for its day in the calendar's zone. Runs against real Postgres;
// skips when the dev DB is absent.

import (
	"bytes"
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

// Rows stored with the bounds the old Denormalize computed are found and
// rewritten by RefreshOccurrences, which a dry run only counts.
func TestRefreshOccurrences(t *testing.T) {
	db := storagetest.NewDB(t, "calserver_refresh_occurrences")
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
	data := []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//t//EN\r\n" +
		"BEGIN:VEVENT\r\nUID:of\r\nDTSTAMP:20270101T000000Z\r\nRECURRENCE-ID:20270118T100000Z\r\n" +
		"DTSTART:20270119T100000Z\r\nDTEND:20270119T110000Z\r\nEND:VEVENT\r\n" +
		"BEGIN:VEVENT\r\nUID:of\r\nDTSTAMP:20270101T000000Z\r\nDTSTART:20270111T100000Z\r\n" +
		"DTEND:20270111T110000Z\r\nRRULE:FREQ=WEEKLY\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")
	for _, name := range []string{"a.ics", "b.ics", "c.ics"} {
		// One UID per object: a calendar holds one object per UID.
		one := bytes.ReplaceAll(data, []byte("UID:of"), []byte("UID:"+name))
		if _, err := backend.CreateCalendarObject(t.Context(), id, name, one); err != nil {
			t.Fatal(err)
		}
	}
	var wantFirst, wantLast int64
	if err := db.QueryRow(`SELECT firstoccurence, lastoccurence FROM calendarobjects WHERE uri = 'a.ics'`).Scan(&wantFirst, &wantLast); err != nil {
		t.Fatal(err)
	}
	// What the old code stored: the override's hour.
	oldFirst := time.Date(2027, 1, 19, 10, 0, 0, 0, time.UTC).Unix()
	mustExec(t, db, `UPDATE calendarobjects SET firstoccurence = `+strconv.FormatInt(oldFirst, 10)+
		`, lastoccurence = `+strconv.FormatInt(oldFirst+3600, 10)+` WHERE uri IN ('a.ics', 'c.ics')`)

	q := &storage.AdminQueries{DB: db}
	res, err := q.RefreshOccurrences(t.Context(), true, 2)
	if err != nil || res.Scanned != 3 || res.Stale != 2 || res.Updated != 0 {
		t.Fatalf("dry run = %+v, %v; want 3 scanned, 2 stale, 0 updated", res, err)
	}
	res, err = q.RefreshOccurrences(t.Context(), false, 2)
	if err != nil || res.Stale != 2 || res.Updated != 2 {
		t.Fatalf("refresh = %+v, %v; want 2 stale, 2 updated", res, err)
	}
	rows, err := db.Query(`SELECT firstoccurence, lastoccurence FROM calendarobjects`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var first, last int64
		if err := rows.Scan(&first, &last); err != nil {
			t.Fatal(err)
		}
		if first != wantFirst || last != wantLast {
			t.Errorf("bounds %d, %d after the refresh; want %d, %d", first, last, wantFirst, wantLast)
		}
	}
	if res, err := q.RefreshOccurrences(t.Context(), false, 2); err != nil || res.Stale != 0 {
		t.Errorf("second refresh = %+v, %v; want nothing stale", res, err)
	}
}
