package caldav_test

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/migadu/calendsd/internal/acl"
	"github.com/migadu/calendsd/internal/auth"
	"github.com/migadu/calendsd/internal/caldav"
	"github.com/migadu/calendsd/internal/dav"
	"github.com/migadu/calendsd/internal/dav/mock"
)

// newAutoScheduleServer builds a server with an organizer (user1) and an
// auto-scheduling resource principal (resource1), each with one calendar.
func newAutoScheduleServer() (*dav.Server, *caldav.MockSchedulingBackend) {
	principals := &acl.MemoryBackend{Principals: []acl.Principal{
		{URI: "principals/user1", Props: map[xmlNM]any{
			{Space: "urn:calendsd", Local: "email-address"}: "user1@example.org",
		}},
		{URI: "principals/resource1", Props: map[xmlNM]any{
			{Space: "urn:calendsd", Local: "email-address"}: "resource1@example.org",
		}},
	}}
	backend := &caldav.MockSchedulingBackend{}
	backend.Calendars = []caldav.CalendarInfo{
		{ID: caldav.CalendarID{Calendar: "1"}, URI: "default", PrincipalURI: "principals/user1"},
		{ID: caldav.CalendarID{Calendar: "2"}, URI: "default", PrincipalURI: "principals/resource1"},
	}
	backend.Objects = map[caldav.CalendarID]map[string]*caldav.ObjectInfo{}

	root := mock.NewCollection("root")
	root.Attach(acl.NewPrincipalCollection(principals, "principals"))
	root.Attach(caldav.NewCalendarRoot(principals, backend, "calendars"))

	srv := dav.NewServer("/", root)
	srv.AddPlugin(auth.NewLoggedInPlugin("principals/user1"))
	srv.AddPlugin(&acl.Plugin{AdminPrincipals: []string{"principals/admin"}})
	srv.AddPlugin(&caldav.Plugin{})
	srv.AddPlugin(&caldav.SchedulePlugin{
		AutoSchedule: func(principalURI string) bool {
			return strings.HasPrefix(principalURI, "principals/resource")
		},
	})
	return srv, backend
}

func bookingICS(uid, start, end string) string {
	return "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//t//EN\r\n" +
		"BEGIN:VEVENT\r\nUID:" + uid + "\r\nDTSTAMP:20260101T000000Z\r\n" +
		"DTSTART:" + start + "\r\nDTEND:" + end + "\r\nSUMMARY:Booking\r\n" +
		"ORGANIZER;CN=User One:mailto:user1@example.org\r\n" +
		"ATTENDEE;CN=User One;PARTSTAT=ACCEPTED:mailto:user1@example.org\r\n" +
		"ATTENDEE;CN=Room;CUTYPE=RESOURCE:mailto:resource1@example.org\r\n" +
		"END:VEVENT\r\nEND:VCALENDAR\r\n"
}

