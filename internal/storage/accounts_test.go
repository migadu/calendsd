package storage_test

// The account API's storage: AccountStatus, Accounts, and the cascade delete
// taking the tombstone with it. Postgres-only, like the other AdminWrites
// tests.

import (
	"errors"
	"testing"

	"github.com/migadu/calendsd/internal/storage"
)

func mustCreateUser(t *testing.T, w *storage.AdminWrites, username string) {
	t.Helper()
	if err := w.CreateUser(t.Context(), username, storage.BlockedDigestA1(), username, ""); err != nil {
		t.Fatal(err)
	}
}

// TestDeleteUserCascadeRemovesTombstone covers the purge of a soft-deleted
// account leaving its tombstone behind: an account created later under the
// same name was refused at login and then deleted by the retention sweep.
func TestDeleteUserCascadeRemovesTombstone(t *testing.T) {
	db := openContactsScratchDB(t, "calserver_d_cascade_tomb")
	writes := &storage.AdminWrites{DB: db}
	users := &storage.Users{DB: db}
	mustCreateUser(t, writes, "eve@example.org")
	if err := writes.ScheduleDelete(t.Context(), "eve@example.org", 14, ""); err != nil {
		t.Fatal(err)
	}
	if err := writes.DeleteUserCascade(t.Context(), "eve@example.org"); err != nil {
		t.Fatal(err)
	}
	if del, err := users.IsDeleted(t.Context(), "principals/eve@example.org"); err != nil || del {
		t.Fatalf("IsDeleted after the purge = %v, %v; want the tombstone gone", del, err)
	}

	// A new account of the same name is not caught by a later sweep.
	mustCreateUser(t, writes, "eve@example.org")
	if _, err := db.Exec(`UPDATE deleted_principals SET purge_after = now() - interval '1 hour'`); err != nil {
		t.Fatal(err)
	}
	if purged, err := writes.PurgeExpired(t.Context()); err != nil || len(purged) != 0 {
		t.Fatalf("PurgeExpired = %+v, %v; want nothing purged", purged, err)
	}
	if st, err := writes.AccountStatus(t.Context(), "eve@example.org"); err != nil || !st.Exists || st.Deleted {
		t.Fatalf("AccountStatus of the new account = %+v, %v; want existing, not deleted", st, err)
	}
}

// A tombstone whose principal is already gone is removed, and that is a
// success; with neither, the delete reports ErrNoPrincipal.
func TestDeleteUserCascadeTombstoneOnly(t *testing.T) {
	db := openContactsScratchDB(t, "calserver_d_cascade_tomb_only")
	writes := &storage.AdminWrites{DB: db}
	if _, err := db.Exec(`INSERT INTO deleted_principals (principal, username, purge_after)
VALUES ('principals/gone@example.org', 'gone@example.org', now() + interval '14 days')`); err != nil {
		t.Fatal(err)
	}
	if err := writes.DeleteUserCascade(t.Context(), "gone@example.org"); err != nil {
		t.Fatalf("purge of a tombstone without a principal: %v", err)
	}
	if st, err := writes.AccountStatus(t.Context(), "gone@example.org"); err != nil || st.Exists {
		t.Fatalf("AccountStatus = %+v, %v; want nothing left", st, err)
	}
	if err := writes.DeleteUserCascade(t.Context(), "gone@example.org"); !errors.Is(err, storage.ErrNoPrincipal) {
		t.Fatalf("second purge = %v, want ErrNoPrincipal", err)
	}
}

func TestAccountStatus(t *testing.T) {
	db := openContactsScratchDB(t, "calserver_d_account_status")
	writes := &storage.AdminWrites{DB: db}
	ctx := t.Context()

	st, err := writes.AccountStatus(ctx, "nobody@example.org")
	if err != nil || st.Exists || st.Deleted {
		t.Fatalf("unknown account = %+v, %v; want not existing", st, err)
	}
	if _, err := writes.AccountStatus(ctx, "a/b"); !errors.Is(err, storage.ErrInvalidUsername) {
		t.Fatalf("AccountStatus(a/b) = %v, want ErrInvalidUsername", err)
	}

	mustCreateUser(t, writes, "amy@example.org")
	cal := &storage.CalDAV{DB: db}
	for _, uri := range []string{"work", "home"} {
		if _, err := cal.CreateCalendar(ctx, "principals/amy@example.org", uri, nil); err != nil {
			t.Fatal(err)
		}
	}
	card := &storage.CardDAV{DB: db}
	if _, err := card.CreateAddressBook(ctx, "principals/amy@example.org", "contacts", nil); err != nil {
		t.Fatal(err)
	}
	st, err = writes.AccountStatus(ctx, "amy@example.org")
	if err != nil {
		t.Fatal(err)
	}
	if !st.Exists || st.Deleted || st.Calendars != 2 || st.AddressBooks != 1 ||
		st.Principal != "principals/amy@example.org" {
		t.Fatalf("AccountStatus = %+v; want existing, 2 calendars, 1 address book", st)
	}

	if err := writes.ScheduleDelete(ctx, "amy@example.org", 14, "mailbox deleted"); err != nil {
		t.Fatal(err)
	}
	st, err = writes.AccountStatus(ctx, "amy@example.org")
	if err != nil {
		t.Fatal(err)
	}
	if !st.Exists || !st.Deleted || st.Reason != "mailbox deleted" || !st.PurgeAfter.After(st.DeletedAt) {
		t.Fatalf("AccountStatus after soft delete = %+v", st)
	}
}

