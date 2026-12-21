package storage_test

// Every writer locks the collection row before its members (review-2026-12
// P2, P3, P8). Each test holds a transaction open in the shape another
// writer has, starts the write under test, waits until it is blocked behind
// that transaction, and then lets the first one go on. Needs the dev
// Postgres; skips when it is absent.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/migadu/calendsd/internal/caldav"
	"github.com/migadu/calendsd/internal/dav"
	"github.com/migadu/calendsd/internal/storage"
	"github.com/migadu/calendsd/internal/storage/storagetest"
)

// waitForBlockedLock returns once some session of db waits for a lock, which
// is how the tests know the write they started has got as far as it can.
func waitForBlockedLock(t *testing.T, db *sql.DB) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var waiting int
		if err := db.QueryRow(`SELECT count(*) FROM pg_locks WHERE NOT granted`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("the write never waited for the open transaction")
}

func beginTx(t *testing.T, db *sql.DB) *sql.Tx {
	t.Helper()
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	return tx
}

func mustTxExec(t *testing.T, tx *sql.Tx, query string, args ...any) {
	t.Helper()
	if _, err := tx.Exec(query, args...); err != nil {
		t.Fatalf("%v\n%s", err, query)
	}
}

// A card write and "delete all contacts" used to lock in opposite orders:
// the write the card and then the book, the bulk delete the book and then
// the cards. Run together, Postgres aborted one of them as a deadlock.
func TestCardWriteAndDeleteAllDoNotDeadlock(t *testing.T) {
	db := storagetest.NewDB(t, "calserver_lock_order")
	backend := &storage.CardDAV{DB: db}
	book, err := backend.CreateAddressBook(t.Context(), "principals/admin", "contacts", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := backend.CreateCard(t.Context(), book, "a.vcf", []byte(fmt.Sprintf(testVCF, "a", "A"))); err != nil {
		t.Fatal(err)
	}

	// DeleteAllCards, stopped after its first statement.
	bulk := beginTx(t, db)
	mustTxExec(t, bulk, `SELECT synctoken FROM addressbooks WHERE id = $1 FOR UPDATE`, book)

	updated := make(chan error, 1)
	go func() {
		_, err := backend.UpdateCard(context.Background(), book, "a.vcf", []byte(fmt.Sprintf(testVCF, "a", "A2")))
		updated <- err
	}()
	waitForBlockedLock(t, db)

	// The rest of it. With the card locked by the update, this waited for
	// the update while the update waited for the book.
	mustTxExec(t, bulk, `DELETE FROM cards WHERE addressbookid = $1`, book)
	if err := bulk.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-updated; !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("update after the delete = %v, want ErrNotFound", err)
	}
}

// Deleting an address book removed its cards and then the book, so a card
// that a concurrent create had inserted but not yet committed outlived it.
func TestDeleteAddressBookTakesCardBeingCreated(t *testing.T) {
	db := storagetest.NewDB(t, "calserver_lock_orphan")
	backend := &storage.CardDAV{DB: db}
	book, err := backend.CreateAddressBook(t.Context(), "principals/admin", "contacts", nil)
	if err != nil {
		t.Fatal(err)
	}

	// A create as it used to run: the card, then the book's sync token.
	create := beginTx(t, db)
	mustTxExec(t, create, `INSERT INTO cards (addressbookid, uri, carddata, lastmodified, etag, size)
VALUES ($1, 'late.vcf', 'x', 0, 'e', 1)`, book)
	mustTxExec(t, create, `UPDATE addressbooks SET synctoken = synctoken + 1 WHERE id = $1`, book)

	deleted := make(chan error, 1)
	go func() { deleted <- backend.DeleteAddressBook(context.Background(), book) }()
	waitForBlockedLock(t, db)
	if err := create.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-deleted; err != nil {
		t.Fatal(err)
	}
	var left int
	if err := db.QueryRow(`SELECT count(*) FROM cards WHERE addressbookid = $1`, book).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != 0 {
		t.Fatalf("%d card(s) outlived their address book", left)
	}
}

