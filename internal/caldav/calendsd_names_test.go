package caldav_test

import (
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/migadu/calendsd/internal/dav"
)

// A calendar's read-only marker is {urn:calendsd}read-only and its sync
// token {DAV:}sync-token. sabre's names for them are no longer served
// (docs/design/CALENDSD-NAMES-PLAN.md §3).
func TestSabreCalendarPropertiesAreGone(t *testing.T) {
	srv, backend := lazyServer("principals/user2")
	backend.Calendars[1].SyncToken = "7"
	srv.AddPlugin(&dav.SyncPlugin{})

	req := httptest.NewRequest("PROPFIND", "/calendars/user2/shared/", strings.NewReader(`<?xml version="1.0"?>
	<d:propfind xmlns:d="DAV:" xmlns:s="http://sabredav.org/ns" xmlns:cd="urn:calendsd">
	  <d:prop><cd:read-only/><d:sync-token/><s:read-only/><s:sync-token/></d:prop>
	</d:propfind>`))
	req.Header.Set("Depth", "0")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	body := w.Body.String()
	if w.Code != 207 {
		t.Fatalf("PROPFIND = %d:\n%s", w.Code, body)
	}

	found := regexp.MustCompile(`(?s)<d:propstat>\s*<d:prop>(.*?)</d:prop>\s*<d:status>HTTP/1.1 200`).FindStringSubmatch(body)
	missing := regexp.MustCompile(`(?s)<d:propstat>\s*<d:prop>(.*?)</d:prop>\s*<d:status>HTTP/1.1 404`).FindStringSubmatch(body)
	if found == nil || missing == nil {
		t.Fatalf("want a 200 and a 404 propstat:\n%s", body)
	}
	if !strings.Contains(found[1], ">1</cd:read-only>") || !strings.Contains(found[1], "/sync/7</d:sync-token>") {
		t.Errorf("new names not served:\n%s", body)
	}
	if strings.Count(missing[1], ":read-only/>") != 1 || strings.Count(missing[1], ":sync-token/>") != 1 {
		t.Errorf("sabre's names not answered with 404:\n%s", body)
	}
}
