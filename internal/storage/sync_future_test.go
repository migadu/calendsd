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
