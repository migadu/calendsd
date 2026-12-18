package dav

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// newTempFilterServer returns a server whose only extra plugin is the temp
// filter, backed by a per-test scratch directory.
func newTempFilterServer(t *testing.T) *Server {
	t.Helper()
	s := NewServer("/", testRoot())
	s.AddPlugin(&TempFileFilterPlugin{DataDir: t.TempDir()})
	return s
}

func do(t *testing.T, s *Server, method, uri, body string, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(method, uri, nil)
	} else {
		r = httptest.NewRequest(method, uri, strings.NewReader(body))
	}
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, r)
	return rec
}

func TestTempFileFilterRoundTrip(t *testing.T) {
	s := newTempFilterServer(t)
	const uri = "/calendars/admin/._resourcefork"

	// PUT creates the file: 201 + marker header, never touching the backend
	// (whose parent collection does not even resolve).
	rec := do(t, s, "PUT", uri, "junk", nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("PUT (new) status = %d, want 201", rec.Code)
	}
	if rec.Header().Get("X-Calendsd-Temp") != "true" {
		t.Errorf("PUT missing X-Calendsd-Temp: true header")
	}

	// GET reads it straight back.
	rec = do(t, s, "GET", uri, "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET status = %d, want 200", rec.Code)
	}
	if got := rec.Body.String(); got != "junk" {
		t.Errorf("GET body = %q, want %q", got, "junk")
	}
	if rec.Header().Get("X-Calendsd-Temp") != "true" {
		t.Errorf("GET missing X-Calendsd-Temp header")
	}

	// PROPFIND reports the lazy fixed property set as a 207.
	rec = do(t, s, "PROPFIND", uri, "", nil)
	if rec.Code != http.StatusMultiStatus {
		t.Fatalf("PROPFIND status = %d, want 207", rec.Code)
	}
	for _, want := range []string{"tempFile", "getcontentlength", "getlastmodified"} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Errorf("PROPFIND body missing %q:\n%s", want, rec.Body.String())
		}
	}

	// PUT over an existing temp file is a 200 (sabre's status choice).
	rec = do(t, s, "PUT", uri, "junk2", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT (replace) status = %d, want 200", rec.Code)
	}

	// DELETE removes it: 204.
	rec = do(t, s, "DELETE", uri, "", nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE status = %d, want 204", rec.Code)
	}

	// After deletion the name falls through to normal handling, which 404s the
	// nonexistent node instead of the filter serving a stale copy.
	rec = do(t, s, "GET", uri, "", nil)
	if rec.Code == http.StatusOK {
		t.Errorf("GET after DELETE served a temp file; want fall-through 404, got 200")
	}
	if rec.Header().Get("X-Calendsd-Temp") == "true" {
		t.Errorf("GET after DELETE still marked X-Calendsd-Temp")
	}
}

func TestTempFileFilterIfNoneMatch(t *testing.T) {
	s := newTempFilterServer(t)
	const uri = "/x/.DS_Store"

	if rec := do(t, s, "PUT", uri, "a", nil); rec.Code != http.StatusCreated {
		t.Fatalf("initial PUT status = %d, want 201", rec.Code)
	}
	// If-None-Match on an existing temp file must fail the precondition (412),
	// like sabre's httpPut.
	rec := do(t, s, "PUT", uri, "b", map[string]string{"If-None-Match": "*"})
	if rec.Code != http.StatusPreconditionFailed {
		t.Fatalf("PUT If-None-Match status = %d, want 412", rec.Code)
	}
}

func TestTempFileFilterIgnoresNormalNames(t *testing.T) {
	s := newTempFilterServer(t)
	// A regular calendar-object name is not a temp file, so the filter leaves
	// it entirely alone (no marker header, handled by the core/backend path).
	rec := do(t, s, "PUT", "/calendars/admin/event.ics", "BEGIN:VCALENDAR", nil)
	if rec.Header().Get("X-Calendsd-Temp") == "true" {
		t.Errorf("normal filename was intercepted by the temp filter")
	}
}

func TestTempFileMatch(t *testing.T) {
	p := &TempFileFilterPlugin{DataDir: t.TempDir()}
	p.Init(NewServer("/", testRoot()))
	temp := []string{
		"a/b/._fork", ".DS_Store", "dir/.DS_Store", "desktop.ini",
		"Thumbs.db", ".event.ics.swp", ".dat123", "~lock.doc#",
	}
	normal := []string{"event.ics", "contact.vcf", "calendars/admin/", "foo.swp", "DS_Store"}
	for _, path := range temp {
		if _, _, ok := p.tempLocation("principals/a", path); !ok {
			t.Errorf("tempLocation(%q) = not-temp, want temp", path)
		}
	}
	for _, path := range normal {
		if _, _, ok := p.tempLocation("principals/a", path); ok {
			t.Errorf("tempLocation(%q) = temp, want not-temp", path)
		}
	}
}

// denyBind is a stand-in ACL plugin that refuses {DAV:}bind everywhere.
type denyBind struct{}

func (denyBind) PluginName() string { return "deny-bind" }
func (denyBind) Init(*Server)       {}
func (denyBind) CheckPrivileges(context.Context, string, ...string) error {
	return ErrForbidden("no bind")
}

