package storage_test

// The calendar-object limits and checks, through the full server over real
// Postgres: what the column widths refuse must come back as a 403, never as
// the database's error, and a multiget into someone else's calendar must not
// read payloads. Skips when the dev DB is absent.

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/migadu/calendsd/internal/server"
	"github.com/migadu/calendsd/internal/storage/storagetest"
)

func TestMultigetOfUnreadableCalendarReadsNoPayload(t *testing.T) {
	db, qlog := storagetest.NewLoggedDB(t, "calserver_b_multiget_unreadable")
	metaCalendar(t, db, 3)
	mustExec(t, db, `INSERT INTO principals (uri, email, displayname) VALUES
		('principals/carol', 'carol@elsewhere.example', 'Carol')`)
	body := `<?xml version="1.0"?><c:calendar-multiget xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav">` +
		`<d:prop><d:getetag/><c:calendar-data/></d:prop>` +
		`<d:href>/calendars/bob/default/ev0.ics</d:href><d:href>/calendars/bob/default/ev1.ics</d:href>` +
		`<d:href>/calendars/bob/default/missing.ics</d:href></c:calendar-multiget>`
	report := func(principal, path string) string {
		t.Helper()
		srv := server.NewLoggedIn(db, server.Config{BaseURI: "/"}, principal)
		qlog.Reset()
		req := httptest.NewRequest("REPORT", path, strings.NewReader(body))
		req.Header.Set("Depth", "1")
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		if w.Code != 207 {
			t.Fatalf("REPORT as %s = %d:\n%s", principal, w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	payloadQueries := func() (n int) {
		for _, s := range qlog.Statements() {
			if strings.Contains(s, "FROM calendarobjects") && strings.Contains(s, "calendardata") {
				n++
			}
		}
		return n
	}

	out := report("principals/carol", "/calendars/carol/")
	if strings.Contains(out, "SUMMARY:Meta ev") {
		t.Fatalf("a foreign object was served:\n%s", out)
	}
	if n := strings.Count(out, "HTTP/1.1 403"); n != 2 {
		t.Errorf("%d responses answered 403, want the 2 existing objects:\n%s", n, out)
	}
	if n := strings.Count(out, "HTTP/1.1 404"); n != 1 {
		t.Errorf("%d responses answered 404, want the 1 missing object:\n%s", n, out)
	}
	if n := payloadQueries(); n != 0 {
		t.Errorf("the multiget ran %d queries reading payloads of a calendar its user may not read: %q", n, qlog.Statements())
	}

	// The owner's multiget does read them.
	out = report("principals/bob", "/calendars/bob/default/")
	if strings.Count(out, "SUMMARY:Meta ev") != 2 || payloadQueries() == 0 {
		t.Errorf("the owner's multiget should be served from the payloads:\n%s", out)
	}
}

func TestColumnLimitsAre403(t *testing.T) {
	db := storagetest.NewDB(t, "calserver_b_column_limits")
	metaCalendar(t, db, 1)
	srv := server.NewLoggedIn(db, server.Config{BaseURI: "/"}, "principals/bob")
	do := func(method, path, body string, header ...string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		for i := 0; i+1 < len(header); i += 2 {
			req.Header.Set(header[i], header[i+1])
		}
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		return w
	}
	mkcalendar := func(name, props string) int {
		t.Helper()
		return do("MKCALENDAR", "/calendars/bob/"+name+"/",
			`<?xml version="1.0"?><C:mkcalendar xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav" xmlns:A="http://apple.com/ns/ical/">`+
				`<D:set><D:prop>`+props+`</D:prop></D:set></C:mkcalendar>`).Code
	}
	event := func(uid, start string) string {
		return "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//t//EN\r\nBEGIN:VEVENT\r\nUID:" + uid +
			"\r\nDTSTAMP:20260101T000000Z\r\nDTSTART:" + start + "\r\nDURATION:PT1H\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	}
	put := func(name, body string) int {
		t.Helper()
		return do("PUT", "/calendars/bob/default/"+name, body, "Content-Type", "text/calendar").Code
	}
	comps := `<C:supported-calendar-component-set><C:comp name="VEVENT"/><C:comp name="VTODO"/><C:comp name="VJOURNAL"/></C:supported-calendar-component-set>`

	// Exactly at the column widths, in characters: everything is stored.
	atLimit := "<D:displayname>" + strings.Repeat("é", 100) + "</D:displayname>" + comps +
		"<A:calendar-color>#123456789</A:calendar-color><A:calendar-order>7</A:calendar-order>"
	if code := mkcalendar(strings.Repeat("c", 200), atLimit); code != 201 {
		t.Errorf("MKCALENDAR at the column widths = %d, want 201", code)
	}
	if code := put(strings.Repeat("n", 196)+".ics", event(strings.Repeat("u", 200), "20260901T100000Z")); code != 201 {
		t.Errorf("PUT with a 200-byte name and UID = %d, want 201", code)
	}

	// One past them: refused by the server, not by the database.
	for name, code := range map[string]int{
		"MKCALENDAR with a displayname of 101 characters": mkcalendar("a", "<D:displayname>"+strings.Repeat("d", 101)+"</D:displayname>"),
		"MKCALENDAR with a name of 201 bytes":             mkcalendar(strings.Repeat("c", 201), ""),
		"MKCALENDAR with a color of 11 characters":        mkcalendar("b", "<A:calendar-color>#1234567890</A:calendar-color>"),
		"MKCALENDAR with a non-numeric order":             mkcalendar("c", "<A:calendar-order>first</A:calendar-order>"),
		"MKCALENDAR for an unknown component":             mkcalendar("d", `<C:supported-calendar-component-set><C:comp name="BOGUS"/></C:supported-calendar-component-set>`),
		"PUT with a UID of 201 bytes":                     put("longuid.ics", event(strings.Repeat("u", 201), "20260901T100000Z")),
		"PUT with a name of 201 bytes":                    put(strings.Repeat("n", 197)+".ics", event("longname", "20260901T100000Z")),
	} {
		if code != 403 {
			t.Errorf("%s = %d, want 403", name, code)
		}
	}

	// An event after 2038 is stored and found by a time-range query there.
	if code := put("y2040.ics", event("y2040", "20400615T120000Z")); code != 201 {
		t.Fatalf("PUT of an event in 2040 = %d, want 201", code)
	}
	query := func(start, end string) string {
		t.Helper()
		w := do("REPORT", "/calendars/bob/default/",
			`<?xml version="1.0"?><c:calendar-query xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav"><d:prop><d:getetag/></d:prop>`+
				`<c:filter><c:comp-filter name="VCALENDAR"><c:comp-filter name="VEVENT"><c:time-range start="`+start+`" end="`+end+`"/>`+
				`</c:comp-filter></c:comp-filter></c:filter></c:calendar-query>`, "Depth", "1")
		if w.Code != 207 {
			t.Fatalf("calendar-query = %d:\n%s", w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	if out := query("20400101T000000Z", "20410101T000000Z"); !strings.Contains(out, "y2040.ics") {
		t.Errorf("the 2040 event is missing from a 2040 time-range:\n%s", out)
	}
	if out := query("20260101T000000Z", "20270101T000000Z"); strings.Contains(out, "y2040.ics") {
		t.Errorf("the 2040 event matched a 2026 time-range:\n%s", out)
	}

	// The same UID under a second name is refused, by PUT and by COPY.
	if code := put("y2040-again.ics", event("y2040", "20400615T120000Z")); code != 403 {
		t.Errorf("PUT of an existing UID under a new name = %d, want 403", code)
	}
	w := do("COPY", "/calendars/bob/default/y2040.ics", "", "Destination", "/calendars/bob/default/y2040-copy.ics")
	if w.Code != 403 || !strings.Contains(w.Body.String(), "no-uid-conflict") {
		t.Errorf("COPY inside the calendar = %d, want 403 no-uid-conflict:\n%s", w.Code, w.Body.String())
	}
}
