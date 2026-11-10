package caldav_test

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/migadu/calendsd/internal/acl"
	"github.com/migadu/calendsd/internal/auth"
	"github.com/migadu/calendsd/internal/caldav"
	"github.com/migadu/calendsd/internal/dav"
	"github.com/migadu/calendsd/internal/dav/mock"
	"github.com/migadu/calendsd/internal/quota"
)

// The scheduling inbox takes nothing larger than a scheduling message the
// server would deliver. Its items are not counted toward the storage quota
// and its owner may write there, so an unbounded item would be room outside
// the quota.
func TestInboxItemSizeIsBounded(t *testing.T) {
	backend := &caldav.MockSchedulingBackend{}
	inbox := caldav.NewInbox(backend, "principals/user1")
	ctx := t.Context()

	if _, err := inbox.CreateFile(ctx, "fits.ics", bytes.NewReader(make([]byte, quota.DefaultMaxObjectBytes))); err != nil {
		t.Errorf("an inbox item of exactly the message limit: %v", err)
	}
	_, err := inbox.CreateFile(ctx, "over.ics", bytes.NewReader(make([]byte, quota.DefaultMaxObjectBytes+1)))
	var de *dav.Error
	if !errors.As(err, &de) || de.Status != http.StatusForbidden {
		t.Errorf("an inbox item over the message limit = %v, want a 403", err)
	}
	if _, stored := backend.Scheduling["principals/user1"]["over.ics"]; stored {
		t.Error("the oversized inbox item was stored")
	}
}

// Without a database behind it (in-memory backends, the corpus runner) the
// CalDAV plugin applies the default object size and serves no quota
// properties: there is no usage to report.
func TestPluginWithoutQuotaServesNoQuotaProps(t *testing.T) {
	principals := &acl.MemoryBackend{Principals: []acl.Principal{{URI: "principals/user1"}}}
	backend := &caldav.MockBackend{Calendars: []caldav.CalendarInfo{{
		ID: caldav.CalendarID{Calendar: "1"}, URI: "calendar", PrincipalURI: "principals/user1",
	}}}
	root := mock.NewCollection("root")
	root.Attach(acl.NewPrincipalCollection(principals, "principals"))
	root.Attach(caldav.NewCalendarRoot(principals, backend, "calendars"))
	srv := dav.NewServer("/", root)
	srv.AddPlugin(auth.NewLoggedInPlugin("principals/user1"))
	srv.AddPlugin(&acl.Plugin{})
	srv.AddPlugin(&caldav.Plugin{})

	for _, path := range []string{"/calendars/user1/", "/calendars/user1/calendar/"} {
		req := httptest.NewRequest("PROPFIND", path, strings.NewReader(
			`<?xml version="1.0"?><d:propfind xmlns:d="DAV:"><d:prop><d:quota-used-bytes/><d:quota-available-bytes/></d:prop></d:propfind>`))
		req.Header.Set("Depth", "0")
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		if w.Code != 207 || strings.Contains(w.Body.String(), "200 OK") {
			t.Errorf("PROPFIND %s = %d, want both quota properties unresolved:\n%s", path, w.Code, w.Body.String())
		}
	}
}
