// White-box: a CANCEL that names one occurrence of a room's booking, as an
// external organizer's mail client sends it, is delivered directly; a local
// organizer's change reaches the room as a REQUEST with an EXDATE instead.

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

// The room keeps the rest of the booking, with that occurrence cancelled;
// its whole copy used to be deleted.
func TestRoomCancelOfOneOccurrenceKeepsBooking(t *testing.T) {
	email := xml.Name{Space: davxml.NSCalendsd, Local: "email-address"}
	principals := &acl.MemoryBackend{Principals: []acl.Principal{
		{URI: "principals/user1", Props: map[xml.Name]any{email: "user1@example.org"}},
		{URI: "principals/resource1", Props: map[xml.Name]any{email: "resource1@example.org"}},
	}}
	stored := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//t//EN\r\n" +
		"BEGIN:VEVENT\r\nUID:weekly\r\nDTSTAMP:20260101T000000Z\r\n" +
		"DTSTART:20260901T100000Z\r\nDTEND:20260901T110000Z\r\nRRULE:FREQ=WEEKLY;COUNT=3\r\n" +
		"ORGANIZER:mailto:user1@example.org\r\n" +
		"ATTENDEE;CUTYPE=RESOURCE;PARTSTAT=ACCEPTED:mailto:resource1@example.org\r\n" +
		"END:VEVENT\r\nEND:VCALENDAR\r\n"
	backend := &MockSchedulingBackend{}
	backend.Calendars = []CalendarInfo{{ID: CalendarID{Calendar: "2"}, URI: "default", PrincipalURI: "principals/resource1"}}
	backend.Objects = map[CalendarID]map[string]*ObjectInfo{
		{Calendar: "2"}: {"weekly.ics": {URI: "weekly.ics", CalendarData: []byte(stored)}},
	}
	root := mock.NewCollection("root")
	root.Attach(acl.NewPrincipalCollection(principals, "principals"))
	root.Attach(NewCalendarRoot(principals, backend, "calendars"))
	srv := dav.NewServer("/", root)
	schedule := &SchedulePlugin{AutoSchedule: func(p string) bool { return p == "principals/resource1" }}
	srv.AddPlugin(schedule)

	payload, err := ical.Decode([]byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//t//EN\r\nMETHOD:CANCEL\r\n" +
		"BEGIN:VEVENT\r\nUID:weekly\r\nDTSTAMP:20260102T000000Z\r\nRECURRENCE-ID:20260908T100000Z\r\nSEQUENCE:1\r\n" +
		"ORGANIZER:mailto:user1@example.org\r\nATTENDEE:mailto:resource1@example.org\r\n" +
		"END:VEVENT\r\nEND:VCALENDAR\r\n"))
	if err != nil {
		t.Fatal(err)
	}
	msg := &ical.Message{
		UID: "weekly", Method: "CANCEL", Component: "VEVENT", SignificantChange: true,
		Sender: "mailto:user1@example.org", Recipient: "mailto:resource1@example.org", Calendar: payload,
	}
	schedule.scheduleLocalDelivery(httptest.NewRequest("PUT", "/calendars/user1/default/weekly.ics", nil), msg, "principals/resource1")

	obj := backend.Objects[CalendarID{Calendar: "2"}]["weekly.ics"]
	if obj == nil {
		t.Fatalf("the room's booking was deleted (status %q)", msg.ScheduleStatus)
	}
	data := strings.ReplaceAll(string(obj.CalendarData), "\r\n ", "")
	master, _, _ := strings.Cut(data, "END:VEVENT")
	if strings.Contains(master, "STATUS:CANCELLED") {
		t.Errorf("the room's series was cancelled:\n%s", data)
	}
	if !strings.Contains(data, "RECURRENCE-ID:20260908T100000Z") || strings.Count(data, "STATUS:CANCELLED") != 1 {
		t.Errorf("the occurrence is not cancelled on its own:\n%s", data)
	}
}
