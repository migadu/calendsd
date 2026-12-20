package storage_test

import (
	"strings"
	"testing"
	"time"

	"github.com/migadu/calendsd/internal/caldav"
	"github.com/migadu/calendsd/internal/storage/storagetest"
)

// A share's common-name and an invitation's organizer name longer than
// their columns used to fail the write: the share POST answered 500, the
// invitation was not stored. They are widened (migration 0011) and
// truncated to the width (review-2026-12 P4).
func TestLongShareNamesAreStored(t *testing.T) {
	backend := sharingDB(t, "calserver_b_narrow_columns")
	calID := ownerCalID(t, backend)
	long := strings.Repeat("Ö", 400)
	if _, err := backend.UpdateInvites(t.Context(), calID, []caldav.Sharee{
		{Href: bobHref, Principal: "principals/bob", CommonName: long, Access: caldav.AccessRead},
	}); err != nil {
		t.Fatalf("a share with a 400-character common-name: %v", err)
	}
	invites, err := backend.Invites(t.Context(), calID)
	if err != nil {
		t.Fatal(err)
	}
	if got := findInvite(t, invites, bobHref).CommonName; got != strings.Repeat("Ö", 255) {
		t.Errorf("common-name stored as %d characters, want 255", len([]rune(got)))
	}

	organizer := strings.Repeat("a", 240) + "@example.org"
	if err := backend.AddNotification(t.Context(), "principals/bob", caldav.InviteNotification{
		ID: "n1", DTStamp: time.Now(), HostURL: "calendars/alice/x", Organizer: "principals/alice",
		OrganizerName: organizer, Access: caldav.AccessRead, InviteStatus: caldav.InviteNoResponse,
	}); err != nil {
		t.Errorf("an invitation from a %d-character address: %v", len(organizer), err)
	}
}

// Every request reads the requester's group memberships, by member; with
// only the (principal_id, member_id) index that was a scan of groupmembers
// (review-2026-12 P6).
func TestGroupMembershipUsesMemberIndex(t *testing.T) {
	db := storagetest.NewDB(t, "calserver_b_groupmember_ix")
	conn, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// One connection for both, so the setting applies to the EXPLAIN.
	if _, err := conn.ExecContext(t.Context(), `SET enable_seqscan = off`); err != nil {
		t.Fatal(err)
	}
	rows, err := conn.QueryContext(t.Context(), `EXPLAIN SELECT principal_id FROM groupmembers WHERE member_id = 42`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan strings.Builder
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		plan.WriteString(line + "\n")
	}
	if !strings.Contains(plan.String(), "groupmembers_member_ix") {
		t.Errorf("the membership lookup does not use groupmembers_member_ix:\n%s", plan.String())
	}
}
