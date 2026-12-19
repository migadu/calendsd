package dav

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// Bug: checkPreconditions returns early after a non-matching If-None-Match,
// skipping If-Unmodified-Since (sabre only suppresses If-Modified-Since).
func TestPreconditionIfNoneMatchDoesNotSuppressIfUnmodifiedSince(t *testing.T) {
	mtime := time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC)
	file := &memFile{name: "file.txt", contents: []byte("old"), etag: `"tag1"`, mtime: mtime}
	s := NewServer("/", newMemColl("root", file))

	req := httptest.NewRequest("PUT", "/file.txt", strings.NewReader("new"))
	req.Header.Set("If-None-Match", `"nomatch"`)
	// The resource changed after this date, so the write must fail with 412.
	req.Header.Set("If-Unmodified-Since", mtime.Add(-24*time.Hour).Format(http.TimeFormat))
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)

	if rec.Code != http.StatusPreconditionFailed {
		t.Errorf("status = %d, want 412 (If-Unmodified-Since must be evaluated even when If-None-Match is present)", rec.Code)
	}
	if string(file.contents) != "old" {
		t.Errorf("PUT body written despite failed precondition; contents = %q", file.contents)
	}
}

// A compressing reverse proxy (Caddy `encode`, nginx `gzip`) rewrites the
// strong ETag it forwards on a GET into a weak one; the browser app then replays
// that weak tag as If-Match on its PUT. That conditional write must still match
// the origin's strong ETag — otherwise every save behind such a proxy 412s.
func TestPreconditionWeakIfMatchStillMatches(t *testing.T) {
	file := &memFile{name: "file.txt", contents: []byte("old"), etag: `"tag1"`}
	s := NewServer("/", newMemColl("root", file))

	req := httptest.NewRequest("PUT", "/file.txt", strings.NewReader("new"))
	req.Header.Set("If-Match", `W/"tag1"`) // weakened in transit by a gzip proxy
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)

	if rec.Code == http.StatusPreconditionFailed {
		t.Fatalf("status = 412; a weak If-Match must match the strong ETag (proxy-gzip case)")
	}
	if string(file.contents) != "new" {
		t.Errorf("PUT body not written; contents = %q, want %q", file.contents, "new")
	}
}

// A weak If-Match that names a *different* tag must still fail: the W/ tolerance
// only strips the weak marker, it does not make mismatched tags match.
func TestPreconditionWeakIfMatchWrongTagStillFails(t *testing.T) {
	file := &memFile{name: "file.txt", contents: []byte("old"), etag: `"tag1"`}
	s := NewServer("/", newMemColl("root", file))

	req := httptest.NewRequest("PUT", "/file.txt", strings.NewReader("new"))
	req.Header.Set("If-Match", `W/"other"`)
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)

	if rec.Code != http.StatusPreconditionFailed {
		t.Errorf("status = %d, want 412 for a non-matching weak If-Match", rec.Code)
	}
	if string(file.contents) != "old" {
		t.Errorf("PUT body written despite mismatched If-Match; contents = %q", file.contents)
	}
}

func TestNormalizeETag(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{`"abc"`, `"abc"`},
		{`W/"abc"`, `"abc"`},
		{`w/"abc"`, `"abc"`},
		{` W/"abc" `, `"abc"`},
		{`\"abc\"`, `"abc"`}, // Evolution escaping
	} {
		if got := normalizeETag(tc.in); got != tc.want {
			t.Errorf("normalizeETag(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// Bug: the same early return also skips the If: header, so a failing tagged
// condition (RFC 4918 §10.4) is ignored when If-None-Match is present.
func TestPreconditionIfNoneMatchDoesNotSuppressIfHeader(t *testing.T) {
	file := &memFile{name: "file.txt", contents: []byte("old"), etag: `"tag1"`}
	s := NewServer("/", newMemColl("root", file))

	req := httptest.NewRequest("PUT", "/file.txt", strings.NewReader("new"))
	req.Header.Set("If-None-Match", `"nomatch"`)
	// The If condition requires an ETag the resource doesn't have → 412.
	req.Header.Set("If", `(["wrong"])`)
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)

	if rec.Code != http.StatusPreconditionFailed {
		t.Errorf("status = %d, want 412 (the If header must be evaluated even when If-None-Match is present)", rec.Code)
	}
	if string(file.contents) != "old" {
		t.Errorf("PUT body written despite failed If condition; contents = %q", file.contents)
	}
}

// A matching If-None-Match answers HEAD with 304, like GET (RFC 7232 §3.2),
// not 412.
func TestPreconditionIfNoneMatchHeadNotModified(t *testing.T) {
	file := &memFile{name: "file.txt", contents: []byte("x"), etag: `"tag1"`}
	s := NewServer("/", newMemColl("root", file))

	req := httptest.NewRequest("HEAD", "/file.txt", nil)
	req.Header.Set("If-None-Match", `"tag1"`)
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)

	if rec.Code != http.StatusNotModified {
		t.Errorf("status = %d, want 304", rec.Code)
	}
}

// If-Modified-Since only applies to GET and HEAD (RFC 7232 §3.3): a PUT
// carrying it is not answered with 304.
func TestPreconditionIfModifiedSinceIgnoredForPut(t *testing.T) {
	mtime := time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC)
	file := &memFile{name: "file.txt", contents: []byte("old"), etag: `"tag1"`, mtime: mtime}
	s := NewServer("/", newMemColl("root", file))

	req := httptest.NewRequest("PUT", "/file.txt", strings.NewReader("new"))
	req.Header.Set("If-Modified-Since", mtime.Add(time.Hour).Format(http.TimeFormat))
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)

	if rec.Code == http.StatusNotModified || string(file.contents) != "new" {
		t.Errorf("status = %d, contents = %q; want the PUT applied", rec.Code, file.contents)
	}
}

