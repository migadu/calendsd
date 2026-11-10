package caldav

import (
	"strings"
	"testing"
	"time"

	"github.com/migadu/calendsd/internal/caldav/ical"
	"github.com/migadu/calendsd/internal/quota"
)

// A notice that could not be queued or sent gives its slot back, so a
// failure on the server's side does not use up the owner's one notice for
// that share.
func TestShareLimiterRefund(t *testing.T) {
	var l shareLimiter
	now := time.Unix(1_800_000_000, 0)
	if !l.allow("principals/o", "principals/s", "7", now) {
		t.Fatal("first notice refused")
	}
	if l.allow("principals/o", "principals/s", "7", now.Add(time.Minute)) {
		t.Fatal("second notice for the same share allowed within the interval")
	}
	l.refund("principals/o", "principals/s", "7", now)
	if !l.allow("principals/o", "principals/s", "7", now.Add(time.Minute)) {
		t.Error("a refunded notice still blocks the share")
	}
	if n := len(l.sent["principals/o"]); n != 1 {
		t.Errorf("owner's daily count after a refund and a resend = %d, want 1", n)
	}
}

// A component set is refused unless it is written the way storage reads it;
// a spelling storage ignores would silently create a default calendar.
func TestComponentSetSpellingMatchesStorage(t *testing.T) {
	for text, ok := range map[string]bool{
		`<comp xmlns="urn:ietf:params:xml:ns:caldav" name="VTODO"/>`: true,
		`<comp xmlns="urn:ietf:params:xml:ns:caldav" name='VTODO'/>`: false,
		`<comp xmlns="urn:ietf:params:xml:ns:caldav" name="vtodo"/>`: false,
		`<comp xmlns="urn:ietf:params:xml:ns:caldav" name="BOGUS"/>`: false,
	} {
		names, err := componentSetNames(text)
		if err != nil || len(names) != 1 {
			t.Fatalf("componentSetNames(%s) = %v, %v", text, names, err)
		}
		n := names[0]
		accepted := strings.Contains(text, `name="`+n+`"`) && n == strings.ToUpper(n) &&
			(n == "VEVENT" || n == "VTODO" || n == "VJOURNAL")
		if accepted != ok {
			t.Errorf("%s: accepted = %v, want %v", text, accepted, ok)
		}
	}
}

// An object the server already stores may be moved between calendars even
// if a PUT of it would be refused today for its form; its fit with the
// destination is what a copy checks.
func TestFirstUIDToleratesLegacyObjects(t *testing.T) {
	cal, err := ical.Decode([]byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//t//EN\r\nMETHOD:REQUEST\r\n" +
		"BEGIN:VEVENT\r\nUID:a\r\nDTSTAMP:20260101T000000Z\r\nDTSTART:20260901T100000Z\r\nEND:VEVENT\r\n" +
		"BEGIN:VEVENT\r\nUID:b\r\nDTSTAMP:20260101T000000Z\r\nDTSTART:20260902T100000Z\r\nEND:VEVENT\r\n" +
		"END:VCALENDAR\r\n"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := objectResourceUID(cal, "VEVENT"); err == nil {
		t.Fatal("a PUT of this object should be refused")
	}
	if got := firstUID(cal); got != "a" {
		t.Errorf("firstUID = %q, want the first component's", got)
	}
}

// A client may not park more than a default-sized message in an inbox,
// which is outside the quota; the server's own delivery is not held to
// that, or a large event could not be cancelled for its attendees.
func TestInboxSizeBoundIsForClientsOnly(t *testing.T) {
	backend := &MockSchedulingBackend{}
	inbox := &Inbox{backend: backend, principalURI: "principals/user1"}
	big := strings.Repeat("x", maxSchedulingMessageBytes+1)

	if _, err := inbox.CreateFile(t.Context(), "client.ics", strings.NewReader(big)); err == nil {
		t.Error("a client's oversized inbox item was stored")
	}
	if _, err := inbox.CreateFile(quota.Exempt(t.Context()), "delivery.ics", strings.NewReader(big)); err != nil {
		t.Errorf("the server's own delivery of a large message: %v", err)
	}
	if n := len(backend.Scheduling["principals/user1"]); n != 1 {
		t.Errorf("inbox holds %d items, want the one delivery", n)
	}
}
