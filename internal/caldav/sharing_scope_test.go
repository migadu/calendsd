package caldav_test

// Sharing is scoped to the calendar owner's email domain, like listings, the
// directory search, free-busy and delegation; the {cs}invite roster is the
// owner's to read; a calendar and a request have a sharee cap; and a share's
// invite notification has one identity and goes when the share does. On the
// sharedSharing fixture: user1 (the owner), user2 and user3 at example.org,
// outsider at elsewhere.example.

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/migadu/calendsd/internal/acl"
	"github.com/migadu/calendsd/internal/auth"
	"github.com/migadu/calendsd/internal/caldav"
	"github.com/migadu/calendsd/internal/dav"
	"github.com/migadu/calendsd/internal/dav/mock"
)

var cal1 = caldav.CalendarID{Calendar: "1"}

func shareDoc(body string) string {
	return `<?xml version="1.0"?><cs:share xmlns:cs="http://calendarserver.org/ns/" xmlns:d="DAV:">` + body + `</cs:share>`
}

func setHref(href, extra string) string {
	return `<cs:set><d:href>` + href + `</d:href>` + extra + `</cs:set>`
}

func removeHref(href string) string {
	return `<cs:remove><d:href>` + href + `</d:href></cs:remove>`
}

// postShare POSTs a {cs}share body to user1's calendar and returns the status
// and response body.
func postShare(t *testing.T, srv *dav.Server, body string) (int, string) {
	t.Helper()
	w := req(t, srv, "POST", "/calendars/user1/cal1", shareDoc(body), "Content-Type", "text/xml")
	return w.Code, w.Body.String()
}

func inviteProp(t *testing.T, srv *dav.Server, path string) string {
	t.Helper()
	w := req(t, srv, "PROPFIND", path,
		`<?xml version="1.0"?><d:propfind xmlns:d="DAV:" xmlns:cs="http://calendarserver.org/ns/"><d:prop><cs:invite/></d:prop></d:propfind>`,
		"Depth", "0")
	if w.Code != 207 {
		t.Fatalf("invite PROPFIND %s = %d:\n%s", path, w.Code, w.Body.String())
	}
	return w.Body.String()
}

// TestShareIsScopedToOwnerDomain: a calendar cannot be shared to an account
// of another domain. That address is handled exactly as one that belongs to
// nobody: the same response, nothing stored, no notification, no email, and
// the same roster afterwards.
func TestShareIsScopedToOwnerDomain(t *testing.T) {
	type outcome struct {
		code         int
		body, roster string
	}
	try := func(href string) outcome {
		backend, servers := sharedSharing()
		notifier := &captureNotifier{}
		user1 := servers["principals/user1"]
		for plugin := range dav.Hooks[*caldav.SharingPlugin](user1) {
			plugin.Notifier = notifier
		}
		code, body := postShare(t, user1, setHref(href, `<cs:read-write/><cs:summary>look</cs:summary>`))
		if got := backend.Shares[cal1]; len(got) != 0 {
			t.Errorf("%s: stored %+v, want nothing", href, got)
		}
		if len(backend.Notifications) != 0 {
			t.Errorf("%s: notifications = %+v, want none", href, backend.Notifications)
		}
		if len(notifier.notices) != 0 {
			t.Errorf("%s: %d share notice(s), want none", href, len(notifier.notices))
		}
		return outcome{code, body, inviteProp(t, user1, "/calendars/user1/cal1")}
	}

	otherDomain := try("mailto:outsider@elsewhere.example")
	nobody := try("mailto:nobody@elsewhere.example")
	if otherDomain != nobody {
		t.Errorf("another domain's account and no account are told apart:\n%+v\n%+v", otherDomain, nobody)
	}
	if otherDomain.code != 200 {
		t.Errorf("share POST = %d, want 200", otherDomain.code)
	}

	// The owner's own domain still works.
	backend, servers := sharedSharing()
	if code, body := postShare(t, servers["principals/user1"], setHref("mailto:user2@example.org", "")); code != 200 {
		t.Fatalf("share POST = %d: %s", code, body)
	}
	if got := backend.Shares[cal1]; len(got) != 1 || got[0].Principal != "principals/user2" {
		t.Fatalf("shares = %+v, want user2", got)
	}
}

