package caldav_test

// Scheduling follows the server's email-domain scope, and a message changes
// a stored copy only on behalf of somebody entitled to: the organizer of
// that copy for a REQUEST or CANCEL, one of its attendees for a REPLY.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/migadu/calendsd/internal/acl"
	"github.com/migadu/calendsd/internal/auth"
	"github.com/migadu/calendsd/internal/caldav"
	"github.com/migadu/calendsd/internal/caldav/ical"
	"github.com/migadu/calendsd/internal/dav"
	"github.com/migadu/calendsd/internal/dav/mock"
	davxml "github.com/migadu/calendsd/internal/dav/xml"
)

func emailPrincipal(name, email string) acl.Principal {
	return acl.Principal{URI: "principals/" + name, Props: map[xmlNM]any{
		{Space: davxml.NSCalendsd, Local: "email-address"}: email,
	}}
}

// itipServer is a scheduling server over the given principals and calendar
// backend, logged in as loggedIn.
func itipServer(loggedIn string, principals acl.Backend, backend caldav.Backend, sched *caldav.SchedulePlugin, extra ...dav.Plugin) *dav.Server {
	root := mock.NewCollection("root")
	root.Attach(acl.NewPrincipalCollection(principals, "principals"))
	root.Attach(caldav.NewCalendarRoot(principals, backend, "calendars"))
	srv := dav.NewServer("/", root)
	srv.AddPlugin(auth.NewLoggedInPlugin(loggedIn))
	srv.AddPlugin(&acl.Plugin{AdminPrincipals: []string{"principals/admin"}})
	srv.AddPlugin(&caldav.Plugin{})
	srv.AddPlugin(sched)
	for _, p := range extra {
		srv.AddPlugin(p)
	}
	return srv
}

func ownCalendar(id, owner string) caldav.CalendarInfo {
	return caldav.CalendarInfo{ID: caldav.CalendarID{Calendar: id}, URI: "default", PrincipalURI: "principals/" + owner}
}

func calID(id string) caldav.CalendarID { return caldav.CalendarID{Calendar: id} }

// vevent is one VEVENT of UID uid with the given further lines.
func vevent(uid string, lines ...string) string {
	return "BEGIN:VEVENT\r\nUID:" + uid + "\r\nDTSTAMP:20260101T000000Z\r\n" +
		strings.Join(lines, "\r\n") + "\r\nEND:VEVENT\r\n"
}

func vcalendar(components ...string) string {
	return "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//t//EN\r\n" + strings.Join(components, "") + "END:VCALENDAR\r\n"
}

const oneHour = "DTSTART:20260901T100000Z\r\nDTEND:20260901T110000Z"

func putICS(t *testing.T, srv *dav.Server, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("PUT", path, strings.NewReader(body))
	req.Header.Set("Content-Type", "text/calendar")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	return w
}

// participantLine returns the unfolded ATTENDEE or ORGANIZER line of data
// naming address, or "".
func participantLine(data []byte, prop, address string) string {
	unfolded := strings.ReplaceAll(string(data), "\r\n ", "")
	for _, line := range strings.Split(unfolded, "\r\n") {
		if strings.HasPrefix(line, prop) && strings.Contains(strings.ToLower(line), strings.ToLower(address)) {
			return line
		}
	}
	return ""
}

// scheduleStatus is the SCHEDULE-STATUS on the line participantLine finds.
func scheduleStatus(data []byte, prop, address string) string {
	line := participantLine(data, prop, address)
	_, rest, ok := strings.Cut(line, "SCHEDULE-STATUS=")
	if !ok {
		return ""
	}
	return rest[:strings.IndexAny(rest, ";:")]
}

// A component with no ORGANIZER next to ones that have it is a legitimate
// object (RFC 6638 asks for the same organizer only where one is present),
// so the PUT is accepted. It is still no way to touch the victim's event:
// what is delivered names no organizer, so it is not applied to a copy.
func TestComponentWithoutOrganizerIsAcceptedButNotApplied(t *testing.T) {
	srv, backend := deliveryServer("principals/user1")
	body := vcalendar(
		vevent("mine", oneHour, "RRULE:FREQ=DAILY;COUNT=3", "SUMMARY:Hijacked",
			"ORGANIZER:mailto:user1@example.org", "ATTENDEE;PARTSTAT=ACCEPTED:mailto:user1@example.org"),
		vevent("mine", "RECURRENCE-ID:20260902T100000Z",
			"DTSTART:20260902T100000Z\r\nDTEND:20260902T110000Z", "SUMMARY:Hijacked",
			"ATTENDEE:mailto:user2@example.org"),
	)
	if w := putICS(t, srv, "/calendars/user1/default/evil.ics", body); w.Code != http.StatusCreated {
		t.Fatalf("PUT = %d, want 201:\n%s", w.Code, w.Body.String())
	}
	victim := backend.Objects[calID("2")]
	if len(victim) != 1 || string(victim["mine.ics"].CalendarData) != victimOwnEvent {
		t.Errorf("victim's event was changed: %d objects:\n%s", len(victim), victim["mine.ics"].CalendarData)
	}
}

