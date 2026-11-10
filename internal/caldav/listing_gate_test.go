package caldav_test

import (
	"strings"
	"testing"
)

// PROPFIND is not refused on a node the requester cannot read (its
// properties come back 403), but a Depth:1 listing must not go on to name
// what is inside: the calendars of another user's home, or the objects of
// their calendar.
func TestDepthOneDoesNotListUnreadableCollections(t *testing.T) {
	const body = `<?xml version="1.0"?><d:propfind xmlns:d="DAV:"><d:prop><d:resourcetype/></d:prop></d:propfind>`
	hrefs := func(who, path string) []string {
		t.Helper()
		srv, _, _ := availabilityServer(who)
		w := davRequest(t, srv, "PROPFIND", path, body, "Depth", "1")
		if w.Code != 207 {
			t.Fatalf("%s PROPFIND %s = %d: %s", who, path, w.Code, w.Body.String())
		}
		var out []string
		for _, part := range strings.Split(w.Body.String(), "<d:href>")[1:] {
			h, _, _ := strings.Cut(part, "</d:href>")
			out = append(out, h)
		}
		return out
	}
	// user2 shares user1's domain and may read neither user1's home nor
	// their calendar.
	if got := hrefs("principals/user2", "/calendars/user1/"); len(got) != 1 || got[0] != "/calendars/user1/" {
		t.Errorf("user2 listing user1's home sees %v, want only the home itself", got)
	}
	if got := hrefs("principals/user2", "/calendars/user1/default/"); len(got) != 1 {
		t.Errorf("user2 listing user1's calendar sees %v, want only the calendar itself", got)
	}
	// The owner still sees everything, and everyone their own home.
	if got := hrefs("principals/user1", "/calendars/user1/default/"); len(got) != 2 {
		t.Errorf("owner listing their calendar sees %v, want the calendar and its object", got)
	}
	if got := hrefs("principals/user2", "/calendars/user2/"); len(got) < 3 {
		t.Errorf("user2 listing their own home sees %v, want inbox and outbox too", got)
	}
}

// To a user of another email domain who holds no privilege on it, an
// account, a calendar or an event is answered exactly as one that does not
// exist, whatever the method. A colleague in the same domain keeps getting
// the refusal: who exists there is in every listing anyway.
func TestCrossDomainResourcesLookAbsent(t *testing.T) {
	const propfind = `<?xml version="1.0"?><d:propfind xmlns:d="DAV:"><d:prop><d:resourcetype/></d:prop></d:propfind>`
	// answer is the status and body of a request, with the name the path
	// uses replaced so an existing and a missing account can be compared.
	answer := func(who, method, path, body, name string) (int, string) {
		t.Helper()
		srv, _, _ := availabilityServer(who)
		w := davRequest(t, srv, method, path, body, "Depth", "0")
		return w.Code, strings.ReplaceAll(w.Body.String(), name, "NAME")
	}
	for _, c := range []struct{ method, suffix, body string }{
		{"PROPFIND", "/", propfind},
		{"PROPFIND", "/default/", propfind},
		{"PROPFIND", "/default/busy.ics", propfind},
		{"PROPFIND", "/inbox/", propfind},
		{"GET", "/inbox/", ""},
		{"PROPFIND", "/outbox/", propfind},
		{"GET", "/default/busy.ics", ""},
		{"GET", "/default/nothing.ics", ""},
		{"PUT", "/default/new.ics", "BEGIN:VCALENDAR\r\nEND:VCALENDAR\r\n"},
		{"DELETE", "/default/busy.ics", ""},
		{"REPORT", "/default/", `<?xml version="1.0"?><c:calendar-query xmlns:c="urn:ietf:params:xml:ns:caldav" xmlns:d="DAV:"><d:prop><d:getetag/></d:prop><c:filter><c:comp-filter name="VCALENDAR"/></c:filter></c:calendar-query>`},
	} {
		// user3 is at elsewhere.example; user1 exists, nobody does not.
		code, body := answer("principals/user3", c.method, "/calendars/user1"+c.suffix, c.body, "user1")
		wantCode, wantBody := answer("principals/user3", c.method, "/calendars/nobody"+c.suffix, c.body, "nobody")
		if code != wantCode || body != wantBody {
			t.Errorf("%s %s across domains = %d, a missing account gets %d; bodies:\n%s\n---\n%s",
				c.method, c.suffix, code, wantCode, body, wantBody)
		}
		if code != 404 {
			t.Errorf("%s %s across domains = %d, want 404", c.method, c.suffix, code)
		}
	}
	// The principal resource likewise.
	code, body := answer("principals/user3", "PROPFIND", "/principals/user1/", propfind, "user1")
	wantCode, wantBody := answer("principals/user3", "PROPFIND", "/principals/nobody/", propfind, "nobody")
	if code != wantCode || body != wantBody || code != 404 {
		t.Errorf("PROPFIND of a principal across domains = %d (%q), a missing one gets %d (%q)", code, body, wantCode, wantBody)
	}
	// Within the domain the answer is still the refusal.
	if code, _ := answer("principals/user2", "GET", "/calendars/user1/default/busy.ics", "", "user1"); code != 403 {
		t.Errorf("GET of a colleague's event = %d, want 403", code)
	}
	if code, body := answer("principals/user2", "PROPFIND", "/calendars/user1/", propfind, "user1"); code != 207 || !strings.Contains(body, "403") {
		t.Errorf("PROPFIND of a colleague's home = %d, want 207 with 403 properties", code)
	}
}
