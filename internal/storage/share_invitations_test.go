package storage_test

// Cross-domain share invitations (docs/cross-domain-sharing.md) in storage.
// Postgres-only, on the sharingDB fixture plus Xena and Yann, accounts of
// other.example. The plugin decides whether an entry is an invitation and
// whom it may reach; these tests hand UpdateInvites those entries directly.

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/migadu/calendsd/internal/caldav"
	"github.com/migadu/calendsd/internal/dav"
	"github.com/migadu/calendsd/internal/storage"
)

const (
	xena     = "principals/xena"
	xenaHref = "mailto:xena@other.example"
	yann     = "principals/yann"
	yannHref = "mailto:yann@other.example"
	xenaHost = "/calendars/alice/default"
)

func invitationDB(t *testing.T, name string) (*storage.CalDAV, caldav.CalendarID) {
	t.Helper()
	backend := sharingDB(t, name)
	mustExec(t, backend.DB, `
		INSERT INTO principals (uri, email, displayname) VALUES
			('principals/xena', 'xena@other.example', 'Xena'),
			('principals/yann', 'yann@other.example', 'Yann');`)
	return backend, ownerCalID(t, backend)
}

// invite is a cross-domain set entry that may reach principal ("" for one
// that reaches nobody).
func invite(href, principal string, access int) caldav.Sharee {
	return caldav.Sharee{Href: href, Principal: principal, Access: access, Invitation: true, Comment: "hi"}
}

func uninvite(href string) caldav.Sharee {
	return caldav.Sharee{Href: href, Access: caldav.AccessNoAccess, Invitation: true}
}

func listed(t *testing.T, b *storage.CalDAV, principal string) int {
	t.Helper()
	cals, err := b.CalendarsForUser(t.Context(), principal)
	if err != nil {
		t.Fatal(err)
	}
	return len(cals)
}