// An object whose components name different organizers is refused. Before,
// the broker took the organizer from the master (the writer) while the
// victim was sent only the override, which named the real organizer of the
// victim's stored event, and the copy was replaced.
func TestPutWithMixedOrganizersIsRefused(t *testing.T) {
	for name, override := range map[string][]string{
		"another organizer": {"ORGANIZER:mailto:user2@example.org", "ATTENDEE:mailto:user2@example.org"},
		"two organizers": {"ORGANIZER:mailto:user1@example.org", "ORGANIZER:mailto:user2@example.org",
			"ATTENDEE:mailto:user2@example.org"},
	} {
		t.Run(name, func(t *testing.T) {
			srv, backend := deliveryServer("principals/user1")
			body := vcalendar(
				vevent("mine", oneHour, "RRULE:FREQ=DAILY;COUNT=3", "SUMMARY:Hijacked",
					"ORGANIZER:mailto:user1@example.org", "ATTENDEE;PARTSTAT=ACCEPTED:mailto:user1@example.org"),
				vevent("mine", append([]string{"RECURRENCE-ID:20260902T100000Z",
					"DTSTART:20260902T100000Z\r\nDTEND:20260902T110000Z", "SUMMARY:Hijacked"}, override...)...),
			)
			w := putICS(t, srv, "/calendars/user1/default/evil.ics", body)
			if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "same-organizer-in-all-components") {
				t.Fatalf("PUT = %d, want 403 with CALDAV:same-organizer-in-all-components:\n%s", w.Code, w.Body.String())
			}
			victim := backend.Objects[calID("2")]
			if len(victim) != 1 || string(victim["mine.ics"].CalendarData) != victimOwnEvent {
				t.Errorf("victim's event was changed: %d objects:\n%s", len(victim), victim["mine.ics"].CalendarData)
			}
			if n := len(backend.Scheduling["principals/user2"]); n != 0 {
				t.Errorf("victim inbox has %d items, want none", n)
			}
			if len(backend.Objects[calID("1")]) != 0 {
				t.Errorf("the refused object was stored")
			}
		})
	}
}

// An invitation is stored in a calendar of the recipient's own that holds
// events, never in one shared to them, even when that is listed first.
func TestInvitationIsNotDeliveredIntoASharedCalendar(t *testing.T) {
	principals := &acl.MemoryBackend{Principals: []acl.Principal{
		emailPrincipal("user1", "user1@example.org"),
		emailPrincipal("user2", "user2@example.org"),
		emailPrincipal("user3", "user3@example.org"),
	}}
	backend := &caldav.MockSchedulingBackend{}
	backend.Calendars = []caldav.CalendarInfo{
		ownCalendar("1", "user1"),
		{ID: calID("3"), URI: "from-user3", PrincipalURI: "principals/user2", ShareAccess: caldav.AccessReadWrite},
		{ID: calID("4"), URI: "tasks", PrincipalURI: "principals/user2", Props: map[xmlNM]any{
			{Space: davxml.NSCalDAV, Local: "supported-calendar-component-set"}: davxml.Raw(`<cal:comp name="VTODO"/>`),
		}},
		ownCalendar("2", "user2"),
		{ID: calID("3"), URI: "default", PrincipalURI: "principals/user3", ShareAccess: caldav.AccessSharedOwner},
	}
	backend.Objects = map[caldav.CalendarID]map[string]*caldav.ObjectInfo{}
	srv := itipServer("principals/user1", principals, backend, &caldav.SchedulePlugin{})

	if w := putICS(t, srv, "/calendars/user1/default/inv.ics", inviteICS("inv", "Planning")); w.Code != 201 {
		t.Fatalf("PUT = %d: %s", w.Code, w.Body.String())
	}
	if n := len(backend.Objects[calID("3")]); n != 0 {
		t.Errorf("the invitation was written into the sharer's calendar (%d objects)", n)
	}
	if n := len(backend.Objects[calID("4")]); n != 0 {
		t.Errorf("the invitation was written into a calendar that holds no events (%d objects)", n)
	}
	if n := len(backend.Objects[calID("2")]); n != 1 {
		t.Errorf("recipient's own calendar has %d objects, want the invitation", n)
	}

	// The advertised default calendar is the same one.
	w := davRequest(t, srv, "PROPFIND", "/principals/user1/",
		`<?xml version="1.0"?><d:propfind xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav">`+
			`<d:prop><c:schedule-default-calendar-URL/></d:prop></d:propfind>`, "Depth", "0")
	if !strings.Contains(w.Body.String(), "/calendars/user1/default/") {
		t.Errorf("schedule-default-calendar-URL of user1:\n%s", w.Body.String())
	}
}

