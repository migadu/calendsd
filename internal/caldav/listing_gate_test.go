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
	// user2 shares user1's domain, user3 does not; neither may read user1's
	// home or calendar.
	for _, who := range []string{"principals/user2", "principals/user3"} {
		if got := hrefs(who, "/calendars/user1/"); len(got) != 1 || got[0] != "/calendars/user1/" {
			t.Errorf("%s listing user1's home sees %v, want only the home itself", who, got)
		}
		if got := hrefs(who, "/calendars/user1/default/"); len(got) != 1 {
			t.Errorf("%s listing user1's calendar sees %v, want only the calendar itself", who, got)
		}
	}
	// The owner still sees everything, and everyone their own home.
	if got := hrefs("principals/user1", "/calendars/user1/default/"); len(got) != 2 {
		t.Errorf("owner listing their calendar sees %v, want the calendar and its object", got)
	}
	if got := hrefs("principals/user2", "/calendars/user2/"); len(got) < 3 {
		t.Errorf("user2 listing their own home sees %v, want inbox and outbox too", got)
	}
}