// Without bind on the parent the filter steps aside, so the request gets the
// tree's normal answer instead of a scratch file.
func TestTempFileFilterRequiresBind(t *testing.T) {
	s := newTempFilterServer(t)
	s.AddPlugin(denyBind{})
	rec := do(t, s, "PUT", "/calendars/admin/._fork", "junk", nil)
	if rec.Header().Get("X-Calendsd-Temp") == "true" || rec.Code < 400 {
		t.Errorf("PUT without bind = %d (temp=%q), want the tree's error", rec.Code, rec.Header().Get("X-Calendsd-Temp"))
	}
}

// Two principals writing the same junk path get separate files.
func TestTempFilesArePerPrincipal(t *testing.T) {
	p := &TempFileFilterPlugin{DataDir: t.TempDir()}
	p.Init(NewServer("/", testRoot()))
	a, _, _ := p.tempLocation("principals/a", "calendars/a/._x")
	b, _, _ := p.tempLocation("principals/b", "calendars/a/._x")
	if a == b {
		t.Errorf("principals a and b share temp file %s", a)
	}
}

func TestTempFileFilterLimits(t *testing.T) {
	s := newTempFilterServer(t)
	big := strings.Repeat("x", maxTempFileSize+1)
	if rec := do(t, s, "PUT", "/calendars/admin/._big", big, nil); rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized PUT = %d, want 413", rec.Code)
	}
	var p *TempFileFilterPlugin
	for _, plugin := range s.Plugins() {
		if tp, ok := plugin.(*TempFileFilterPlugin); ok {
			p = tp
		}
	}
	p.usage = &tempUsage{bytes: maxTempDirBytes} // as if full; a recount finds the dir empty
	if rec := do(t, s, "PUT", "/calendars/admin/._a", "x", nil); rec.Code != http.StatusCreated {
		t.Fatalf("PUT after a stale-full count = %d, want 201 (recount)", rec.Code)
	}
	if err := p.reserve("o", maxTempDirBytes, 1); err == nil {
		t.Error("reserve past the byte cap succeeded")
	}
	if err := p.reserve("o", 0, maxTempFileCount); err == nil {
		t.Error("reserve past the file cap succeeded")
	}
}

// One principal cannot use up the scratch area for everyone else.
func TestTempFileFilterPerPrincipalLimits(t *testing.T) {
	s := newTempFilterServer(t)
	var p *TempFileFilterPlugin
	for _, plugin := range s.Plugins() {
		if tp, ok := plugin.(*TempFileFilterPlugin); ok {
			p = tp
		}
	}
	// The test server has no auth plugin, so every request is principal "".
	full := strings.Repeat("x", maxTempFileSize)
	for i := 0; i < maxTempOwnerBytes/maxTempFileSize; i++ {
		if rec := do(t, s, "PUT", "/calendars/admin/._"+string(rune('a'+i)), full, nil); rec.Code != http.StatusCreated {
			t.Fatalf("PUT %d within the principal's share = %d, want 201", i, rec.Code)
		}
	}
	if rec := do(t, s, "PUT", "/calendars/admin/._z", full, nil); rec.Code != http.StatusInsufficientStorage {
		t.Errorf("PUT past the principal's share = %d, want 507", rec.Code)
	}
	if err := p.reserve(tempOwner("principals/b"), maxTempFileSize, 1); err != nil {
		t.Errorf("another principal refused while the area has room: %v", err)
	}
	// Deleting gives the share back.
	if rec := do(t, s, "DELETE", "/calendars/admin/._a", "", nil); rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE = %d", rec.Code)
	}
	if rec := do(t, s, "PUT", "/calendars/admin/._z", full, nil); rec.Code != http.StatusCreated {
		t.Errorf("PUT after freeing space = %d, want 201", rec.Code)
	}
	// The owner tag in the file name is what a recount from disk goes by.
	loc, owner, _ := p.tempLocation("principals/a", "calendars/a/._x")
	if got := ownerOfTempFile(loc[strings.LastIndex(loc, "/")+1:]); got != owner || owner != tempOwner("principals/a") {
		t.Errorf("owner tag in %s = %q, tempLocation says %q", loc, got, owner)
	}
}

// A file written before names carried the owner tag is still served, and
// can still be deleted.
func TestTempFileFilterFindsLegacyNames(t *testing.T) {
	s := newTempFilterServer(t)
	var p *TempFileFilterPlugin
	for _, plugin := range s.Plugins() {
		if tp, ok := plugin.(*TempFileFilterPlugin); ok {
			p = tp
		}
	}
	loc, owner, _ := p.tempLocation("", "calendars/admin/._old")
	legacy := strings.Replace(loc, "calserver_"+owner+"_", "calserver_", 1)
	if err := os.WriteFile(legacy, []byte("old junk"), 0o600); err != nil {
		t.Fatal(err)
	}
	if rec := do(t, s, "GET", "/calendars/admin/._old", "", nil); rec.Code != 200 || rec.Body.String() != "old junk" {
		t.Fatalf("GET of a legacy temp file = %d %q", rec.Code, rec.Body.String())
	}
	if rec := do(t, s, "DELETE", "/calendars/admin/._old", "", nil); rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE of a legacy temp file = %d", rec.Code)
	}
	if _, err := os.Stat(legacy); !os.IsNotExist(err) {
		t.Errorf("legacy temp file still on disk: %v", err)
	}
}