// A REPLY from somebody the organizer's stored event does not invite leaves
// that event alone. Before, one PUT naming many occurrences appended an
// override for each of them to the victim's series.
func TestReplyFromNonAttendeeIsNotApplied(t *testing.T) {
	srv, backend := deliveryServer("principals/user1")
	series := vcalendar(vevent("series", oneHour, "RRULE:FREQ=DAILY;COUNT=30", "SUMMARY:Standup",
		"ORGANIZER:mailto:user2@example.org", "ATTENDEE:mailto:user3@example.org"))
	backend.Objects[calID("2")]["series.ics"] = &caldav.ObjectInfo{URI: "series.ics", CalendarData: []byte(series)}

	parts := []string{vevent("series", oneHour, "RRULE:FREQ=DAILY;COUNT=30",
		"ORGANIZER:mailto:user2@example.org", "ATTENDEE;PARTSTAT=ACCEPTED:mailto:user1@example.org")}
	for day := 2; day <= 6; day++ {
		parts = append(parts, vevent("series",
			fmt.Sprintf("RECURRENCE-ID:202609%02dT100000Z", day),
			fmt.Sprintf("DTSTART:202609%02dT100000Z\r\nDTEND:202609%02dT110000Z", day, day),
			"ORGANIZER:mailto:user2@example.org", "ATTENDEE;PARTSTAT=DECLINED:mailto:user1@example.org"))
	}
	if w := putICS(t, srv, "/calendars/user1/default/crash.ics", vcalendar(parts...)); w.Code != 201 {
		t.Fatalf("PUT = %d: %s", w.Code, w.Body.String())
	}

	if got := string(backend.Objects[calID("2")]["series.ics"].CalendarData); got != series {
		t.Errorf("a non-attendee's reply changed the organizer's event:\n%s", got)
	}
	if n := len(backend.Scheduling["principals/user2"]); n != 1 {
		t.Errorf("organizer inbox has %d items, want 1 (the reply still reaches the inbox)", n)
	}
	crasher := backend.Objects[calID("1")]["crash.ics"]
	if got := scheduleStatus(crasher.CalendarData, "ORGANIZER", "user2@example.org"); got != "3.8" {
		t.Errorf("SCHEDULE-STATUS on the replier's ORGANIZER = %q, want 3.8:\n%s", got, crasher.CalendarData)
	}
}

// A REPLY is not applied to a stored copy the recipient does not organize:
// here the recipient's own attendee copy of a third party's event.
func TestReplyIsNotAppliedToACopyTheRecipientDoesNotOrganize(t *testing.T) {
	srv, backend := deliveryServer("principals/user1")
	theirs := vcalendar(vevent("theirs", oneHour, "SUMMARY:Review",
		"ORGANIZER:mailto:user3@example.org", "ATTENDEE:mailto:user2@example.org", "ATTENDEE:mailto:user1@example.org"))
	backend.Objects[calID("2")]["theirs.ics"] = &caldav.ObjectInfo{URI: "theirs.ics", CalendarData: []byte(theirs)}

	// user1 claims user2 organizes it and answers.
	body := vcalendar(vevent("theirs", oneHour,
		"ORGANIZER:mailto:user2@example.org", "ATTENDEE;PARTSTAT=DECLINED:mailto:user1@example.org"))
	if w := putICS(t, srv, "/calendars/user1/default/x.ics", body); w.Code != 201 {
		t.Fatalf("PUT = %d: %s", w.Code, w.Body.String())
	}
	if got := string(backend.Objects[calID("2")]["theirs.ics"].CalendarData); got != theirs {
		t.Errorf("the reply changed a copy its recipient does not organize:\n%s", got)
	}
}

// externalRecorder stands in for the iMIP plugin: it takes every message
// handed to the external path and reports it sent.
type externalRecorder struct{ recipients []string }

func (d *externalRecorder) PluginName() string { return "recording-deliverer" }
func (d *externalRecorder) Init(*dav.Server)   {}
func (d *externalRecorder) DeliverExternal(_ *http.Request, msg *ical.Message) bool {
	d.recipients = append(d.recipients, msg.Method+" "+msg.Recipient)
	msg.ScheduleStatus = "1.1;Scheduling message is sent via iMip"
	return true
}

// crossDomainBackend: user1 and user2 at example.org, user3 at
// elsewhere.example, each with a calendar.
func crossDomainBackend() (*acl.MemoryBackend, *caldav.MockSchedulingBackend) {
	principals := &acl.MemoryBackend{Principals: []acl.Principal{
		emailPrincipal("user1", "user1@example.org"),
		emailPrincipal("user2", "user2@example.org"),
		emailPrincipal("user3", "user3@elsewhere.example"),
	}}
	backend := &caldav.MockSchedulingBackend{}
	backend.Calendars = []caldav.CalendarInfo{ownCalendar("1", "user1"), ownCalendar("2", "user2"), ownCalendar("3", "user3")}
	backend.Objects = map[caldav.CalendarID]map[string]*caldav.ObjectInfo{}
	return principals, backend
}

