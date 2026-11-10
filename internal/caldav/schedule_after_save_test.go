package caldav_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/migadu/calendsd/internal/acl"
	"github.com/migadu/calendsd/internal/caldav"
	"github.com/migadu/calendsd/internal/dav"
)

// failingWrite refuses every PUT and DELETE after the plugins before it
// (scheduling among them) have had their turn: the place a lost If-Match
// race or a storage error would stop the request.
type failingWrite struct{ fail bool }

func (*failingWrite) PluginName() string { return "failing-write" }
func (*failingWrite) Init(*dav.Server)   {}

func (f *failingWrite) InterceptWrite(_ *http.Request, _ string, data []byte, _ bool) ([]byte, error) {
	if f.fail {
		return nil, errors.New("the store is down")
	}
	return data, nil
}

func (f *failingWrite) BeforeUnbind(*http.Request, string) error {
	if f.fail {
		return errors.New("the store is down")
	}
	return nil
}

// Nothing reaches an attendee for a change that is not stored: their copy
// and inbox are written only after the organizer's PUT has gone through,
// and a removal tells them the event is cancelled only once it is gone.
func TestLocalDeliveryWaitsForTheOrganizersWrite(t *testing.T) {
	principals := &acl.MemoryBackend{Principals: []acl.Principal{
		emailPrincipal("user1", "user1@example.org"),
		emailPrincipal("user2", "user2@example.org"),
	}}
	backend := &caldav.MockSchedulingBackend{}
	backend.Calendars = []caldav.CalendarInfo{ownCalendar("1", "user1"), ownCalendar("2", "user2")}
	backend.Objects = map[caldav.CalendarID]map[string]*caldav.ObjectInfo{calID("1"): {}, calID("2"): {}}
	failing := &failingWrite{fail: true}
	srv := itipServer("principals/user1", principals, backend, &caldav.SchedulePlugin{}, failing)

	const path = "/calendars/user1/default/meeting.ics"
	invite := vcalendar(vevent("meeting", oneHour, "SUMMARY:Planning",
		"ORGANIZER:mailto:user1@example.org",
		"ATTENDEE;PARTSTAT=ACCEPTED:mailto:user1@example.org",
		"ATTENDEE;PARTSTAT=NEEDS-ACTION:mailto:user2@example.org"))
	attendeeHas := func() (copies, inbox int) {
		return len(backend.Objects[calID("2")]), len(backend.Scheduling["principals/user2"])
	}

	if w := putICS(t, srv, path, invite); w.Code < 400 {
		t.Fatalf("PUT with a failing store = %d, want an error", w.Code)
	}
	if copies, inbox := attendeeHas(); copies != 0 || inbox != 0 {
		t.Fatalf("a PUT that was not stored delivered to the attendee: %d copies, %d inbox items", copies, inbox)
	}

	failing.fail = false
	if w := putICS(t, srv, path, invite); w.Code != http.StatusCreated {
		t.Fatalf("PUT = %d: %s", w.Code, w.Body.String())
	}
	if copies, inbox := attendeeHas(); copies != 1 || inbox != 1 {
		t.Fatalf("after a stored PUT the attendee has %d copies and %d inbox items, want 1 and 1", copies, inbox)
	}
	// The organizer's stored object carries the outcome, not the
	// placeholder it was stored with.
	stored := backend.Objects[calID("1")]["meeting.ics"].CalendarData
	if got := scheduleStatus(stored, "ATTENDEE", "user2@example.org"); got != "1.2" {
		t.Errorf("SCHEDULE-STATUS on the organizer's object = %q, want 1.2:\n%s", got, stored)
	}

	failing.fail = true
	if w := davRequest(t, srv, "DELETE", path, ""); w.Code < 400 {
		t.Fatalf("DELETE with a failing store = %d, want an error", w.Code)
	}
	for _, obj := range backend.Objects[calID("2")] {
		if strings.Contains(string(obj.CalendarData), "STATUS:CANCELLED") {
			t.Fatalf("a DELETE that failed cancelled the attendee's copy:\n%s", obj.CalendarData)
		}
	}
	if copies, _ := attendeeHas(); copies != 1 {
		t.Fatalf("a DELETE that failed removed the attendee's copy (%d left)", copies)
	}

	failing.fail = false
	if w := davRequest(t, srv, "DELETE", path, ""); w.Code != http.StatusNoContent {
		t.Fatalf("DELETE = %d: %s", w.Code, w.Body.String())
	}
	if _, inbox := attendeeHas(); inbox != 2 {
		t.Errorf("after a DELETE that went through the attendee's inbox holds %d items, want the invitation and its cancellation", inbox)
	}
}

// The outcome of a delivery is on the organizer's object when the request
// returns, also when the client has gone away in the meantime: the event is
// stored by then, and nothing would deliver it later.
func TestLocalDeliveryHappensAfterTheClientLeft(t *testing.T) {
	principals := &acl.MemoryBackend{Principals: []acl.Principal{
		emailPrincipal("user1", "user1@example.org"),
		emailPrincipal("user2", "user2@example.org"),
	}}
	backend := &caldav.MockSchedulingBackend{}
	backend.Calendars = []caldav.CalendarInfo{ownCalendar("1", "user1"), ownCalendar("2", "user2")}
	backend.Objects = map[caldav.CalendarID]map[string]*caldav.ObjectInfo{calID("1"): {}, calID("2"): {}}
	leave := &clientLeaves{}
	srv := itipServer("principals/user1", principals, backend, &caldav.SchedulePlugin{}, leave)

	ctx, cancel := context.WithCancel(t.Context())
	leave.cancel = cancel
	req := httptest.NewRequest("PUT", "/calendars/user1/default/meeting.ics", strings.NewReader(
		vcalendar(vevent("meeting", oneHour, "SUMMARY:Planning",
			"ORGANIZER:mailto:user1@example.org",
			"ATTENDEE;PARTSTAT=ACCEPTED:mailto:user1@example.org",
			"ATTENDEE;PARTSTAT=NEEDS-ACTION:mailto:user2@example.org")))).WithContext(ctx)
	req.Header.Set("Content-Type", "text/calendar")
	srv.ServeHTTP(httptest.NewRecorder(), req)

	if n := len(backend.Objects[calID("2")]); n != 1 {
		t.Fatalf("the attendee has %d copies after the client left mid-request, want 1", n)
	}
	stored := backend.Objects[calID("1")]["meeting.ics"].CalendarData
	if got := scheduleStatus(stored, "ATTENDEE", "user2@example.org"); got != "1.2" {
		t.Errorf("SCHEDULE-STATUS on the organizer's object = %q, want 1.2:\n%s", got, stored)
	}
}

// clientLeaves cancels the request's context once the object is stored,
// before the scheduling plugin's own after-write work: it is registered
// after that plugin, but cancels from the interceptor phase, which runs
// before any write.
type clientLeaves struct{ cancel context.CancelFunc }

func (*clientLeaves) PluginName() string { return "client-leaves" }
func (*clientLeaves) Init(*dav.Server)   {}

func (c *clientLeaves) InterceptWrite(_ *http.Request, _ string, data []byte, _ bool) ([]byte, error) {
	if c.cancel != nil {
		c.cancel()
		// Long enough for anything hanging off the context's end to run
		// before the write and the after-write hooks do.
		time.Sleep(20 * time.Millisecond)
	}
	return data, nil
}