// TestAutoScheduleAccepts: a resource attendee auto-accepts a booking — the
// copy lands on its calendar as ACCEPTED, the organizer's object gets
// PARTSTAT=ACCEPTED + SCHEDULE-STATUS=2.0 from the REPLY, and the REPLY is
// dropped into the organizer's inbox (no inbox item for the resource).
func TestAutoScheduleAccepts(t *testing.T) {
	srv, backend := newAutoScheduleServer()

	req := httptest.NewRequest("PUT", "/calendars/user1/default/b1.ics",
		strings.NewReader(bookingICS("book-1", "20260901T100000Z", "20260901T110000Z")))
	req.Header.Set("Content-Type", "text/calendar")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != 201 {
		t.Fatalf("PUT = %d: %s", w.Code, w.Body.String())
	}

	// Resource copy, auto-accepted.
	resourceObjs := backend.Objects[caldav.CalendarID{Calendar: "2"}]
	if len(resourceObjs) != 1 {
		t.Fatalf("resource calendar has %d objects, want 1", len(resourceObjs))
	}
	for _, obj := range resourceObjs {
		data := string(obj.CalendarData)
		if !strings.Contains(data, "PARTSTAT=ACCEPTED:mailto:resource1@example.org") &&
			!strings.Contains(strings.ReplaceAll(data, "\r\n ", ""), "PARTSTAT=ACCEPTED:mailto:resource1@example.org") {
			t.Errorf("resource copy not accepted:\n%s", data)
		}
	}

	// Organizer copy reflects the auto-reply.
	get := httptest.NewRequest("GET", "/calendars/user1/default/b1.ics", nil)
	gw := httptest.NewRecorder()
	srv.ServeHTTP(gw, get)
	body := strings.ReplaceAll(gw.Body.String(), "\r\n ", "") // unfold
	if !strings.Contains(body, "SCHEDULE-STATUS=2.0") {
		t.Errorf("organizer copy missing SCHEDULE-STATUS=2.0:\n%s", gw.Body.String())
	}
	attLine := ""
	for _, line := range strings.Split(body, "\r\n") {
		if strings.Contains(line, "resource1@example.org") && strings.HasPrefix(line, "ATTENDEE") {
			attLine = line
		}
	}
	if !strings.Contains(attLine, "PARTSTAT=ACCEPTED") {
		t.Errorf("resource attendee not ACCEPTED on organizer copy: %s", attLine)
	}

	// REPLY in the organizer's inbox; nothing in the resource's inbox.
	if n := len(backend.Scheduling["principals/user1"]); n != 1 {
		t.Errorf("organizer inbox has %d items, want 1 (the REPLY)", n)
	}
	if n := len(backend.Scheduling["principals/resource1"]); n != 0 {
		t.Errorf("resource inbox has %d items, want 0 (auto-processed)", n)
	}
}

// TestAutoScheduleDeclinesOnConflict: a second booking overlapping an
// accepted one is declined and does not land on the resource calendar.
func TestAutoScheduleDeclinesOnConflict(t *testing.T) {
	srv, backend := newAutoScheduleServer()

	for i, tc := range []struct {
		uid, start, end string
		wantPartStat    string
	}{
		{"book-1", "20260901T100000Z", "20260901T110000Z", "PARTSTAT=ACCEPTED"},
		{"book-2", "20260901T103000Z", "20260901T113000Z", "PARTSTAT=DECLINED"}, // overlaps
		{"book-3", "20260901T110000Z", "20260901T120000Z", "PARTSTAT=ACCEPTED"}, // adjacent
	} {
		path := fmt.Sprintf("/calendars/user1/default/c%d.ics", i)
		req := httptest.NewRequest("PUT", path,
			strings.NewReader(bookingICS(tc.uid, tc.start, tc.end)))
		req.Header.Set("Content-Type", "text/calendar")
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		if w.Code != 201 {
			t.Fatalf("PUT %s = %d: %s", tc.uid, w.Code, w.Body.String())
		}

		get := httptest.NewRequest("GET", path, nil)
		gw := httptest.NewRecorder()
		srv.ServeHTTP(gw, get)
		body := strings.ReplaceAll(gw.Body.String(), "\r\n ", "")
		attLine := ""
		for _, line := range strings.Split(body, "\r\n") {
			if strings.Contains(line, "resource1@example.org") && strings.HasPrefix(line, "ATTENDEE") {
				attLine = line
			}
		}
		if !strings.Contains(attLine, tc.wantPartStat) {
			t.Errorf("%s: resource attendee = %q, want %s", tc.uid, attLine, tc.wantPartStat)
		}
	}

	// Only the two accepted bookings are on the resource calendar.
	if n := len(backend.Objects[caldav.CalendarID{Calendar: "2"}]); n != 2 {
		t.Errorf("resource calendar has %d objects, want 2 (declined booking excluded)", n)
	}
}