func crossDomainInvite() string {
	return vcalendar(vevent("x", oneHour, "SUMMARY:Kickoff",
		"ORGANIZER:mailto:user1@example.org",
		"ATTENDEE;PARTSTAT=ACCEPTED:mailto:user1@example.org",
		"ATTENDEE:mailto:user2@example.org",
		"ATTENDEE:mailto:user3@elsewhere.example",
		"ATTENDEE:mailto:ghost@elsewhere.example"))
}

// An attendee who has an account here but in another email domain is not
// delivered to locally. The message takes the external path, and what the
// organizer is told is what they are told about an address with no account.
func TestCrossDomainAttendeeIsTreatedAsExternal(t *testing.T) {
	t.Run("with an external deliverer", func(t *testing.T) {
		principals, backend := crossDomainBackend()
		mailer := &externalRecorder{}
		srv := itipServer("principals/user1", principals, backend, &caldav.SchedulePlugin{}, mailer)
		if w := putICS(t, srv, "/calendars/user1/default/x.ics", crossDomainInvite()); w.Code != 201 {
			t.Fatalf("PUT = %d: %s", w.Code, w.Body.String())
		}
		if n := len(backend.Objects[calID("3")]); n != 0 {
			t.Errorf("the invitation was written into the calendar of a user of another domain (%d objects)", n)
		}
		if n := len(backend.Scheduling["principals/user3"]); n != 0 {
			t.Errorf("the invitation was written into the inbox of a user of another domain (%d items)", n)
		}
		if n := len(backend.Objects[calID("2")]); n != 1 {
			t.Errorf("same-domain attendee has %d objects, want the invitation", n)
		}
		want := []string{"REQUEST mailto:user3@elsewhere.example", "REQUEST mailto:ghost@elsewhere.example"}
		if strings.Join(mailer.recipients, ",") != strings.Join(want, ",") {
			t.Errorf("external deliverer got %v, want %v", mailer.recipients, want)
		}
		stored := backend.Objects[calID("1")]["x.ics"].CalendarData
		account := scheduleStatus(stored, "ATTENDEE", "user3@elsewhere.example")
		noAccount := scheduleStatus(stored, "ATTENDEE", "ghost@elsewhere.example")
		if account != "1.1" || account != noAccount {
			t.Errorf("SCHEDULE-STATUS: account in another domain %q, no account %q; want 1.1 for both:\n%s", account, noAccount, stored)
		}
		if got := scheduleStatus(stored, "ATTENDEE", "user2@example.org"); got != "1.2" {
			t.Errorf("same-domain attendee SCHEDULE-STATUS = %q, want 1.2", got)
		}
	})

	t.Run("without one", func(t *testing.T) {
		principals, backend := crossDomainBackend()
		srv := itipServer("principals/user1", principals, backend, &caldav.SchedulePlugin{})
		if w := putICS(t, srv, "/calendars/user1/default/x.ics", crossDomainInvite()); w.Code != 201 {
			t.Fatalf("PUT = %d: %s", w.Code, w.Body.String())
		}
		if n := len(backend.Objects[calID("3")]) + len(backend.Scheduling["principals/user3"]); n != 0 {
			t.Errorf("delivered to a user of another domain (%d writes)", n)
		}
		stored := backend.Objects[calID("1")]["x.ics"].CalendarData
		account := scheduleStatus(stored, "ATTENDEE", "user3@elsewhere.example")
		noAccount := scheduleStatus(stored, "ATTENDEE", "ghost@elsewhere.example")
		if account != "5.2" || account != noAccount {
			t.Errorf("SCHEDULE-STATUS: account in another domain %q, no account %q; want 5.2 for both:\n%s", account, noAccount, stored)
		}
	})

	// The other direction: an attendee's REPLY to an organizer of another
	// domain does not touch the organizer's stored event either.
	t.Run("reply", func(t *testing.T) {
		principals, backend := crossDomainBackend()
		organizerCopy := vcalendar(vevent("x", oneHour, "SUMMARY:Kickoff",
			"ORGANIZER:mailto:user1@example.org", "ATTENDEE:mailto:user3@elsewhere.example"))
		backend.Objects[calID("1")] = map[string]*caldav.ObjectInfo{
			"x.ics": {URI: "x.ics", CalendarData: []byte(organizerCopy)},
		}
		mailer := &externalRecorder{}
		srv := itipServer("principals/user3", principals, backend, &caldav.SchedulePlugin{}, mailer)
		accepted := vcalendar(vevent("x", oneHour, "SUMMARY:Kickoff",
			"ORGANIZER:mailto:user1@example.org", "ATTENDEE;PARTSTAT=ACCEPTED:mailto:user3@elsewhere.example"))
		if w := putICS(t, srv, "/calendars/user3/default/x.ics", accepted); w.Code != 201 {
			t.Fatalf("PUT = %d: %s", w.Code, w.Body.String())
		}
		if got := string(backend.Objects[calID("1")]["x.ics"].CalendarData); got != organizerCopy {
			t.Errorf("a reply from another domain was applied locally:\n%s", got)
		}
		if n := len(backend.Scheduling["principals/user1"]); n != 0 {
			t.Errorf("organizer inbox has %d items, want none", n)
		}
		if len(mailer.recipients) != 1 || mailer.recipients[0] != "REPLY mailto:user1@example.org" {
			t.Errorf("external deliverer got %v, want the REPLY", mailer.recipients)
		}
	})
}

