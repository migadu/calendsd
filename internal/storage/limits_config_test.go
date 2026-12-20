package storage_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/migadu/calendsd/internal/quota"
	"github.com/migadu/calendsd/internal/storage"
	"github.com/migadu/calendsd/internal/storage/storagetest"
)

// The dead-property and export limits come from [limits], through the
// server's composition; 0 is no limit, as for the other limits.
func TestDeadPropertyAndExportLimitsFromConfig(t *testing.T) {
	db := storagetest.NewDB(t, "calserver_b_limits_config")
	backend := &storage.CalDAV{DB: db}
	id, err := backend.CreateCalendar(t.Context(), "principals/admin", "work", nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		uid := fmt.Sprintf("e%d", i)
		ics := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//t//EN\r\nBEGIN:VEVENT\r\nUID:" + uid +
			"\r\nDTSTAMP:20270101T000000Z\r\nDTSTART:20270111T100000Z\r\nDTEND:20270111T110000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
		if _, err := backend.CreateCalendarObject(t.Context(), id, uid+".ics", []byte(ics)); err != nil {
			t.Fatal(err)
		}
	}
	threeProps := `<?xml version="1.0"?><d:propertyupdate xmlns:d="DAV:" xmlns:x="urn:x"><d:set><d:prop>` +
		`<x:a>1</x:a><x:b>2</x:b><x:c>3</x:c></d:prop></d:set></d:propertyupdate>`
	stored := func() (n int) {
		if err := db.QueryRow(`SELECT count(*) FROM propertystorage`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	limited := quota.Limits{MaxDeadProperties: 2, MaxExportObjects: 2}
	davAs(t, db, limited, "principals/admin", "PROPPATCH", "/calendars/admin/work/", threeProps, "Content-Type", "application/xml")
	if n := stored(); n != 0 {
		t.Errorf("max_dead_properties = 2 stored %d of three", n)
	}
	if w := davAs(t, db, limited, "principals/admin", "GET", "/calendars/admin/work/?export", ""); w.Code != http.StatusForbidden {
		t.Errorf("max_export_objects = 2, three objects: export = %d, want 403", w.Code)
	}

	unlimited := quota.Limits{}
	davAs(t, db, unlimited, "principals/admin", "PROPPATCH", "/calendars/admin/work/", threeProps, "Content-Type", "application/xml")
	if n := stored(); n != 3 {
		t.Errorf("max_dead_properties = 0 stored %d of three", n)
	}
	if w := davAs(t, db, unlimited, "principals/admin", "GET", "/calendars/admin/work/?export", ""); w.Code != http.StatusOK || strings.Count(w.Body.String(), "BEGIN:VEVENT") != 3 {
		t.Errorf("max_export_objects = 0: export = %d", w.Code)
	}
}