// TestShareKeepsExistingSharees: a sharee the calendar already has, from
// before the domain rule, can have its access changed and can be removed. So
// can a stored entry for an address that never resolved. Neither can be made
// anew once removed.
func TestShareKeepsExistingSharees(t *testing.T) {
	const outsider, ghost = "mailto:outsider@elsewhere.example", "mailto:ghost@example.org"
	backend, servers := sharedSharing()
	user1 := servers["principals/user1"]
	backend.Shares[cal1] = []caldav.Sharee{
		{Href: outsider, Principal: "principals/outsider", Access: caldav.AccessRead},
		{Href: ghost, Access: caldav.AccessRead, InviteStatus: caldav.InviteInvalid},
	}

	if code, body := postShare(t, user1, setHref(outsider, `<cs:read-write/>`)+setHref(ghost, `<cs:read-write/>`)); code != 200 {
		t.Fatalf("share POST = %d: %s", code, body)
	}
	got := backend.Shares[cal1]
	if len(got) != 2 || got[0].Principal != "principals/outsider" || got[0].Access != caldav.AccessReadWrite ||
		got[1].Principal != "" || got[1].Access != caldav.AccessReadWrite {
		t.Fatalf("after an access change: %+v, want both entries kept and read-write", got)
	}

	if code, body := postShare(t, user1, removeHref(outsider)+removeHref(ghost)); code != 200 {
		t.Fatalf("share POST = %d: %s", code, body)
	}
	if got := backend.Shares[cal1]; len(got) != 0 {
		t.Fatalf("after removal: %+v, want none", got)
	}
	if code, body := postShare(t, user1, setHref(outsider, "")+setHref(ghost, "")); code != 200 {
		t.Fatalf("share POST = %d: %s", code, body)
	}
	if got := backend.Shares[cal1]; len(got) != 0 {
		t.Fatalf("re-share after removal stored %+v, want nothing", got)
	}
}

// TestShareAdminIsNotDomainScoped: an admin principal may share a calendar
// across domains; an address that is no account is still not stored.
func TestShareAdminIsNotDomainScoped(t *testing.T) {
	backend, servers := sharedSharing()
	code, body := postShare(t, servers["principals/admin"],
		setHref("mailto:outsider@elsewhere.example", "")+setHref("mailto:nobody@elsewhere.example", ""))
	if code != 200 {
		t.Fatalf("share POST = %d: %s", code, body)
	}
	if got := backend.Shares[cal1]; len(got) != 1 || got[0].Principal != "principals/outsider" {
		t.Fatalf("shares = %+v, want only the outsider's account", got)
	}
}

// TestInvitePropertyOnShareeView: the roster is served whole on the owner's
// view only. A sharee's view, read-only included, carries the organizer and
// the sharee's own entry, not the other sharees.
func TestInvitePropertyOnShareeView(t *testing.T) {
	backend, servers := sharedSharing()
	backend.Calendars = append(backend.Calendars, caldav.CalendarInfo{
		ID: cal1, URI: "shared1", PrincipalURI: "principals/user2", ShareAccess: caldav.AccessRead,
	})
	backend.Shares[cal1] = []caldav.Sharee{
		{Href: "principals/user1", Principal: "principals/user1", CommonName: "User One", Access: caldav.AccessSharedOwner},
		{Href: "mailto:user2@example.org", Principal: "principals/user2", Access: caldav.AccessRead, InviteStatus: caldav.InviteAccepted},
		{Href: "mailto:user3@example.org", Principal: "principals/user3", CommonName: "User Three", Access: caldav.AccessReadWrite, InviteStatus: caldav.InviteAccepted},
		{Href: "mailto:ghost@example.org", Access: caldav.AccessRead, InviteStatus: caldav.InviteInvalid},
	}
	const user = `<user xmlns="http://calendarserver.org/ns/">`

	sharee := inviteProp(t, servers["principals/user2"], "/calendars/user2/shared1")
	if strings.Count(sharee, user) != 1 || !strings.Contains(sharee, "mailto:user2@example.org") {
		t.Errorf("sharee's view should carry exactly their own entry:\n%s", sharee)
	}
	if !strings.Contains(sharee, `<organizer xmlns="http://calendarserver.org/ns/"><href xmlns="DAV:">principals/user1</href>`) {
		t.Errorf("sharee's view should name the organizer:\n%s", sharee)
	}
	for _, leak := range []string{"user3", "User Three", "ghost", "invite-invalid", "read-write"} {
		if strings.Contains(sharee, leak) {
			t.Errorf("sharee's view leaks %q:\n%s", leak, sharee)
		}
	}

	owner := inviteProp(t, servers["principals/user1"], "/calendars/user1/cal1")
	if strings.Count(owner, user) != 3 || !strings.Contains(owner, "mailto:user3@example.org") {
		t.Errorf("owner's view should list every sharee:\n%s", owner)
	}
}