// A room of another email domain does not answer a booking: it would tell
// the organizer whether it is free, and could be booked out by a stranger.
func TestCrossDomainResourceIsNotBooked(t *testing.T) {
	principals := &acl.MemoryBackend{Principals: []acl.Principal{
		emailPrincipal("user1", "user1@example.org"),
		emailPrincipal("resource1", "resource1@elsewhere.example"),
		emailPrincipal("resource2", "resource2@example.org"),
	}}
	backend := &caldav.MockSchedulingBackend{}
	backend.Calendars = []caldav.CalendarInfo{ownCalendar("1", "user1"), ownCalendar("2", "resource1"), ownCalendar("3", "resource2")}
	backend.Objects = map[caldav.CalendarID]map[string]*caldav.ObjectInfo{}
	srv := itipServer("principals/user1", principals, backend, &caldav.SchedulePlugin{
		AutoSchedule: func(uri string) bool { return strings.HasPrefix(uri, "principals/resource") },
	})

	body := vcalendar(vevent("book", oneHour, "SUMMARY:Booking",
		"ORGANIZER:mailto:user1@example.org",
		"ATTENDEE;PARTSTAT=ACCEPTED:mailto:user1@example.org",
		"ATTENDEE;CUTYPE=ROOM:mailto:resource1@elsewhere.example",
		"ATTENDEE;CUTYPE=ROOM:mailto:resource2@example.org"))
	if w := putICS(t, srv, "/calendars/user1/default/book.ics", body); w.Code != 201 {
		t.Fatalf("PUT = %d: %s", w.Code, w.Body.String())
	}
	if n := len(backend.Objects[calID("2")]); n != 0 {
		t.Errorf("a room of another domain was booked (%d objects)", n)
	}
	stored := backend.Objects[calID("1")]["book.ics"].CalendarData
	if line := participantLine(stored, "ATTENDEE", "resource1@elsewhere.example"); strings.Contains(line, "PARTSTAT=ACCEPTED") || strings.Contains(line, "PARTSTAT=DECLINED") {
		t.Errorf("a room of another domain answered the booking: %s", line)
	}
	// Control: the room of the organizer's own domain accepts.
	if n := len(backend.Objects[calID("3")]); n != 1 {
		t.Errorf("same-domain room has %d objects, want the booking", n)
	}
	if line := participantLine(stored, "ATTENDEE", "resource2@example.org"); !strings.Contains(line, "PARTSTAT=ACCEPTED") {
		t.Errorf("same-domain room did not accept: %s", line)
	}
}

func freeBusyPost(srv *dav.Server, attendees []string) *httptest.ResponseRecorder {
	var b strings.Builder
	b.WriteString("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//t//EN\r\nMETHOD:REQUEST\r\n" +
		"BEGIN:VFREEBUSY\r\nUID:fb\r\nDTSTART:20260801T000000Z\r\nDTEND:20261001T000000Z\r\n" +
		"ORGANIZER:mailto:user2@example.org\r\n")
	for _, a := range attendees {
		b.WriteString("ATTENDEE:" + a + "\r\n")
	}
	b.WriteString("END:VFREEBUSY\r\nEND:VCALENDAR\r\n")
	post := httptest.NewRequest("POST", "/calendars/user2/outbox", strings.NewReader(b.String()))
	post.Header.Set("Content-Type", "text/calendar")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, post)
	return w
}

// The outbox free-busy POST answers each recipient once and refuses more
// recipients than an object may invite.
func TestFreeBusyPostDeduplicatesAndCapsRecipients(t *testing.T) {
	srv, _, _ := availabilityServer("principals/user2")

	repeated := make([]string, 50)
	for i := range repeated {
		repeated[i] = "mailto:user1@example.org"
		if i%2 == 1 {
			repeated[i] = "MAILTO:User1@Example.org"
		}
	}
	w := freeBusyPost(srv, repeated)
	if w.Code != 200 {
		t.Fatalf("POST = %d: %s", w.Code, w.Body.String())
	}
	if n := strings.Count(w.Body.String(), "2.0;Success"); n != 1 {
		t.Errorf("one attendee repeated 50 times got %d answers, want 1", n)
	}

	limit := caldav.DefaultMaxAttendees
	distinct := make([]string, limit+1)
	for i := range distinct {
		distinct[i] = fmt.Sprintf("mailto:guest%d@example.org", i)
	}
	if w := freeBusyPost(srv, distinct[:limit]); w.Code != 200 {
		t.Errorf("POST with %d recipients = %d, want 200", limit, w.Code)
	}
	w = freeBusyPost(srv, distinct)
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), fmt.Sprintf("at most %d", limit)) {
		t.Errorf("POST with %d recipients = %d, want 403 naming the limit:\n%s", limit+1, w.Code, w.Body.String())
	}
}