func TestAccounts(t *testing.T) {
	db := openContactsScratchDB(t, "calserver_d_accounts")
	writes := &storage.AdminWrites{DB: db}
	ctx := t.Context()
	// The scratch database may come with a seeded account; start from none.
	if _, err := db.Exec(`DELETE FROM principals; DELETE FROM users`); err != nil {
		t.Fatal(err)
	}
	for _, u := range []string{"a@one.example", "b@one.example", "c@two.example", "d@two.example"} {
		mustCreateUser(t, writes, u)
	}
	if err := writes.ScheduleDelete(ctx, "b@one.example", 14, ""); err != nil {
		t.Fatal(err)
	}

	names := func(as []storage.Account) []string {
		var out []string
		for _, a := range as {
			out = append(out, a.Username)
		}
		return out
	}
	check := func(label string, f storage.AccountFilter, limit, offset, wantTotal int, want ...string) {
		t.Helper()
		got, total, err := writes.Accounts(ctx, f, limit, offset)
		if err != nil {
			t.Fatalf("%s: %v", label, err)
		}
		if total != wantTotal || len(got) != len(want) {
			t.Fatalf("%s: got %v (total %d), want %v (total %d)", label, names(got), total, want, wantTotal)
		}
		for i := range want {
			if got[i].Username != want[i] {
				t.Fatalf("%s: got %v, want %v", label, names(got), want)
			}
		}
	}
	// The proxy sub-principals CreateUser adds are not accounts.
	check("all", storage.AccountFilter{}, 10, 0, 4, "a@one.example", "b@one.example", "c@two.example", "d@two.example")
	check("active", storage.AccountFilter{Status: "active"}, 10, 0, 3, "a@one.example", "c@two.example", "d@two.example")
	check("deleted", storage.AccountFilter{Status: "deleted"}, 10, 0, 1, "b@one.example")
	check("domain", storage.AccountFilter{Domain: "TWO.example"}, 10, 0, 2, "c@two.example", "d@two.example")
	check("domain and status", storage.AccountFilter{Domain: "one.example", Status: "active"}, 10, 0, 1, "a@one.example")
	check("page", storage.AccountFilter{}, 2, 1, 4, "b@one.example", "c@two.example")
	check("past the end", storage.AccountFilter{}, 2, 10, 4)
	// After pages by name, and the total is what is still to come.
	check("after", storage.AccountFilter{After: "b@one.example"}, 10, 0, 2, "c@two.example", "d@two.example")
	check("after, active", storage.AccountFilter{After: "a@one.example", Status: "active"}, 1, 0, 2, "c@two.example")
	check("after the last", storage.AccountFilter{After: "d@two.example"}, 10, 0, 0)

	got, _, err := writes.Accounts(ctx, storage.AccountFilter{Status: "deleted"}, 10, 0)
	if err != nil || len(got) != 1 || !got[0].Deleted || got[0].PurgeAfter.IsZero() {
		t.Fatalf("deleted account row = %+v, %v", got, err)
	}
	if _, _, err := writes.Accounts(ctx, storage.AccountFilter{Status: "bogus"}, 10, 0); !errors.Is(err, storage.ErrInvalidFilter) {
		t.Fatalf("bogus status = %v, want ErrInvalidFilter", err)
	}

	// A tombstone whose principal is gone still blocks its name, so it is
	// listed, as deleted.
	if _, err := db.Exec(`INSERT INTO deleted_principals (principal, username, purge_after)
VALUES ('principals/z@gone.example', 'z@gone.example', now() + interval '14 days')`); err != nil {
		t.Fatal(err)
	}
	check("deleted, with an orphan tombstone", storage.AccountFilter{Status: "deleted"}, 10, 0, 2, "b@one.example", "z@gone.example")
	check("active, with an orphan tombstone", storage.AccountFilter{Status: "active"}, 10, 0, 3, "a@one.example", "c@two.example", "d@two.example")
	check("all, with an orphan tombstone", storage.AccountFilter{}, 10, 0, 5,
		"a@one.example", "b@one.example", "c@two.example", "d@two.example", "z@gone.example")
}
