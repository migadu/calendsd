// White-box: local delivery must hold a REQUEST or CANCEL to the sender the
// broker established, not to the ORGANIZER written in its payload. Over HTTP
// a payload that disagrees with its sender is refused before it gets this
// far (same-organizer-in-all-components), so the delivery is driven directly.

package caldav

import (
	"encoding/xml"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/migadu/calendsd/internal/acl"
	"github.com/migadu/calendsd/internal/caldav/ical"
	"github.com/migadu/calendsd/internal/dav"
	"github.com/migadu/calendsd/internal/dav/mock"
	davxml "github.com/migadu/calendsd/internal/dav/xml"
)

func TestDeliveryHoldsPayloadToItsSender(t *testing.T) {
	email := xml.Name{Space: davxml.NSSabreDAV, Local: "email-address"}
	principals := &acl.MemoryBackend{Principals: []acl.Principal{
		{URI: "principals/user1", Props: map[xml.Name]any{email: "user1@example.org"}},
		{URI: "principals/user2", Props: map[xml.Name]any{email: "user2@example.org"}},
		{URI: "principals/user3", Props: map[xml.Name]any{email: "user3@example.org"}},
	}}
	event := func(uid, summary string) string {
		return "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//t//EN\r\n" +
			"BEGIN:VEVENT\r\nUID:" + uid + "\r\nDTSTAMP:20260101T000000Z\r\n" +
			"DTSTART:20260901T100000Z\r\nDTEND:20260901T110000Z\r\nSUMMARY:" + summary + "\r\n" +
			"ORGANIZER:mailto:user3@example.org\r\nATTENDEE:mailto:user2@example.org\r\n" +
			"END:VEVENT\r\nEND:VCALENDAR\r\n"
	}
	stored := event("theirs", "Review")
	backend := &MockSchedulingBackend{}
	backend.Calendars = []CalendarInfo{{ID: CalendarID{Calendar: "2"}, URI: "default", PrincipalURI: "principals/user2"}}
	backend.Objects = map[CalendarID]map[string]*ObjectInfo{
		{Calendar: "2"}: {"theirs.ics": {URI: "theirs.ics", CalendarData: []byte(stored)}},
	}
	root := mock.NewCollection("root")
	root.Attach(acl.NewPrincipalCollection(principals, "principals"))
	root.Attach(NewCalendarRoot(principals, backend, "calendars"))
	srv := dav.NewServer("/", root)
	schedule := &SchedulePlugin{}
	srv.AddPlugin(schedule)

	// user1 sends; the payload claims user3, the organizer of the stored
	// copy (uid "theirs") and of nothing the recipient has (uid "fresh").
	for _, uid := range []string{"theirs", "fresh"} {
		payload, err := ical.Decode([]byte(strings.Replace(event(uid, "Hijacked"), "VERSION:2.0\r\n", "VERSION:2.0\r\nMETHOD:REQUEST\r\n", 1)))
		if err != nil {
			t.Fatal(err)
		}
		msg := &ical.Message{
			UID: uid, Method: "REQUEST", Component: "VEVENT", SignificantChange: true,
			Sender: "mailto:user1@example.org", Recipient: "mailto:user2@example.org", Calendar: payload,
		}
		schedule.scheduleLocalDelivery(httptest.NewRequest("PUT", "/calendars/user1/default/x.ics", nil), msg, "principals/user2")

		if msg.ScheduleStatus != statusOrganizerMismatch {
			t.Errorf("uid %s: status = %q, want the organizer mismatch", uid, msg.ScheduleStatus)
		}
		objects := backend.Objects[CalendarID{Calendar: "2"}]
		if len(objects) != 1 || string(objects["theirs.ics"].CalendarData) != stored {
			t.Errorf("uid %s: the recipient's calendar was written: %d objects:\n%s", uid, len(objects), objects["theirs.ics"].CalendarData)
		}
	}
	if n := len(backend.Scheduling["principals/user2"]); n != 2 {
		t.Errorf("recipient inbox has %d items, want both messages there only", n)
	}
}