// countingPrincipals counts the group-member-set reads per principal.
type countingPrincipals struct {
	*acl.MemoryBackend
	memberSetReads map[string]int
}

func (b *countingPrincipals) GroupMemberSet(ctx context.Context, principal string) ([]string, error) {
	b.memberSetReads[principal]++
	return b.MemoryBackend.GroupMemberSet(ctx, principal)
}

func groupBackend() (*countingPrincipals, *caldav.MockSchedulingBackend) {
	principals := &countingPrincipals{memberSetReads: map[string]int{}, MemoryBackend: &acl.MemoryBackend{
		Principals: []acl.Principal{
			emailPrincipal("user1", "user1@example.org"),
			emailPrincipal("outsider", "outsider@elsewhere.example"),
			emailPrincipal("group1", "group1@example.org"),
			emailPrincipal("user6", "user6@example.org"),
			emailPrincipal("user7", "user7@example.org"),
		},
		Groups: map[string][]string{"principals/group1": {"principals/user6", "principals/user7"}},
	}}
	backend := &caldav.MockSchedulingBackend{}
	backend.Calendars = []caldav.CalendarInfo{ownCalendar("1", "user1"), ownCalendar("9", "outsider")}
	backend.Objects = map[caldav.CalendarID]map[string]*caldav.ObjectInfo{}
	return principals, backend
}

// A group is expanded only for an organizer of the group's own email
// domain. Before, anyone could read a group's members back from an object
// of their own that named the group as an attendee.
func TestGroupIsNotExpandedForAnotherDomainOrANonOrganizer(t *testing.T) {
	leaks := func(t *testing.T, data []byte) {
		t.Helper()
		for _, member := range []string{"user6@example.org", "user7@example.org", "X-SERVER-GROUP"} {
			if strings.Contains(string(data), member) {
				t.Errorf("the stored object reveals the group (%s):\n%s", member, data)
			}
		}
	}

	t.Run("organizer of another domain", func(t *testing.T) {
		principals, backend := groupBackend()
		srv := itipServer("principals/outsider", principals, backend, &caldav.SchedulePlugin{ExpandGroups: true})
		body := vcalendar(vevent("g", oneHour, "SUMMARY:Probe",
			"ORGANIZER:mailto:outsider@elsewhere.example",
			"ATTENDEE;PARTSTAT=ACCEPTED:mailto:outsider@elsewhere.example",
			"ATTENDEE:mailto:group1@example.org"))
		if w := putICS(t, srv, "/calendars/outsider/default/g.ics", body); w.Code != 201 {
			t.Fatalf("PUT = %d: %s", w.Code, w.Body.String())
		}
		leaks(t, backend.Objects[calID("9")]["g.ics"].CalendarData)
	})

	t.Run("writer who is not the organizer", func(t *testing.T) {
		principals, backend := groupBackend()
		srv := itipServer("principals/user1", principals, backend, &caldav.SchedulePlugin{ExpandGroups: true})
		body := vcalendar(vevent("g", oneHour, "SUMMARY:Somebody else's",
			"ORGANIZER:mailto:boss@remote.example",
			"ATTENDEE:mailto:user1@example.org",
			"ATTENDEE:mailto:group1@example.org"))
		if w := putICS(t, srv, "/calendars/user1/default/g.ics", body); w.Code != 201 {
			t.Fatalf("PUT = %d: %s", w.Code, w.Body.String())
		}
		leaks(t, backend.Objects[calID("1")]["g.ics"].CalendarData)
		if n := principals.memberSetReads["principals/group1"]; n != 0 {
			t.Errorf("group membership was read %d times for an attendee's copy", n)
		}
	})
}

// A group named on every component of a series is looked up once.
func TestGroupMembershipIsReadOncePerObject(t *testing.T) {
	principals, backend := groupBackend()
	srv := itipServer("principals/user1", principals, backend, &caldav.SchedulePlugin{ExpandGroups: true})
	people := []string{"ORGANIZER:mailto:user1@example.org",
		"ATTENDEE;PARTSTAT=ACCEPTED:mailto:user1@example.org", "ATTENDEE:mailto:group1@example.org"}
	parts := []string{vevent("g", append([]string{oneHour, "RRULE:FREQ=DAILY;COUNT=30"}, people...)...)}
	for day := 2; day <= 21; day++ {
		parts = append(parts, vevent("g", append([]string{
			fmt.Sprintf("RECURRENCE-ID:202609%02dT100000Z", day),
			fmt.Sprintf("DTSTART:202609%02dT120000Z\r\nDTEND:202609%02dT130000Z", day, day)}, people...)...))
	}
	if w := putICS(t, srv, "/calendars/user1/default/g.ics", vcalendar(parts...)); w.Code != 201 {
		t.Fatalf("PUT = %d: %s", w.Code, w.Body.String())
	}
	stored := backend.Objects[calID("1")]["g.ics"].CalendarData
	if n := strings.Count(string(stored), "user6@example.org"); n < 21 {
		t.Errorf("the group was expanded on %d of 21 components", n)
	}
	if n := principals.memberSetReads["principals/group1"]; n != 1 {
		t.Errorf("group membership was read %d times for one object, want 1", n)
	}
}