// The no-uid-conflict check ran before the write's transaction, so two
// creates of one UID under different names both passed it and both were
// stored. Storage checks again under the calendar's lock.
func TestCreateRechecksUIDUnderLock(t *testing.T) {
	db := storagetest.NewDB(t, "calserver_lock_uid")
	mustExec(t, db,
		`INSERT INTO calendars (synctoken, components) VALUES (1, 'VEVENT');
		 INSERT INTO calendarinstances (calendarid, principaluri, access, uri)
		 VALUES (currval('calendars_id_seq'), 'principals/admin', 1, 'default')`)
	var calID int64
	if err := db.QueryRow(`SELECT id FROM calendars LIMIT 1`).Scan(&calID); err != nil {
		t.Fatal(err)
	}
	backend := &storage.CalDAV{DB: db}
	id := caldav.CalendarID{Calendar: strconv.FormatInt(calID, 10)}
	event := func(uid string) []byte {
		return []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//t//EN\r\nBEGIN:VEVENT\r\nUID:" + uid +
			"\r\nDTSTAMP:20270101T000000Z\r\nDTSTART:20270111T100000Z\r\nDTEND:20270111T110000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")
	}
	wantConflict := func(what string, err error) {
		t.Helper()
		var de *dav.Error
		if !errors.As(err, &de) || len(de.Precondition) != 1 || de.Precondition[0].Local != "no-uid-conflict" {
			t.Fatalf("%s = %v, want the no-uid-conflict 403", what, err)
		}
	}

	// A create of "dup", committed only once the second create waits.
	first := beginTx(t, db)
	mustTxExec(t, first, `SELECT 1 FROM calendars WHERE id = $1 FOR NO KEY UPDATE`, calID)
	mustTxExec(t, first, `INSERT INTO calendarobjects (calendarid, uri, calendardata, lastmodified, etag, size, componenttype, uid)
VALUES ($1, 'a.ics', $2, 0, 'e', 1, 'VEVENT', 'dup')`, calID, event("dup"))
	second := make(chan error, 1)
	go func() {
		_, err := backend.CreateCalendarObject(context.Background(), id, "b.ics", event("dup"))
		second <- err
	}()
	waitForBlockedLock(t, db)
	if err := first.Commit(); err != nil {
		t.Fatal(err)
	}
	wantConflict("second create of the UID", <-second)

	// Taking another object's UID by an update is refused as well.
	if _, err := backend.CreateCalendarObject(t.Context(), id, "c.ics", event("other")); err != nil {
		t.Fatal(err)
	}
	_, err := backend.UpdateCalendarObject(t.Context(), id, "c.ics", event("dup"))
	wantConflict("update to a taken UID", err)

	// Duplicates stored before the rule stay editable.
	mustExec(t, db, fmt.Sprintf(`INSERT INTO calendarobjects
       (calendarid, uri, calendardata, lastmodified, etag, size, componenttype, uid)
VALUES (%d, 'legacy.ics', 'x', 0, 'e', 1, 'VEVENT', 'dup')`, calID))
	if _, err := backend.UpdateCalendarObject(t.Context(), id, "legacy.ics", event("dup")); err != nil {
		t.Fatalf("editing a legacy duplicate: %v", err)
	}
}

// Deleting a shared calendar locked the calendar and then its instances,
// while a sharee's PROPPATCH locks their instance and then the calendar
// (recordChange): run together, Postgres aborted one as a deadlock. Since
// review-2026-12 C10 only the owner's PROPPATCH goes on to the calendar; the
// transaction below still takes the two locks in that order by hand, which
// is the order the delete has to tolerate from any writer.
func TestDeleteSharedCalendarAndShareeProppatchDoNotDeadlock(t *testing.T) {
	db := storagetest.NewDB(t, "calserver_lock_shared_delete")
	mustExec(t, db,
		`INSERT INTO calendars (synctoken, components) VALUES (1, 'VEVENT');
		 INSERT INTO calendarinstances (calendarid, principaluri, access, uri)
		 VALUES (currval('calendars_id_seq'), 'principals/owner', 1, 'default'),
		        (currval('calendars_id_seq'), 'principals/sharee', 3, 'shared')`)
	var calID, ownerInst, shareeInst int64
	if err := db.QueryRow(`SELECT calendarid, id FROM calendarinstances WHERE access = 1`).Scan(&calID, &ownerInst); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT id FROM calendarinstances WHERE access = 3`).Scan(&shareeInst); err != nil {
		t.Fatal(err)
	}
	backend := &storage.CalDAV{DB: db}

	// The sharee's PROPPATCH (UpdateCalendar), stopped after its first
	// statement.
	proppatch := beginTx(t, db)
	mustTxExec(t, proppatch, `UPDATE calendarinstances SET displayname = 'Mine' WHERE id = $1`, shareeInst)

	deleted := make(chan error, 1)
	go func() {
		deleted <- backend.DeleteCalendar(context.Background(), caldav.CalendarID{
			Calendar: strconv.FormatInt(calID, 10), Instance: strconv.FormatInt(ownerInst, 10)})
	}()
	waitForBlockedLock(t, db)

	// Its change record, which needs the calendar's row.
	mustTxExec(t, proppatch, `UPDATE calendars SET synctoken = synctoken + 1 WHERE id = $1`, calID)
	if err := proppatch.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-deleted; err != nil {
		t.Fatalf("delete: %v", err)
	}
}