// TestCalendarUserTypeRoom: an auto-schedule principal reports CUTYPE=ROOM so a
// client can flag it as a bookable room in the attendee picker; an ordinary
// principal stays INDIVIDUAL.
func TestCalendarUserTypeRoom(t *testing.T) {
	principals := &acl.MemoryBackend{
		Principals: []acl.Principal{
			{URI: "principals/user1", Props: map[xmlNM]any{
				{Space: "urn:calendsd", Local: "email-address"}: "user1@example.org",
			}},
			{URI: "principals/resource1", Props: map[xmlNM]any{
				{Space: "urn:calendsd", Local: "email-address"}: "resource1@example.org",
			}},
			{URI: "principals/team1", Props: map[xmlNM]any{
				{Space: "urn:calendsd", Local: "email-address"}: "team1@example.org",
			}},
		},
		Groups: map[string][]string{"principals/team1": {"principals/user1"}},
	}
	root := mock.NewCollection("root")
	root.Attach(acl.NewPrincipalCollection(principals, "principals"))
	srv := dav.NewServer("/", root)
	srv.AddPlugin(auth.NewLoggedInPlugin("principals/user1"))
	srv.AddPlugin(&acl.Plugin{AdminPrincipals: []string{"principals/admin"}, PrincipalsReadableByAuthenticated: true})
	srv.AddPlugin(&caldav.SchedulePlugin{
		AutoSchedule: func(uri string) bool { return strings.HasPrefix(uri, "principals/resource") },
	})

	cuType := func(path string) string {
		body := `<?xml version="1.0"?><d:propfind xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav"><d:prop><c:calendar-user-type/></d:prop></d:propfind>`
		req := httptest.NewRequest("PROPFIND", path, strings.NewReader(body))
		req.Header.Set("Depth", "0")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != 207 {
			t.Fatalf("PROPFIND %s = %d: %s", path, rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}
	if out := cuType("/principals/resource1/"); !strings.Contains(out, "<cal:calendar-user-type>ROOM") && !strings.Contains(out, ">ROOM<") {
		t.Errorf("resource principal calendar-user-type: want ROOM in\n%s", out)
	}
	if out := cuType("/principals/user1/"); !strings.Contains(out, "INDIVIDUAL") {
		t.Errorf("user principal calendar-user-type: want INDIVIDUAL in\n%s", out)
	}
	if out := cuType("/principals/team1/"); !strings.Contains(out, ">GROUP<") && !strings.Contains(out, "user-type>GROUP") {
		t.Errorf("group principal calendar-user-type: want GROUP in\n%s", out)
	}
}

// slowCreateBackend stores objects only after a pause, which holds open the
// window between a room deciding it is free and its copy being stored.
type slowCreateBackend struct {
	*caldav.MockSchedulingBackend
}

func (b slowCreateBackend) CreateCalendarObject(ctx context.Context, id caldav.CalendarID, uri string, data []byte) (string, error) {
	time.Sleep(50 * time.Millisecond)
	return b.MockSchedulingBackend.CreateCalendarObject(ctx, id, uri, data)
}

// TestAutoScheduleConcurrentBookingsDoNotDoubleBook: bookings of the same
// hour that arrive together are decided one at a time, so the room accepts
// one and declines the rest (review-2026-12 S3). Each used to find the room
// free and all were accepted.
func TestAutoScheduleConcurrentBookingsDoNotDoubleBook(t *testing.T) {
	principals := &acl.MemoryBackend{Principals: []acl.Principal{
		{URI: "principals/user1", Props: map[xmlNM]any{
			{Space: "urn:calendsd", Local: "email-address"}: "user1@example.org",
		}},
		{URI: "principals/resource1", Props: map[xmlNM]any{
			{Space: "urn:calendsd", Local: "email-address"}: "resource1@example.org",
		}},
	}}
	mockBackend := &caldav.MockSchedulingBackend{}
	mockBackend.Calendars = []caldav.CalendarInfo{
		{ID: caldav.CalendarID{Calendar: "1"}, URI: "default", PrincipalURI: "principals/user1"},
		{ID: caldav.CalendarID{Calendar: "2"}, URI: "default", PrincipalURI: "principals/resource1"},
	}
	mockBackend.Objects = map[caldav.CalendarID]map[string]*caldav.ObjectInfo{}
	root := mock.NewCollection("root")
	root.Attach(acl.NewPrincipalCollection(principals, "principals"))
	root.Attach(caldav.NewCalendarRoot(principals, slowCreateBackend{mockBackend}, "calendars"))
	srv := dav.NewServer("/", root)
	srv.AddPlugin(auth.NewLoggedInPlugin("principals/user1"))
	srv.AddPlugin(&acl.Plugin{AdminPrincipals: []string{"principals/admin"}})
	srv.AddPlugin(&caldav.Plugin{})
	srv.AddPlugin(&caldav.SchedulePlugin{
		AutoSchedule: func(principalURI string) bool {
			return strings.HasPrefix(principalURI, "principals/resource")
		},
	})

	const bookings = 4
	var wg sync.WaitGroup
	codes := make([]int, bookings)
	for i := range bookings {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest("PUT", fmt.Sprintf("/calendars/user1/default/r%d.ics", i),
				strings.NewReader(bookingICS(fmt.Sprintf("race-%d", i), "20260901T100000Z", "20260901T110000Z")))
			req.Header.Set("Content-Type", "text/calendar")
			w := httptest.NewRecorder()
			srv.ServeHTTP(w, req)
			codes[i] = w.Code
		}()
	}
	wg.Wait()
	for i, code := range codes {
		if code != 201 {
			t.Fatalf("PUT %d = %d", i, code)
		}
	}
	if n := len(mockBackend.Objects[caldav.CalendarID{Calendar: "2"}]); n != 1 {
		t.Errorf("the room accepted %d bookings of one hour, want 1", n)
	}
}

// TestAutoScheduleDeclinedUpdateFreesTheRoom: a booking the room accepted
// and then declines, because it was moved onto another booking, leaves the
// room's calendar. The copy used to stay, at the refused hours and counted
// as busy, so the room declined bookings of time it had free
// (review-2026-12 S4).
func TestAutoScheduleDeclinedUpdateFreesTheRoom(t *testing.T) {
	srv, backend := newAutoScheduleServer()
	room := caldav.CalendarID{Calendar: "2"}

	put := func(name, uid, start, end string, wantCode int) string {
		t.Helper()
		path := "/calendars/user1/default/" + name
		req := httptest.NewRequest("PUT", path, strings.NewReader(bookingICS(uid, start, end)))
		req.Header.Set("Content-Type", "text/calendar")
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		if w.Code != wantCode {
			t.Fatalf("PUT %s = %d, want %d: %s", name, w.Code, wantCode, w.Body.String())
		}
		gw := httptest.NewRecorder()
		srv.ServeHTTP(gw, httptest.NewRequest("GET", path, nil))
		for _, line := range strings.Split(strings.ReplaceAll(gw.Body.String(), "\r\n ", ""), "\r\n") {
			if strings.HasPrefix(line, "ATTENDEE") && strings.Contains(line, "resource1@example.org") {
				return line
			}
		}
		t.Fatalf("%s has no ATTENDEE line for the room", name)
		return ""
	}
	want := func(line, partStat string) {
		t.Helper()
		if !strings.Contains(line, "PARTSTAT="+partStat) {
			t.Errorf("room attendee = %q, want %s", line, partStat)
		}
	}

	want(put("a.ics", "book-a", "20260901T100000Z", "20260901T110000Z", 201), "ACCEPTED")
	want(put("b.ics", "book-b", "20260901T130000Z", "20260901T140000Z", 201), "ACCEPTED")

	// b moves onto a: declined, and off the room's calendar.
	want(put("b.ics", "book-b", "20260901T103000Z", "20260901T113000Z", 204), "DECLINED")
	if n := len(backend.Objects[room]); n != 1 {
		t.Errorf("room calendar has %d objects after the declined update, want 1", n)
	}

	// 11:00-12:00 touches only the hours b was refused, so the room is free.
	want(put("c.ics", "book-c", "20260901T110000Z", "20260901T120000Z", 201), "ACCEPTED")

	// b moves to a free hour: accepted and stored again.
	want(put("b.ics", "book-b", "20260901T150000Z", "20260901T160000Z", 204), "ACCEPTED")
	if n := len(backend.Objects[room]); n != 3 {
		t.Errorf("room calendar has %d objects, want 3", n)
	}
}