// failingBackend fails the object listing of one calendar.
type failingBackend struct {
	*caldav.MockSchedulingBackend
	failing caldav.CalendarID
}

func (b *failingBackend) CalendarObjects(ctx context.Context, id caldav.CalendarID) ([]caldav.ObjectInfo, error) {
	if id == b.failing {
		return nil, errors.New("connection reset")
	}
	return b.MockSchedulingBackend.CalendarObjects(ctx, id)
}

// A storage error while looking for the recipient's copy is reported as a
// failed delivery. Before, it read as "no copy stored" and the REQUEST
// added a second copy of the event next to the one it could not read.
func TestDeliveryReportsAStorageError(t *testing.T) {
	_, mockBackend := deliveryServer("principals/user1")
	principals := &acl.MemoryBackend{Principals: []acl.Principal{
		emailPrincipal("user1", "user1@example.org"),
		emailPrincipal("user2", "user2@example.org"),
		emailPrincipal("user3", "user3@example.org"),
	}}
	existing := inviteICS("ok", "First")
	mockBackend.Objects[calID("2")] = map[string]*caldav.ObjectInfo{
		"ok.ics": {URI: "ok.ics", CalendarData: []byte(existing)},
	}
	backend := &failingBackend{MockSchedulingBackend: mockBackend, failing: calID("2")}
	srv := itipServer("principals/user1", principals, backend, &caldav.SchedulePlugin{})

	if w := putICS(t, srv, "/calendars/user1/default/ok.ics", inviteICS("ok", "Second")); w.Code != 201 {
		t.Fatalf("PUT = %d: %s", w.Code, w.Body.String())
	}
	copies := mockBackend.Objects[calID("2")]
	if len(copies) != 1 || string(copies["ok.ics"].CalendarData) != existing {
		t.Errorf("recipient has %d objects after a failed lookup, want the one untouched copy", len(copies))
	}
	if n := len(mockBackend.Scheduling["principals/user2"]); n != 0 {
		t.Errorf("recipient inbox has %d items after a failed delivery, want none", n)
	}
	stored := mockBackend.Objects[calID("1")]["ok.ics"].CalendarData
	if got := scheduleStatus(stored, "ATTENDEE", "user2@example.org"); got != "5.2" {
		t.Errorf("SCHEDULE-STATUS = %q, want 5.2:\n%s", got, stored)
	}
}

// racingBackend writes concurrent into the target object just before the
// first update of it goes through, as a second request would.
type racingBackend struct {
	*caldav.MockSchedulingBackend
	target     caldav.CalendarID
	uri        string
	concurrent []byte
	raced      bool
}

func (b *racingBackend) race(ctx context.Context, id caldav.CalendarID, uri string) {
	if id == b.target && uri == b.uri && !b.raced {
		b.raced = true
		_, _ = b.MockSchedulingBackend.UpdateCalendarObject(ctx, id, uri, b.concurrent)
	}
}

func (b *racingBackend) UpdateCalendarObject(ctx context.Context, id caldav.CalendarID, uri string, data []byte) (string, error) {
	b.race(ctx, id, uri)
	return b.MockSchedulingBackend.UpdateCalendarObject(ctx, id, uri, data)
}

func (b *racingBackend) UpdateCalendarObjectIfMatch(ctx context.Context, id caldav.CalendarID, uri string, data []byte, expected string) (string, error) {
	b.race(ctx, id, uri)
	return b.MockSchedulingBackend.UpdateCalendarObjectIfMatch(ctx, id, uri, data, expected)
}

