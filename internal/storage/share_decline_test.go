package storage_test

import (
	"testing"

	"github.com/migadu/calendsd/internal/caldav"
	"github.com/migadu/calendsd/internal/dav"
)

// A refusal sticks. A calendar is in the sharee's home the moment it is
// first shared; once they have declined it, or deleted it from their home,
// sharing it again only invites them, and it is back in their home when
// they accept and not before. Removing and re-adding them does not get
// around that.
func TestDeclinedShareStaysDeclinedUntilAccepted(t *testing.T) {
	backend := sharingDB(t, "calserver_share_decline")
	calID := ownerCalID(t, backend)
	const bob = "principals/bob"
	const host = "/calendars/alice/default"

	shared := func() []caldav.CalendarInfo {
		t.Helper()
		cals, err := backend.CalendarsForUser(t.Context(), bob)
		if err != nil {
			t.Fatal(err)
		}
		return cals
	}
	reply := func(status int) {
		t.Helper()
		if _, err := backend.ShareReply(t.Context(), bob, host, status, "", "", ""); err != nil {
			t.Fatal(err)
		}
	}
	remove := caldav.Sharee{Href: bobHref, Principal: bob, Access: caldav.AccessNoAccess}

	// First share: accepted outright.
	first := onlyChange(t, mustUpdate(t, backend, calID, bobSet(caldav.AccessRead)))
	if first.Pending || len(shared()) != 1 {
		t.Fatalf("first share: pending=%v, %d calendars in the home; want accepted and 1", first.Pending, len(shared()))
	}

	reply(caldav.InviteDeclined)
	if n := len(shared()); n != 0 {
		t.Fatalf("after declining the home lists %d shared calendars, want 0", n)
	}

	// Shared again: an invitation, not a calendar.
	again := onlyChange(t, mustUpdate(t, backend, calID, bobSet(caldav.AccessRead)))
	if !again.Pending || !again.Created {
		t.Errorf("re-share after a decline: %+v, want a new pending invitation", again)
	}
	if n := len(shared()); n != 0 {
		t.Fatalf("a declined calendar is back in the home after a re-share (%d listed)", n)
	}
	// An update of the pending share keeps it pending.
	if c := onlyChange(t, mustUpdate(t, backend, calID, bobSet(caldav.AccessReadWrite))); !c.Pending || len(shared()) != 0 {
		t.Errorf("updating a pending share: %+v, %d listed; want it still pending", c, len(shared()))
	}
	// Removing and re-adding the sharee does not get around the refusal.
	mustUpdate(t, backend, calID, remove)
	if c := onlyChange(t, mustUpdate(t, backend, calID, bobSet(caldav.AccessRead))); !c.Pending || len(shared()) != 0 {
		t.Errorf("remove and re-add after a decline: %+v, %d listed; want pending", c, len(shared()))
	}
	// The owner sees the invitation as unanswered.
	invites, err := backend.Invites(t.Context(), calID)
	if err != nil {
		t.Fatal(err)
	}
	var bobStatus int
	for _, s := range invites {
		if s.Principal == bob {
			bobStatus = s.InviteStatus
		}
	}
	if bobStatus != caldav.InviteNoResponse {
		t.Errorf("owner's roster shows status %d for the pending sharee, want no-response", bobStatus)
	}

	// Accepting brings it into the home, and clears the refusal: the next
	// share after an ordinary removal is accepted outright again.
	reply(caldav.InviteAccepted)
	if n := len(shared()); n != 1 {
		t.Fatalf("after accepting the home lists %d shared calendars, want 1", n)
	}
	mustUpdate(t, backend, calID, remove)
	if c := onlyChange(t, mustUpdate(t, backend, calID, bobSet(caldav.AccessRead))); c.Pending || len(shared()) != 1 {
		t.Errorf("share after accept and removal: %+v, %d listed; want accepted", c, len(shared()))
	}

	// Somebody else clearing the instance from the sharee's home (an admin,
	// a delegate) is not the sharee refusing it.
	if err := backend.DeleteCalendar(dav.ContextWithPrincipal(t.Context(), "principals/admin"), shared()[0].ID); err != nil {
		t.Fatal(err)
	}
	if c := onlyChange(t, mustUpdate(t, backend, calID, bobSet(caldav.AccessRead))); c.Pending || len(shared()) != 1 {
		t.Errorf("re-share after an admin removed the instance: %+v, %d listed; want accepted", c, len(shared()))
	}
	// The sharee deleting the calendar from their own home is.
	if err := backend.DeleteCalendar(dav.ContextWithPrincipal(t.Context(), bob), shared()[0].ID); err != nil {
		t.Fatal(err)
	}
	if c := onlyChange(t, mustUpdate(t, backend, calID, bobSet(caldav.AccessRead))); !c.Pending || len(shared()) != 0 {
		t.Errorf("re-share after the sharee deleted it: %+v, %d listed; want pending", c, len(shared()))
	}

	// An instance awaiting an answer from before refusals were recorded
	// (no share_declines row) stays listed, as it always was.
	if _, err := backend.DB.Exec(`DELETE FROM share_declines`); err != nil {
		t.Fatal(err)
	}
	if n := len(shared()); n != 1 {
		t.Errorf("a no-response instance without a recorded refusal is hidden (%d listed)", n)
	}
	if _, err := backend.DB.Exec(`INSERT INTO share_declines (calendarid, principaluri, declined_at) VALUES ($1, $2, 0)`,
		calID.Calendar, bob); err != nil {
		t.Fatal(err)
	}

	// The owner's calendar going away takes the refusals with it.
	if err := backend.DeleteCalendar(t.Context(), calID); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := backend.DB.QueryRow(`SELECT count(*) FROM share_declines`).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != 0 {
		t.Errorf("%d refusals left after the calendar was deleted", left)
	}
}