// The date conditions do not apply to a target that does not exist yet: a
// PUT creating it succeeds instead of failing with 404.
func TestPreconditionDatesIgnoredForNewTarget(t *testing.T) {
	s := NewServer("/", newMemColl("root"))

	req := httptest.NewRequest("PUT", "/new.txt", strings.NewReader("new"))
	req.Header.Set("If-Unmodified-Since", time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC).Format(http.TimeFormat))
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Errorf("status = %d, want 201", rec.Code)
	}
}

// If-Match overrides If-Unmodified-Since (RFC 7232 §3.4): a matching ETag
// lets the write through even when the date condition alone would fail.
func TestPreconditionIfMatchOverridesIfUnmodifiedSince(t *testing.T) {
	mtime := time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC)
	file := &memFile{name: "file.txt", contents: []byte("old"), etag: `"tag1"`, mtime: mtime}
	s := NewServer("/", newMemColl("root", file))

	req := httptest.NewRequest("PUT", "/file.txt", strings.NewReader("new"))
	req.Header.Set("If-Match", `"tag1"`)
	req.Header.Set("If-Unmodified-Since", mtime.Add(-time.Hour).Format(http.TimeFormat))
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)

	if rec.Code == http.StatusPreconditionFailed || string(file.contents) != "new" {
		t.Errorf("status = %d, contents = %q; want the PUT applied", rec.Code, file.contents)
	}
}

// sabreIfHeaderRe is sabre/dav's If-header pattern, which ifHeaderRe
// replaced: the reference for what a valid header parses to.
var sabreIfHeaderRe = regexp.MustCompile(`(?i)(?:<(?P<uri>.*?)>\s)?\((?P<not>Not\s)?(?:<(?P<token>[^>]*)>)?(?:\s?)(?:\[(?P<etag>[^\]]*)\])?\)`)

// The If header parses as sabre/dav parsed it, in time linear in its
// length. sabre's pattern took O(n²): 20 KB of "<()" cost 2 s, and a 1 MiB
// header (the server's header limit) over an hour (review-2026-12 D1).
func TestIfHeaderRegexIsLinearAndMatchesSabre(t *testing.T) {
	for _, h := range []string{
		`(<urn:uuid:181d4fae-7d8c-11d0-a765-00a0c91e6bf2> ["I am an ETag"])`,
		`</resource1> (<urn:uuid:a> [W/"A weak ETag"]) (["strong ETag"])`,
		`<http://www.example.com/specs/> (<urn:uuid:181d4fae>) </x> (Not <DAV:no-lock> ["e"])`,
		`(<opaquelocktoken:a>) (NOT <DAV:no-lock>)`,
		`(["http://sabre.io/ns/sync/5"])`,
		`<a>b> (x)`,
		`junk (<t>) <u> ([e]) trailing`,
	} {
		if got, want := ifHeaderRe.FindAllStringSubmatch(h, -1), sabreIfHeaderRe.FindAllStringSubmatch(h, -1); !slices.EqualFunc(got, want, slices.Equal) {
			t.Errorf("If: %s\n got %q\nwant %q", h, got, want)
		}
	}

	for _, unit := range []string{"<()", "(<", "<", "</calendars/u/c/e.ics>(<x>)", "<a> ("} {
		h := strings.Repeat(unit, (1<<20)/len(unit))
		start := time.Now()
		ifHeaderRe.FindAllStringSubmatch(h, -1)
		// Linear: about 0.25 s for 1 MiB. Quadratic would be over an hour.
		if d := time.Since(start); d > 10*time.Second {
			t.Errorf("1 MiB of %q took %v", unit, d)
		}
	}
}

// An If header over the size or list limit is a 400, before any list is
// evaluated.
func TestIfHeaderLimits(t *testing.T) {
	file := &memFile{name: "file.txt", contents: []byte("old"), etag: `"tag1"`}
	s := NewServer("/", newMemColl("root", file))
	put := func(ifHeader string) int {
		req := httptest.NewRequest("PUT", "/file.txt", strings.NewReader("new"))
		req.Header.Set("If", ifHeader)
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		return rec.Code
	}
	if code := put(strings.Repeat(`(["tag1"]) `, maxIfLists)); code >= 400 {
		t.Errorf("%d lists = %d, want success", maxIfLists, code)
	}
	if code := put(strings.Repeat(`(["tag1"]) `, maxIfLists+1)); code != http.StatusBadRequest {
		t.Errorf("%d lists = %d, want 400", maxIfLists+1, code)
	}
	if code := put(`(["tag1"]) ` + strings.Repeat(" ", maxIfHeaderBytes)); code != http.StatusBadRequest {
		t.Errorf("header over %d bytes = %d, want 400", maxIfHeaderBytes, code)
	}
	if string(file.contents) != "new" {
		t.Errorf("contents = %q; the in-limit PUT should have written", file.contents)
	}
}