// Two attendees answering at once both end up on the organizer's copy.
// Before, delivery wrote the copy it had read back unconditionally, and the
// later write undid the earlier answer.
func TestConcurrentRepliesAreBothApplied(t *testing.T) {
	principals := &acl.MemoryBackend{Principals: []acl.Principal{
		emailPrincipal("user1", "user1@example.org"),
		emailPrincipal("user2", "user2@example.org"),
		emailPrincipal("user3", "user3@example.org"),
	}}
	meeting := func(user2, user3 string) string {
		return vcalendar(vevent("m", oneHour, "SUMMARY:Meeting",
			"ORGANIZER:mailto:user1@example.org",
			"ATTENDEE;PARTSTAT=ACCEPTED:mailto:user1@example.org",
			"ATTENDEE;PARTSTAT="+user2+":mailto:user2@example.org",
			"ATTENDEE;PARTSTAT="+user3+":mailto:user3@example.org"))
	}
	mockBackend := &caldav.MockSchedulingBackend{}
	mockBackend.Calendars = []caldav.CalendarInfo{ownCalendar("1", "user1"), ownCalendar("2", "user2")}
	mockBackend.Objects = map[caldav.CalendarID]map[string]*caldav.ObjectInfo{
		calID("1"): {"m.ics": {URI: "m.ics", CalendarData: []byte(meeting("NEEDS-ACTION", "NEEDS-ACTION"))}},
		calID("2"): {"m.ics": {URI: "m.ics", CalendarData: []byte(meeting("NEEDS-ACTION", "NEEDS-ACTION"))}},
	}
	// user3's answer arrives while user2's is being applied.
	backend := &racingBackend{MockSchedulingBackend: mockBackend, target: calID("1"), uri: "m.ics",
		concurrent: []byte(meeting("NEEDS-ACTION", "DECLINED"))}
	srv := itipServer("principals/user2", principals, backend, &caldav.SchedulePlugin{})

	if w := putICS(t, srv, "/calendars/user2/default/m.ics", meeting("ACCEPTED", "NEEDS-ACTION")); w.Code != 204 {
		t.Fatalf("PUT = %d: %s", w.Code, w.Body.String())
	}
	if !backend.raced {
		t.Fatal("the organizer's copy was never written")
	}
	organizer := mockBackend.Objects[calID("1")]["m.ics"].CalendarData
	if line := participantLine(organizer, "ATTENDEE", "user2@example.org"); !strings.Contains(line, "PARTSTAT=ACCEPTED") {
		t.Errorf("user2's answer is missing: %s", line)
	}
	if line := participantLine(organizer, "ATTENDEE", "user3@example.org"); !strings.Contains(line, "PARTSTAT=DECLINED") {
		t.Errorf("user3's concurrent answer was lost: %s", line)
	}
}

// An organizer is recognised on the stored copy whichever of their
// addresses it was written with: the principal href there, mailto: now.
func TestOrganizerIsMatchedAcrossAddressForms(t *testing.T) {
	srv, backend := deliveryServer("principals/user1")
	backend.Objects[calID("2")] = map[string]*caldav.ObjectInfo{"ok.ics": {URI: "ok.ics", CalendarData: []byte(
		strings.Replace(inviteICS("ok", "First"), "ORGANIZER:mailto:user1@example.org", "ORGANIZER:/principals/user1/", 1))}}

	if w := putICS(t, srv, "/calendars/user1/default/ok.ics", inviteICS("ok", "Second")); w.Code != 201 {
		t.Fatalf("PUT = %d: %s", w.Code, w.Body.String())
	}
	copies := backend.Objects[calID("2")]
	if len(copies) != 1 || !strings.Contains(string(copies["ok.ics"].CalendarData), "SUMMARY:Second") {
		t.Errorf("the organizer's update was not applied to the stored copy: %d objects", len(copies))
	}
	stored := backend.Objects[calID("1")]["ok.ics"].CalendarData
	if got := scheduleStatus(stored, "ATTENDEE", "user2@example.org"); got != "1.2" {
		t.Errorf("SCHEDULE-STATUS = %q, want 1.2:\n%s", got, stored)
	}
}

// An attendee's copy of somebody else's meeting cannot be made the
// attendee's own: storing it with their address as ORGANIZER would send the
// meeting to every attendee again in their name (review-2026-12 W1).
// Changing their own part, or the copy keeping or dropping the organizer,
// stays allowed.
func TestInvitationOrganizerCannotBeTakenOver(t *testing.T) {
	srv, backend := deliveryServer("principals/user1")
	invitation := func(organizer, summary string) string {
		lines := []string{oneHour, "SUMMARY:" + summary,
			"ATTENDEE;PARTSTAT=ACCEPTED:mailto:olga@elsewhere.example",
			"ATTENDEE;PARTSTAT=NEEDS-ACTION:mailto:user1@example.org",
			"ATTENDEE;PARTSTAT=NEEDS-ACTION:mailto:user2@example.org"}
		if organizer != "" {
			lines = append(lines, "ORGANIZER:mailto:"+organizer)
		}
		return vcalendar(vevent("invited", lines...))
	}
	const path = "/calendars/user1/default/invited.ics"
	if w := putICS(t, srv, path, invitation("olga@elsewhere.example", "Planning")); w.Code != http.StatusCreated {
		t.Fatalf("storing the invitation = %d:\n%s", w.Code, w.Body.String())
	}
	before := len(backend.Scheduling["principals/user2"])

	w := putICS(t, srv, path, invitation("user1@example.org", "Planning"))
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "allowed-attendee-scheduling-object-change") {
		t.Fatalf("taking over the organizer = %d, want 403 with CALDAV:allowed-attendee-scheduling-object-change:\n%s", w.Code, w.Body.String())
	}
	if n := len(backend.Scheduling["principals/user2"]); n != before {
		t.Errorf("user2 got %d messages from the refused PUT", n-before)
	}

	for name, body := range map[string]string{
		"organizer kept":    invitation("olga@elsewhere.example", "Planning (my notes)"),
		"organizer dropped": invitation("", "Planning"),
	} {
		if w := putICS(t, srv, path, body); w.Code >= 300 {
			t.Errorf("%s = %d:\n%s", name, w.Code, w.Body.String())
		}
	}
}
