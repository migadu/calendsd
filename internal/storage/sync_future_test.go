package storage_test

import (
	"strconv"
	"testing"

	"github.com/migadu/calendsd/internal/storage"
	"github.com/migadu/calendsd/internal/storage/storagetest"
)

// A sync token past the collection's own was never handed out by it, as
// after a restore from backup: the client must start over. It used to get
// an empty delta, and then never saw the changes in between
// (review-2026-12 P5).
func TestFutureSyncTokenIsInvalid(t *testing.T) {
	db := storagetest.NewDB(t, "calserver_b_sync_future")
	backend := &storage.CalDAV{DB: db}
	id, err := backend.CreateCalendar(t.Context(), "principals/admin", "work", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := backend.CreateCalendarObject(t.Context(), id, "a.ics", []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//t//EN\r\nBEGIN:VEVENT\r\nUID:a\r\nDTSTAMP:20270101T000000Z\r\nDTSTART:20270111T100000Z\r\nDTEND:20270111T110000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")); err != nil {
		t.Fatal(err)
	}
	initial, err := backend.ChangesForCalendar(t.Context(), id, "", 1, 0)
	if err != nil || initial == nil {
		t.Fatalf("initial sync = %v, %v", initial, err)
	}
	current, _ := strconv.ParseInt(initial.SyncToken, 10, 64)

	if cs, err := backend.ChangesForCalendar(t.Context(), id, initial.SyncToken, 1, 0); err != nil || cs == nil {
		t.Errorf("the current token = %v, %v; want an empty delta", cs, err)
	}
	if cs, err := backend.ChangesForCalendar(t.Context(), id, strconv.FormatInt(current+5, 10), 1, 0); err != nil || cs != nil {
		t.Errorf("a token past the collection's = %+v, %v; want nil (valid-sync-token)", cs, err)
	}
}

// Deleting an address book deletes its push subscriptions, as deleting a
// calendar does; they used to linger until they expired (review-2026-12 P7).
func TestDeletingAnAddressBookDeletesItsPushSubscriptions(t *testing.T) {
	db := storagetest.NewDB(t, "calserver_b_ab_push")
	backend := &storage.CardDAV{DB: db}
	id, err := backend.CreateAddressBook(t.Context(), "principals/admin", "contacts", nil)
	if err != nil {
		t.Fatal(err)
	}
	other, err := backend.CreateAddressBook(t.Context(), "principals/admin", "other", nil)
	if err != nil {
		t.Fatal(err)
	}
	for i, book := range []string{id, other} {
		mustExec(t, db, `INSERT INTO push_subscriptions (token, collection_kind, collection_id, collection_path,
    principal_uri, push_resource, p256dh, auth_secret, expires)
VALUES ('t`+strconv.Itoa(i)+`', 'addressbook', '`+book+`', 'addressbooks/admin/x', 'principals/admin',
    'https://push.example/`+strconv.Itoa(i)+`', 'P', 'A', now() + interval '1 day')`)
	}
	if err := backend.DeleteAddressBook(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	var left []string
	rows, err := db.Query(`SELECT collection_id FROM push_subscriptions`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			t.Fatal(err)
		}
		left = append(left, c)
	}
	if len(left) != 1 || left[0] != other {
		t.Errorf("subscriptions left for %v, want only the other book's (%s)", left, other)
	}
}
