package storage_test

// The sharee cap and the invite-notification cleanup, on the sharingDB
// fixture (Alice owns one calendar; Bob and Carol resolve).

import (
	"errors"
	"net/http"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/migadu/calendsd/internal/caldav"
	"github.com/migadu/calendsd/internal/dav"
)

// TestUpdateInvitesCapsSharees: a calendar holds at most caldav.MaxSharees
// sharees. The request that would pass the cap is refused whole; changing
// and removing sharees still works at the cap.
func TestUpdateInvitesCapsSharees(t *testing.T) {
	backend := sharingDB(t, "calserver_share_cap")
	calID := ownerCalID(t, backend)

	sharee := func(i int) caldav.Sharee {
		name := "p" + strconv.Itoa(i)
		return caldav.Sharee{Href: "mailto:" + name + "@example.org", Principal: "principals/" + name, Access: caldav.AccessRead}
	}
	var full []caldav.Sharee
	for i := 0; i < caldav.MaxSharees; i++ {
		full = append(full, sharee(i))
	}
	if changes := mustUpdate(t, backend, calID, full...); len(changes) != caldav.MaxSharees {
		t.Fatalf("filling the roster reported %d changes, want %d", len(changes), caldav.MaxSharees)
	}

	changes, err := backend.UpdateInvites(t.Context(), calID, []caldav.Sharee{sharee(1000), bobSet(caldav.AccessRead)})
	var davErr *dav.Error
	if !errors.As(err, &davErr) || davErr.Status != http.StatusForbidden || changes != nil {
		t.Fatalf("over the cap = %+v, %v; want a 403 and no changes", changes, err)
	}
	if n := countRows(t, backend, `access IN (2, 3)`); n != caldav.MaxSharees {
		t.Fatalf("sharee rows = %d after the refusal, want %d", n, caldav.MaxSharees)
	}

	// At the cap an existing sharee can be changed, and a removal makes room.
	rw := sharee(0)
	rw.Access = caldav.AccessReadWrite
	if c := onlyChange(t, mustUpdate(t, backend, calID, rw)); c.Created || c.Access != caldav.AccessReadWrite {
		t.Fatalf("access change at the cap = %+v", c)
	}
	gone := sharee(1)
	gone.Access = caldav.AccessNoAccess
	if c := onlyChange(t, mustUpdate(t, backend, calID, gone, bobSet(caldav.AccessRead))); !c.Created {
		t.Fatalf("swap at the cap = %+v, want bob added", c)
	}
}

// TestShareNotificationRemovedWithShare: the invite notification in a
// sharee's inbox goes when the owner removes the share and when the sharee
// declines it. It used to stay for good.
func TestShareNotificationRemovedWithShare(t *testing.T) {
	backend := sharingDB(t, "calserver_share_notif_cleanup")
	calID := ownerCalID(t, backend)

	invite := func(principal string) {
		t.Helper()
		if err := backend.AddNotification(t.Context(), principal, caldav.InviteNotification{
			ID: caldav.NotificationID(calID.Calendar, principal), DTStamp: time.Now(),
			HostURL: "calendars/alice/default", Organizer: "principals/alice",
			Access: caldav.AccessRead, InviteStatus: caldav.InviteNoResponse,
		}); err != nil {
			t.Fatal(err)
		}
	}
	inbox := func(principal string) int {
		t.Helper()
		items, err := backend.NotificationsForPrincipal(t.Context(), principal)
		if err != nil {
			t.Fatal(err)
		}
		return len(items)
	}
	carol := caldav.Sharee{Href: carolHref, Principal: "principals/carol", Access: caldav.AccessRead}
	mustUpdate(t, backend, calID, bobSet(caldav.AccessRead), carol)
	invite("principals/bob")
	invite("principals/carol")

	// The owner removes Bob, naming him by an address that no longer resolves.
	mustUpdate(t, backend, calID, caldav.Sharee{Href: bobHref, Access: caldav.AccessNoAccess})
	if n := inbox("principals/bob"); n != 0 {
		t.Errorf("bob's inbox holds %d notification(s) after the share was removed, want 0", n)
	}
	if n := inbox("principals/carol"); n != 1 {
		t.Errorf("carol's inbox holds %d notification(s), want hers untouched", n)
	}

	if _, err := backend.ShareReply(t.Context(), "principals/carol", "/calendars/alice/default", caldav.InviteDeclined, "", "", ""); err != nil {
		t.Fatal(err)
	}
	if n := inbox("principals/carol"); n != 0 {
		t.Errorf("carol's inbox holds %d notification(s) after she declined, want 0", n)
	}
}

// Notifications stored before the id was derived from the calendar and the
// sharee cannot be found by id. They are found by the calendar they are
// about, in every form its path has been stored in, and a notification
// about another calendar is left alone.
func TestOldFormatShareNotificationsAreRemovedWithShare(t *testing.T) {
	backend := sharingDB(t, "calserver_share_notif_legacy")
	calID := ownerCalID(t, backend)
	mustUpdate(t, backend, calID, bobSet(caldav.AccessRead))

	for id, host := range map[string]string{
		"legacy-bare":     "calendars/alice/default",
		"legacy-slashes":  "/calendars/alice/default/",
		"legacy-absolute": "https://cal.example/dav/calendars/alice/default",
		"other-calendar":  "calendars/alice/other",
		"other-suffix":    "calendars/malice/default",
		"other-sharer":    "calendars/alice/default",
	} {
		organizer := "principals/alice"
		if id == "other-sharer" {
			organizer = "principals/carol"
		}
		if err := backend.AddNotification(t.Context(), "principals/bob", caldav.InviteNotification{
			ID: id, DTStamp: time.Now(), HostURL: host, Organizer: organizer,
			Access: caldav.AccessRead, InviteStatus: caldav.InviteNoResponse,
		}); err != nil {
			t.Fatal(err)
		}
	}
	mustUpdate(t, backend, calID, caldav.Sharee{Href: bobHref, Principal: "principals/bob", Access: caldav.AccessNoAccess})

	items, err := backend.NotificationsForPrincipal(t.Context(), "principals/bob")
	if err != nil {
		t.Fatal(err)
	}
	var left []string
	for _, n := range items {
		left = append(left, n.ID)
	}
	slices.Sort(left)
	if want := []string{"other-calendar", "other-sharer", "other-suffix"}; !slices.Equal(left, want) {
		t.Errorf("notifications left after the share was removed = %v, want %v", left, want)
	}
}
