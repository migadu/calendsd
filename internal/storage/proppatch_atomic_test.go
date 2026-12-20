package storage_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/migadu/calendsd/internal/quota"
	"github.com/migadu/calendsd/internal/storage"
	"github.com/migadu/calendsd/internal/storage/storagetest"
)

// A PROPPATCH applies all its properties or none (RFC 4918 §9.2). The
// calendar's columns and its dead properties are written by separate
// handlers; when the dead property was refused, the new displayname used to
// stay applied, reported 424 (review-2026-12 D4).
func TestPropPatchIsAllOrNothing(t *testing.T) {
	db := storagetest.NewDB(t, "calserver_b_proppatch_atomic")
	backend := &storage.CalDAV{DB: db}
	id, err := backend.CreateCalendar(t.Context(), "principals/admin", "work", nil)
	if err != nil {
		t.Fatal(err)
	}
	var lastBody string
	patch := func(deadValue string) int {
		body := `<?xml version="1.0"?><d:propertyupdate xmlns:d="DAV:" xmlns:x="urn:x"><d:set><d:prop>` +
			`<d:displayname>Renamed</d:displayname><x:note>` + deadValue + `</x:note></d:prop></d:set></d:propertyupdate>`
		w := davAs(t, db, quota.Limits{MaxDeadPropertyBytes: 64 << 10}, "principals/admin", "PROPPATCH", "/calendars/admin/work/", body,
			"Content-Type", "application/xml")
		lastBody = w.Body.String()
		return w.Code
	}
	name := func() string {
		var n *string
		if err := db.QueryRow(`SELECT displayname FROM calendarinstances WHERE id = $1`, id.Instance).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n == nil {
			return ""
		}
		return *n
	}

	if code := patch(strings.Repeat("v", 70<<10)); code != http.StatusMultiStatus {
		t.Fatalf("PROPPATCH = %d", code)
	}
	if got := name(); got == "Renamed" {
		t.Error("the displayname was applied although the patch failed")
	}
	// Rolled back, so not reported 200 either.
	if strings.Contains(lastBody, "200 OK") || !strings.Contains(lastBody, "424") {
		t.Errorf("the rolled-back displayname is not reported 424:\n%s", lastBody)
	}
	var dead int
	if err := db.QueryRow(`SELECT count(*) FROM propertystorage`).Scan(&dead); err != nil || dead != 0 {
		t.Errorf("%d dead properties stored by a failed patch (%v)", dead, err)
	}

	if code := patch("short"); code != http.StatusMultiStatus {
		t.Fatalf("PROPPATCH = %d", code)
	}
	if got := name(); got != "Renamed" {
		t.Errorf("a successful patch left the displayname %q", got)
	}
}

// The inbox's calendar-availability is written in the PROPPATCH's
// transaction too: it used to commit on its own, before a dead property in
// the same request was refused (review of review-2026-12 D4).
func TestInboxPropPatchIsAllOrNothing(t *testing.T) {
	db := storagetest.NewDB(t, "calserver_b_proppatch_inbox")
	if _, err := (&storage.CalDAV{DB: db}).CreateCalendar(t.Context(), "principals/admin", "work", nil); err != nil {
		t.Fatal(err)
	}
	avail := "BEGIN:VCALENDAR&#13;\nVERSION:2.0&#13;\nPRODID:-//t//t//EN&#13;\nBEGIN:VAVAILABILITY&#13;\nUID:av&#13;\nDTSTAMP:20270101T000000Z&#13;\n" +
		"BEGIN:AVAILABLE&#13;\nUID:a1&#13;\nDTSTAMP:20270101T000000Z&#13;\nDTSTART:20270104T090000Z&#13;\nDTEND:20270104T170000Z&#13;\nRRULE:FREQ=WEEKLY&#13;\nEND:AVAILABLE&#13;\n" +
		"END:VAVAILABILITY&#13;\nEND:VCALENDAR&#13;\n"
	body := `<?xml version="1.0"?><d:propertyupdate xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav" xmlns:x="urn:x"><d:set><d:prop>` +
		`<c:calendar-availability>` + avail + `</c:calendar-availability><x:note>` + strings.Repeat("v", 70<<10) + `</x:note>` +
		`</d:prop></d:set></d:propertyupdate>`
	w := davAs(t, db, quota.Limits{MaxDeadPropertyBytes: 64 << 10}, "principals/admin", "PROPPATCH", "/calendars/admin/inbox/", body, "Content-Type", "application/xml")
	if w.Code != http.StatusMultiStatus {
		t.Fatalf("PROPPATCH = %d: %s", w.Code, w.Body.String())
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM calendar_availability`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("calendar-availability stored by a refused PROPPATCH:\n%s", w.Body.String())
	}
}
