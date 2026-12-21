package storage_test

import (
	"strings"
	"testing"

	"github.com/migadu/calendsd/internal/quota"
)

// A PUT body that is not UTF-8, or holds a NUL, cannot go into the text
// columns production keeps object data in: the database refused it and the
// client got a 500. The bytea columns of migration 0001, which the tests
// ran on, took it as sent, so nothing showed it. A Latin-1 body is now
// stored as UTF-8, as sabre/dav stored it, and a NUL is refused, on either
// schema (run with CALENDSD_TEST_PRODUCTION_SCHEMA=1 for production's).
func TestPutBodiesThatAreNotUTF8(t *testing.T) {
	f := quotaDB(t, "calserver_text_bodies")
	limits := quota.Limits{}
	event := func(uid, summary string) string {
		return "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//t//EN\r\nBEGIN:VEVENT\r\nUID:" + uid +
			"\r\nDTSTAMP:20260101T000000Z\r\nDTSTART:20260601T100000Z\r\nSUMMARY:" + summary +
			"\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	}
	card := func(uid, fn string) string {
		return "BEGIN:VCARD\r\nVERSION:3.0\r\nUID:" + uid + "\r\nFN:" + fn + "\r\nEND:VCARD\r\n"
	}
	put := func(path, body, contentType string) int {
		t.Helper()
		return davAs(t, f.db, limits, qAlice, "PUT", path, body, "Content-Type", contentType).Code
	}
	stored := func(query string) string {
		t.Helper()
		var data string
		if err := f.db.QueryRow(query).Scan(&data); err != nil {
			t.Fatal(err)
		}
		return data
	}

	if code := put("/calendars/alice/default/latin.ics", event("latin", "Caf\xe9 Z\xfcrich"), "text/calendar"); code != 201 {
		t.Errorf("PUT of a Latin-1 event = %d, want 201", code)
	} else if data := stored(`SELECT calendardata FROM calendarobjects WHERE uri = 'latin.ics'`); !strings.Contains(data, "SUMMARY:Café Zürich") {
		t.Errorf("the Latin-1 event was not stored as UTF-8:\n%q", data)
	}
	if code := put("/addressbooks/alice/contacts/latin.vcf", card("latin", "Ren\xe9e"), "text/vcard"); code != 201 {
		t.Errorf("PUT of a Latin-1 card = %d, want 201", code)
	} else if data := stored(`SELECT carddata FROM cards WHERE uri = 'latin.vcf'`); !strings.Contains(data, "FN:Renée") {
		t.Errorf("the Latin-1 card was not stored as UTF-8:\n%q", data)
	}

	if code := put("/calendars/alice/default/nul.ics", event("nul", "A\x00B"), "text/calendar"); code != 400 {
		t.Errorf("PUT of an event with a NUL = %d, want 400", code)
	}
	if code := put("/addressbooks/alice/contacts/nul.vcf", card("nul", "A\x00B"), "text/vcard"); code != 415 {
		t.Errorf("PUT of a card with a NUL = %d, want 415", code)
	}
	if n := countWhere(t, f.db, `calendarobjects WHERE uri = 'nul.ics'`) + countWhere(t, f.db, `cards WHERE uri = 'nul.vcf'`); n != 0 {
		t.Errorf("%d objects with a NUL were stored", n)
	}
}
