package caldav_test

import (
	"testing"

	"github.com/migadu/calendsd/internal/caldav"
)

// An attendee addressed by principal href, which calendar-user-address-set
// advertises, is delivered to like one addressed by mailto:. The recipient
// side resolved mailto: only, so such an attendee got nothing
// (review-2026-12 S6).
func TestAttendeeByPrincipalHrefIsDelivered(t *testing.T) {
	principals, backend := crossDomainBackend()
	srv := itipServer("principals/user1", principals, backend, &caldav.SchedulePlugin{})
	body := vcalendar(vevent("h", oneHour, "SUMMARY:By href",
		"ORGANIZER:mailto:user1@example.org",
		"ATTENDEE;PARTSTAT=ACCEPTED:mailto:user1@example.org",
		"ATTENDEE:/principals/user2/"))
	if w := putICS(t, srv, "/calendars/user1/default/h.ics", body); w.Code != 201 {
		t.Fatalf("PUT = %d: %s", w.Code, w.Body.String())
	}
	if n := len(backend.Objects[calID("2")]); n != 1 {
		t.Errorf("the attendee addressed by href has %d objects, want the invitation", n)
	}
}
