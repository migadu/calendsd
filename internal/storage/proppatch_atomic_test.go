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
	patch := func(deadValue string) int {
		body := `<?xml version="1.0"?><d:propertyupdate xmlns:d="DAV:" xmlns:x="urn:x"><d:set><d:prop>` +
			`<d:displayname>Renamed</d:displayname><x:note>` + deadValue + `</x:note></d:prop></d:set></d:propertyupdate>`
		return davAs(t, db, quota.Limits{}, "principals/admin", "PROPPATCH", "/calendars/admin/work/", body,
			"Content-Type", "application/xml").Code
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