// manyPrincipals is a sharing server for user1 with n more accounts
// (m0..m<n-1>) in user1's domain.
func manyPrincipals(n int) (*caldav.MockSharingBackend, *dav.Server) {
	email := xmlNM{Space: "http://sabredav.org/ns", Local: "email-address"}
	list := []acl.Principal{{URI: "principals/user1", Props: map[xmlNM]any{email: "user1@example.org"}}}
	for i := 0; i < n; i++ {
		list = append(list, acl.Principal{
			URI: fmt.Sprintf("principals/m%d", i), Props: map[xmlNM]any{email: fmt.Sprintf("m%d@example.org", i)},
		})
	}
	principals := &acl.MemoryBackend{Principals: list}
	backend := &caldav.MockSharingBackend{Shares: map[caldav.CalendarID][]caldav.Sharee{}}
	backend.Calendars = []caldav.CalendarInfo{{ID: cal1, URI: "cal1", PrincipalURI: "principals/user1"}}
	root := mock.NewCollection("root")
	root.Attach(acl.NewPrincipalCollection(principals, "principals"))
	root.Attach(caldav.NewCalendarRoot(principals, backend, "calendars"))
	srv := dav.NewServer("/", root)
	srv.AddPlugin(auth.NewLoggedInPlugin("principals/user1"))
	srv.AddPlugin(&acl.Plugin{AdminPrincipals: []string{"principals/admin"}})
	srv.AddPlugin(&caldav.Plugin{})
	srv.AddPlugin(&caldav.SharingPlugin{})
	return backend, srv
}

// TestShareCapsSharees: a request naming more than MaxSharees entries is
// refused, and so is one that would take the calendar past MaxSharees.
func TestShareCapsSharees(t *testing.T) {
	backend, srv := manyPrincipals(caldav.MaxSharees + 2)
	sets := func(from, to int) string {
		var b strings.Builder
		for i := from; i < to; i++ {
			b.WriteString(setHref(fmt.Sprintf("mailto:m%d@example.org", i), ""))
		}
		return b.String()
	}

	// Entries per request, whoever they name.
	var unresolved strings.Builder
	for i := 0; i <= caldav.MaxSharees; i++ {
		unresolved.WriteString(setHref(fmt.Sprintf("mailto:nobody%d@example.org", i), ""))
	}
	for name, body := range map[string]string{"accounts": sets(0, caldav.MaxSharees+1), "unknown addresses": unresolved.String()} {
		code, resp := postShare(t, srv, body)
		if code != 403 || !strings.Contains(resp, "at most 100") {
			t.Errorf("%d entries (%s) = %d, want 403 saying why:\n%s", caldav.MaxSharees+1, name, code, resp)
		}
	}
	if got := backend.Shares[cal1]; len(got) != 0 {
		t.Fatalf("a refused request stored %d sharees", len(got))
	}

	// Sharees per calendar, across requests.
	if code, resp := postShare(t, srv, sets(0, caldav.MaxSharees)); code != 200 {
		t.Fatalf("filling the roster = %d: %s", code, resp)
	}
	code, resp := postShare(t, srv, sets(caldav.MaxSharees, caldav.MaxSharees+1))
	if code != 403 || !strings.Contains(resp, "at most 100") {
		t.Errorf("sharee %d = %d, want 403 saying why:\n%s", caldav.MaxSharees+1, code, resp)
	}
	if got := backend.Shares[cal1]; len(got) != caldav.MaxSharees {
		t.Fatalf("roster = %d sharees, want %d", len(got), caldav.MaxSharees)
	}
}

// TestShareNotificationIdentity: every spelling of a sharee's address leads
// to the same notification, the sharer's text is capped, and the notification
// goes when the share is removed.
func TestShareNotificationIdentity(t *testing.T) {
	backend, servers := sharedSharing()
	user1 := servers["principals/user1"]

	long := strings.Repeat("x", 5000)
	for _, href := range []string{"mailto:user2@example.org", "MAILTO:User2@Example.ORG", "mailto:USER2@example.org"} {
		if code, body := postShare(t, user1, setHref(href, `<cs:summary>`+long+`</cs:summary>`)); code != 200 {
			t.Fatalf("share POST = %d: %s", code, body)
		}
	}
	inbox := backend.Notifications["principals/user2"]
	if len(inbox) != 1 {
		t.Fatalf("user2's inbox holds %d notifications, want 1", len(inbox))
	}
	if inbox[0].ID != caldav.NotificationID("1", "principals/user2") {
		t.Errorf("notification id = %q, want the (calendar, sharee) id", inbox[0].ID)
	}
	if n := utf8.RuneCountInString(inbox[0].Summary); n > 501 {
		t.Errorf("stored summary is %d runes, want it capped", n)
	}

	if code, body := postShare(t, user1, removeHref("mailto:user2@example.org")); code != 200 {
		t.Fatalf("share POST = %d: %s", code, body)
	}
	if inbox := backend.Notifications["principals/user2"]; len(inbox) != 0 {
		t.Fatalf("user2's inbox holds %d notification(s) after the share was removed, want 0", len(inbox))
	}
}