// rosterEntry is the owner's roster entry for href.
func rosterEntry(t *testing.T, b *storage.CalDAV, id caldav.CalendarID, href string) (caldav.Sharee, bool) {
	t.Helper()
	invites, err := b.Invites(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range invites {
		if strings.EqualFold(s.Href, href) {
			return s, true
		}
	}
	return caldav.Sharee{}, false
}

func reply(t *testing.T, b *storage.CalDAV, principal string, status int) {
	t.Helper()
	if _, err := b.ShareReply(t.Context(), principal, xenaHost, status, "", "", ""); err != nil {
		t.Fatal(err)
	}
}

// TestInvitationWaitsForAnswer: an invitation is pending and not in the
// recipient's home until they accept it; changing its access neither accepts
// it nor, once accepted, takes it out of their home again.
func TestInvitationWaitsForAnswer(t *testing.T) {
	b, cal := invitationDB(t, "calserver_invite_wait")

	c := onlyChange(t, mustUpdate(t, b, cal, invite(xenaHref, xena, caldav.AccessRead)))
	if !c.Created || !c.Pending || !c.Invitation || c.Principal != xena {
		t.Fatalf("new invitation = %+v, want created, pending, bound to xena", c)
	}
	if n := listed(t, b, xena); n != 0 {
		t.Fatalf("a pending invitation is in the recipient's home (%d listed)", n)
	}
	if e, _ := rosterEntry(t, b, cal, xenaHref); e.InviteStatus != caldav.InviteNoResponse || !e.Invitation {
		t.Fatalf("roster entry = %+v, want a pending invitation", e)
	}

	c = onlyChange(t, mustUpdate(t, b, cal, invite(xenaHref, xena, caldav.AccessReadWrite)))
	if c.Created || !c.Pending || c.Principal != xena || listed(t, b, xena) != 0 {
		t.Fatalf("access change of a pending invitation = %+v, want it still pending and hidden", c)
	}

	reply(t, b, xena, caldav.InviteAccepted)
	if n := listed(t, b, xena); n != 1 {
		t.Fatalf("after accepting, %d listed, want 1", n)
	}
	c = onlyChange(t, mustUpdate(t, b, cal, invite(xenaHref, "", caldav.AccessRead)))
	if c.Created || c.Pending || c.Principal != xena {
		t.Fatalf("access change of an accepted invitation = %+v, want it kept accepted and bound", c)
	}
	if e, _ := rosterEntry(t, b, cal, xenaHref); e.InviteStatus != caldav.InviteAccepted || e.Access != caldav.AccessRead {
		t.Fatalf("roster entry = %+v, want accepted, read-only", e)
	}
	if n := listed(t, b, xena); n != 1 {
		t.Fatalf("an access change took the accepted calendar out of the home (%d listed)", n)
	}
}

// TestInvitationToNobodyIsStored: an invitation that reaches nobody is on the
// roster exactly like one that does; inside a domain, an address that names
// nobody is still not stored.
func TestInvitationToNobodyIsStored(t *testing.T) {
	b, cal := invitationDB(t, "calserver_invite_nobody")

	c := onlyChange(t, mustUpdate(t, b, cal, invite("mailto:ghost@other.example", "", caldav.AccessRead)))
	if !c.Created || !c.Pending || c.Principal != "" {
		t.Fatalf("invitation to nobody = %+v, want created, pending, unbound", c)
	}
	mustUpdate(t, b, cal, invite(xenaHref, xena, caldav.AccessRead))
	ghost, _ := rosterEntry(t, b, cal, "mailto:ghost@other.example")
	real, _ := rosterEntry(t, b, cal, xenaHref)
	if ghost.InviteStatus != real.InviteStatus || ghost.Access != real.Access || ghost.Invitation != real.Invitation {
		t.Fatalf("roster tells them apart: %+v vs %+v", ghost, real)
	}
	if n := countRows(t, b, `principaluri IS NULL AND share_invitestatus = 1`); n != 1 {
		t.Fatalf("%d unbound pending rows, want 1", n)
	}

	if changes := mustUpdate(t, b, cal, caldav.Sharee{Href: danHref, Access: caldav.AccessRead}); len(changes) != 0 {
		t.Fatalf("same-domain address of nobody reported %+v", changes)
	}
	if n := countRows(t, b, `share_href = '`+danHref+`'`); n != 0 {
		t.Fatalf("same-domain address of nobody stored %d row(s)", n)
	}

	// Removed by its address.
	mustUpdate(t, b, cal, uninvite("mailto:GHOST@other.example"))
	if _, ok := rosterEntry(t, b, cal, "mailto:ghost@other.example"); ok {
		t.Fatal("removed invitation still on the roster")
	}
}

// TestDeclinedInvitationStaysQuiet: a declined invitation stays on the
// owner's roster, unbound; setting the address again, or removing and adding
// it again, reaches the recipient no more (docs/cross-domain-sharing.md, 3.2).
func TestDeclinedInvitationStaysQuiet(t *testing.T) {
	b, cal := invitationDB(t, "calserver_invite_decline")

	mustUpdate(t, b, cal, invite(xenaHref, xena, caldav.AccessRead))
	if err := b.AddNotification(t.Context(), xena, caldav.InviteNotification{
		ID: caldav.NotificationID(cal.Calendar, xena), DTStamp: time.Now(), HostURL: "calendars/alice/default",
		Organizer: "principals/alice", Access: caldav.AccessRead, InviteStatus: caldav.InviteNoResponse,
		CalendarName: "Alice cal",
	}); err != nil {
		t.Fatal(err)
	}
	notes, err := b.NotificationsForPrincipal(t.Context(), xena)
	if err != nil || len(notes) != 1 || notes[0].CalendarName != "Alice cal" {
		t.Fatalf("notifications = %+v, %v; want one carrying the calendar name", notes, err)
	}
	before, _ := rosterEntry(t, b, cal, xenaHref)

	reply(t, b, xena, caldav.InviteDeclined)
	after, ok := rosterEntry(t, b, cal, xenaHref)
	if !ok || after.InviteStatus != before.InviteStatus || after.Principal != "" {
		t.Fatalf("after the decline the roster entry is %+v (on roster: %v), want it unchanged but unbound", after, ok)
	}
	if notes, _ := b.NotificationsForPrincipal(t.Context(), xena); len(notes) != 0 {
		t.Fatalf("the declined invitation is still in the inbox: %+v", notes)
	}

	if c := onlyChange(t, mustUpdate(t, b, cal, invite(xenaHref, xena, caldav.AccessRead))); c.Created || c.Principal != "" {
		t.Fatalf("set again after a decline = %+v, want it to stay unbound", c)
	}
	mustUpdate(t, b, cal, uninvite(xenaHref))
	if c := onlyChange(t, mustUpdate(t, b, cal, invite(xenaHref, xena, caldav.AccessRead))); c.Principal != "" {
		t.Fatalf("remove and invite again after a decline = %+v, want unbound", c)
	}
	if n := listed(t, b, xena); n != 0 {
		t.Fatalf("%d listed after a decline, want 0", n)
	}
}

// TestRemovedInvitationStaysRemoved: a recipient who accepted and then
// removes the calendar from their own home leaves the roster, and a later
// invitation reaches them no more.
func TestRemovedInvitationStaysRemoved(t *testing.T) {
	b, cal := invitationDB(t, "calserver_invite_removed")

	mustUpdate(t, b, cal, invite(xenaHref, xena, caldav.AccessRead))
	reply(t, b, xena, caldav.InviteAccepted)
	cals, err := b.CalendarsForUser(t.Context(), xena)
	if err != nil || len(cals) != 1 {
		t.Fatalf("calendars = %+v, %v", cals, err)
	}
	if err := b.DeleteCalendar(dav.ContextWithPrincipal(t.Context(), xena), cals[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, ok := rosterEntry(t, b, cal, xenaHref); ok {
		t.Fatal("a removed calendar is still on the roster")
	}
	if c := onlyChange(t, mustUpdate(t, b, cal, invite(xenaHref, xena, caldav.AccessRead))); c.Principal != "" {
		t.Fatalf("invitation after removal = %+v, want unbound", c)
	}
}

// TestInvitationOneRowPerAddress: a second address of a recipient who
// already has a row on the calendar is stored as its own, unbound entry.
func TestInvitationOneRowPerAddress(t *testing.T) {
	b, cal := invitationDB(t, "calserver_invite_per_address")

	mustUpdate(t, b, cal, invite(xenaHref, xena, caldav.AccessRead))
	c := onlyChange(t, mustUpdate(t, b, cal, invite("mailto:x@other.example", xena, caldav.AccessRead)))
	if !c.Created || c.Principal != "" {
		t.Fatalf("second address = %+v, want a new unbound entry", c)
	}
	if n := countRows(t, b, `principaluri = 'principals/xena'`); n != 1 {
		t.Fatalf("xena has %d rows, want 1", n)
	}
	// One request naming both addresses makes two entries too.
	mustUpdate(t, b, cal, invite(yannHref, yann, caldav.AccessRead), invite("mailto:Y@other.example", yann, caldav.AccessRead))
	if n := countRows(t, b, `share_href ILIKE '%y%@other.example'`); n != 2 {
		t.Fatalf("%d entries for yann's two addresses, want 2", n)
	}
	if n := countRows(t, b, `principaluri = 'principals/yann'`); n != 1 {
		t.Fatalf("yann has %d rows, want 1", n)
	}
}

// addCalendars gives alice n more calendars and returns their ids.
func addCalendars(t *testing.T, b *storage.CalDAV, n int) []caldav.CalendarID {
	t.Helper()
	for i := 0; i < n; i++ {
		mustExec(t, b.DB, fmt.Sprintf(`
			INSERT INTO calendars (synctoken, components) VALUES (1, 'VEVENT');
			INSERT INTO calendarinstances (calendarid, principaluri, access, uri, displayname)
				VALUES (currval('calendars_id_seq'), 'principals/alice', 1, 'extra%d', 'Extra %d');`, i, i))
	}
	cals, err := b.CalendarsForUser(t.Context(), "principals/alice")
	if err != nil {
		t.Fatal(err)
	}
	var ids []caldav.CalendarID
	for _, c := range cals {
		if strings.HasPrefix(c.URI, "extra") {
			ids = append(ids, c.ID)
		}
	}
	return ids
}

// TestInvitationsPerRecipientCapped: an owner's fourth unanswered invitation
// to one recipient is stored, unbound.
func TestInvitationsPerRecipientCapped(t *testing.T) {
	b, cal := invitationDB(t, "calserver_invite_per_recipient")
	cals := append([]caldav.CalendarID{cal}, addCalendars(t, b, caldav.MaxInvitationsPerRecipient)...)

	for i, id := range cals {
		c := onlyChange(t, mustUpdate(t, b, id, invite(xenaHref, xena, caldav.AccessRead)))
		bound := i < caldav.MaxInvitationsPerRecipient
		if !c.Created || (c.Principal == xena) != bound {
			t.Fatalf("invitation %d = %+v, want bound: %v", i+1, c, bound)
		}
	}
	// Once one is answered, the next may reach them again.
	reply(t, b, xena, caldav.InviteAccepted)
	last := cals[len(cals)-1]
	if c := onlyChange(t, mustUpdate(t, b, last, invite(xenaHref, xena, caldav.AccessRead))); !c.Created || c.Principal != xena {
		t.Fatalf("after an answer, the unbound invitation = %+v, want it bound now", c)
	}
}

// TestOutstandingInvitationsCapped: an owner may have at most
// MaxOutstandingInvitations unanswered invitations across their calendars;
// the request that would add one more is refused whole, also when two such
// requests to two calendars run at once.
func TestOutstandingInvitationsCapped(t *testing.T) {
	b, cal := invitationDB(t, "calserver_invite_outstanding")
	extra := addCalendars(t, b, 2)

	var batch []caldav.Sharee
	for i := 0; i < caldav.MaxOutstandingInvitations-1; i++ {
		batch = append(batch, invite(fmt.Sprintf("mailto:n%d@other.example", i), "", caldav.AccessRead))
	}
	mustUpdate(t, b, cal, batch...)

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, id := range extra {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = b.UpdateInvites(t.Context(), id, []caldav.Sharee{
				invite(fmt.Sprintf("mailto:last%d@other.example", i), "", caldav.AccessRead)})
		}()
	}
	wg.Wait()
	refused := 0
	for _, err := range errs {
		var de *dav.Error
		if err != nil && errors.As(err, &de) && de.Status == 403 {
			refused++
		} else if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if refused != 1 {
		t.Fatalf("%d of two racing requests refused, want exactly 1 (errors %v)", refused, errs)
	}
	if n := countRows(t, b, `share_invited_at IS NOT NULL`); n != caldav.MaxOutstandingInvitations {
		t.Fatalf("%d invitations stored, want %d", n, caldav.MaxOutstandingInvitations)
	}
	// Changing or removing invitations is never refused.
	mustUpdate(t, b, cal, invite("mailto:n0@other.example", "", caldav.AccessReadWrite), uninvite("mailto:n1@other.example"))
}

// TestInvitationsExpire: an invitation unanswered past its lifetime is
// deleted with its notification; accepted and recent ones stay.
func TestInvitationsExpire(t *testing.T) {
	b, cal := invitationDB(t, "calserver_invite_expire")

	mustUpdate(t, b, cal,
		invite(xenaHref, xena, caldav.AccessRead),
		invite(yannHref, yann, caldav.AccessRead),
		invite("mailto:ghost@other.example", "", caldav.AccessRead),
		invite("mailto:fresh@other.example", "", caldav.AccessRead))
	if err := b.AddNotification(t.Context(), xena, caldav.InviteNotification{
		ID: caldav.NotificationID(cal.Calendar, xena), DTStamp: time.Now(), HostURL: "calendars/alice/default",
		Organizer: "principals/alice", Access: caldav.AccessRead, InviteStatus: caldav.InviteNoResponse,
	}); err != nil {
		t.Fatal(err)
	}
	reply(t, b, yann, caldav.InviteAccepted)
	old := time.Now().Add(-caldav.InvitationLifetime - time.Hour).Unix()
	if _, err := b.DB.Exec(`UPDATE calendarinstances SET share_invited_at = $1 WHERE share_href <> 'mailto:fresh@other.example'`, old); err != nil {
		t.Fatal(err)
	}

	n, err := storage.ExpireShareInvitations(t.Context(), b.DB, time.Now().Add(-caldav.InvitationLifetime))
	if err != nil || n != 2 {
		t.Fatalf("expired %d, %v; want 2", n, err)
	}
	for href, want := range map[string]bool{xenaHref: false, "mailto:ghost@other.example": false, yannHref: true, "mailto:fresh@other.example": true} {
		if _, ok := rosterEntry(t, b, cal, href); ok != want {
			t.Errorf("%s on the roster after expiry: %v, want %v", href, ok, want)
		}
	}
	if notes, _ := b.NotificationsForPrincipal(t.Context(), xena); len(notes) != 0 {
		t.Errorf("an expired invitation's notification is left: %+v", notes)
	}
	if listed(t, b, yann) != 1 {
		t.Error("expiry took away an accepted invitation")
	}
}

// TestPurgedRecipientLeavesInvitationOnRoster: purging the recipient's
// account unbinds a pending invitation instead of deleting it, so the roster
// does not say the address was an account; an accepted one goes.
func TestPurgedRecipientLeavesInvitationOnRoster(t *testing.T) {
	b, cal := invitationDB(t, "calserver_invite_purge")
	extra := addCalendars(t, b, 1)[0]

	mustUpdate(t, b, cal, invite(xenaHref, xena, caldav.AccessRead))
	mustUpdate(t, b, extra, invite(xenaHref, xena, caldav.AccessRead))
	if _, err := b.ShareReply(t.Context(), xena, "/calendars/alice/extra0", caldav.InviteAccepted, "", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := (&storage.AdminWrites{DB: b.DB}).DeleteUserCascade(t.Context(), "xena"); err != nil {
		t.Fatal(err)
	}
	if e, ok := rosterEntry(t, b, cal, xenaHref); !ok || e.Principal != "" || e.InviteStatus != caldav.InviteNoResponse {
		t.Fatalf("pending invitation after the purge = %+v (on roster: %v), want unbound and pending", e, ok)
	}
	if _, ok := rosterEntry(t, b, extra, xenaHref); ok {
		t.Fatal("an accepted invitation survived the purge")
	}
}

// TestInvitationPolicy: a recipient domain admits invitations only from the
// partners it lists, with share_from = 'partners'.
func TestInvitationPolicy(t *testing.T) {
	b, _ := invitationDB(t, "calserver_invite_policy")
	p := &storage.DomainPolicy{DB: b.DB}
	admits := func(recipient, sender string) bool {
		t.Helper()
		ok, err := p.AdmitsInvitation(t.Context(), recipient, sender)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if admits("other.example", "example.org") {
		t.Fatal("a domain with no policy row admits invitations")
	}
	mustExec(t, b.DB, `
		INSERT INTO domain_scheduling_policy (domain) VALUES ('other.example');
		INSERT INTO domain_share_partners (domain, partner_domain) VALUES ('other.example', 'example.org');`)
	if admits("other.example", "example.org") {
		t.Fatal("share_from = same_domain admits a listed partner")
	}
	mustExec(t, b.DB, `UPDATE domain_scheduling_policy SET share_from = 'partners' WHERE domain = 'other.example'`)
	if !admits("Other.Example", "EXAMPLE.org") {
		t.Fatal("a listed partner is not admitted")
	}
	if admits("other.example", "third.example") || admits("example.org", "other.example") {
		t.Fatal("an unlisted domain, or the reverse direction, is admitted")
	}
	cached := &storage.CachedInvitationPolicy{Source: p, TTL: time.Hour}
	if ok, err := cached.AdmitsInvitation(t.Context(), "other.example", "example.org"); err != nil || !ok {
		t.Fatalf("cached = %v, %v", ok, err)
	}
}
