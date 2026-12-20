package caldav_test

import (
	"testing"

	"github.com/migadu/calendsd/internal/caldav"
)

// A PUT with a parameter without a value ("ATTENDEE;RSVP:…") is accepted,
// as sabre accepted it; calendsd answered 400 (malformed param).
func TestPutWithValuelessParameter(t *testing.T) {
	principals, backend := crossDomainBackend()
	srv := itipServer("principals/user1", principals, backend, &caldav.SchedulePlugin{})
	body := vcalendar(vevent("v", oneHour, "SUMMARY:Legacy client",
		"ORGANIZER;X-SENT:mailto:user1@example.org",
		"ATTENDEE;PARTSTAT=ACCEPTED:mailto:user1@example.org",
		"ATTENDEE;RSVP;CN=Two:mailto:user2@example.org"))
	if w := putICS(t, srv, "/calendars/user1/default/v.ics", body); w.Code != 201 {
		t.Fatalf("PUT = %d: %s", w.Code, w.Body.String())
	}
	if n := len(backend.Objects[calID("2")]); n != 1 {
		t.Errorf("the attendee got %d objects, want the invitation", n)
	}
}
