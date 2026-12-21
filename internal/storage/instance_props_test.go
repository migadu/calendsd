package storage_test

import (
	"encoding/xml"
	"strconv"
	"testing"

	"github.com/migadu/calendsd/internal/caldav"
	"github.com/migadu/calendsd/internal/dav"
	"github.com/migadu/calendsd/internal/storage"
	"github.com/migadu/calendsd/internal/storage/storagetest"
)

// A sharee's name for a shared calendar is the sharee's own, but renaming it
// wrote a change record to the calendar and moved the token every instance
// serves, so the owner and the other sharees synced for nothing
// (review-2026-12 C10). The owner's rename still moves it.
func TestShareeRenameLeavesTheCalendarsSyncToken(t *testing.T) {
	db := storagetest.NewDB(t, "calserver_instance_props")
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
	state := func() (token, changes int) {
		t.Helper()
		if err := db.QueryRow(`SELECT synctoken, (SELECT count(*) FROM calendarchanges WHERE calendarid = $1)
			FROM calendars WHERE id = $1`, calID).Scan(&token, &changes); err != nil {
			t.Fatal(err)
		}
		return token, changes
	}
	rename := func(instance int64, name string) {
		t.Helper()
		pp := dav.NewPropPatch(map[xml.Name]any{{Space: "DAV:", Local: "displayname"}: name})
		backend.UpdateCalendar(t.Context(), caldav.CalendarID{
			Calendar: strconv.FormatInt(calID, 10), Instance: strconv.FormatInt(instance, 10)}, pp)
		if _, ok := pp.Commit(); !ok {
			t.Fatalf("renaming instance %d failed", instance)
		}
		var stored string
		if err := db.QueryRow(`SELECT displayname FROM calendarinstances WHERE id = $1`, instance).Scan(&stored); err != nil || stored != name {
			t.Fatalf("instance %d is named %q (%v), want %q", instance, stored, err, name)
		}
	}

	token, changes := state()
	rename(shareeInst, "Mine")
	if gotToken, gotChanges := state(); gotToken != token || gotChanges != changes {
		t.Errorf("a sharee's rename moved the calendar from token %d with %d changes to token %d with %d",
			token, changes, gotToken, gotChanges)
	}
	rename(ownerInst, "Team")
	if gotToken, gotChanges := state(); gotToken != token+1 || gotChanges != changes+1 {
		t.Errorf("the owner's rename left token %d with %d changes, want %d with %d",
			gotToken, gotChanges, token+1, changes+1)
	}
}
