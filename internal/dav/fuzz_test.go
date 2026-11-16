package dav

// Fuzz targets for what a client controls directly: request paths and hrefs,
// the conditional headers, and whole requests against an in-memory tree.
// `go test` replays the seeds; fuzz one with e.g.
//
//	go test ./internal/dav/ -run '^$' -fuzz FuzzResolveHref -fuzztime 5m

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"
)

// FuzzResolveHref checks the path every request and Destination header goes
// through: an accepted href resolves to a canonical path (no empty, "." or
// ".." segment, nothing Postgres refuses, no line break), and Href is its
// inverse.
func FuzzResolveHref(f *testing.F) {
	for _, seed := range []string{
		"/dav/calendars/alice/home/event.ics",
		"/dav/calendars/alice/home/",
		"/dav",
		"/dav/",
		"/dav/a//b/./c/../d",
		"/dav/%2Fsrc.txt",
		"/dav/a%2e%2e/b",
		"/dav/%2e%2e/etc",
		"/dav/caf%C3%A9",
		"/dav/bad%ff",
		"/dav/nul%00",
		"/dav/line%0abreak",
		"/dav/50%25",
		"/dav/a%",
		"http://example.com/dav/x%20y",
		"https://example.com:8443/dav/x?y#z",
		"/other/x",
		"/dav/../other",
		"relative/path",
	} {
		f.Add(seed)
	}
	s := NewServer("/dav/", newMemColl("root"))
	f.Fuzz(func(t *testing.T, href string) {
		p, err := s.ResolveHref(href)
		if err != nil {
			return
		}
		checkCanonicalPath(t, href, p)
		back, err := s.ResolveHref(s.Href(p))
		if err != nil {
			t.Fatalf("ResolveHref(%q) = %q, but its Href %q is refused: %v", href, p, s.Href(p), err)
		}
		if back != p {
			t.Fatalf("ResolveHref(%q) = %q, but Href round-trips it to %q", href, p, back)
		}
	})
}

// checkCanonicalPath asserts what callers of Path and ResolveHref rely on.
func checkCanonicalPath(t *testing.T, href, p string) {
	t.Helper()
	if p == "" {
		return // the base itself
	}
	if strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/") {
		t.Fatalf("ResolveHref(%q) = %q: leading or trailing slash", href, p)
	}
	for seg := range strings.SplitSeq(p, "/") {
		switch {
		case seg == "" || seg == "." || seg == "..":
			t.Fatalf("ResolveHref(%q) = %q: segment %q", href, p, seg)
		case !utf8.ValidString(seg):
			t.Fatalf("ResolveHref(%q) = %q: invalid UTF-8", href, p)
		case strings.ContainsAny(seg, "\x00\r\n"):
			t.Fatalf("ResolveHref(%q) = %q: NUL or line break", href, p)
		}
	}
}

// FuzzConditionalHeaders checks the pieces of If-Match and Depth handling
// that are pure functions of the header.
func FuzzConditionalHeaders(f *testing.F) {
	for _, seed := range [][2]string{
		{`"abc"`, `"abc"`},
		{`W/"abc"`, `"abc"`},
		{`w/"abc"`, `W/"abc"`},
		{`\"abc\"`, `"abc"`},
		{` "abc" `, `"abc"`},
		{`"a", "b"`, `"b"`},
		{`*`, `"x"`},
		{"", `"x"`},
	} {
		f.Add(seed[0], seed[1], "1")
	}
	f.Add("x", "y", "infinity")
	f.Add("x", "y", "-1")
	f.Add("x", "y", "99999999999999999999")
	f.Fuzz(func(t *testing.T, client, node, depth string) {
		// An entity-tag matches itself, the comparison is symmetric, and a
		// weak prefix on either side does not change the answer.
		if node != "" && !etagMatches(node, node) {
			t.Errorf("etag %q does not match itself", node)
		}
		if client != "" && node != "" && etagMatches(client, node) != etagMatches(node, client) {
			t.Errorf("etagMatches(%q, %q) is not symmetric", client, node)
		}
		strong := strings.TrimSpace(client)
		if len(strong) >= 2 && strings.EqualFold(strong[:2], "W/") {
			strong = "" // already weak; a second prefix is not a tag
		}
		if node != "" && strong != "" && etagMatches(strong, node) != etagMatches("W/"+strong, node) {
			t.Errorf("a W/ prefix on %q changes whether it matches %q", client, node)
		}
		// A one-item list is that item.
		if !strings.Contains(client, ",") && anyETagMatches(client, node) != etagMatches(client, node) {
			t.Errorf("anyETagMatches(%q, %q) differs from etagMatches", client, node)
		}

		// Depth is the default, infinity, or the non-negative number written.
		const def = 7
		switch d := parseDepth(depth, def); {
		case d == def, d == DepthInfinity && strings.EqualFold(depth, "infinity"):
		case d < 0:
			t.Errorf("parseDepth(%q) = %d", depth, d)
		default:
			if n, err := strconv.Atoi(depth); err != nil || n != d {
				t.Errorf("parseDepth(%q) = %d, not the number written", depth, d)
			}
		}
	})
}

// fuzzMethods are the methods FuzzServeHTTP picks from; the read-only ones
// must leave the tree as it was.
var fuzzMethods = []struct {
	name     string
	readOnly bool
}{
	{"GET", true}, {"HEAD", true}, {"OPTIONS", true}, {"PROPFIND", true}, {"REPORT", true},
	{"PUT", false}, {"DELETE", false}, {"MKCOL", false}, {"COPY", false}, {"MOVE", false},
	{"PROPPATCH", false}, {"POST", false}, {"LOCK", false}, {"BREW", false},
}

// FuzzServeHTTP sends whole requests at a small in-memory tree: whatever the
// method, path, headers and body, the server answers without a 500, and a
// read-only method leaves the tree untouched.
func FuzzServeHTTP(f *testing.F) {
	propfind := `<?xml version="1.0"?><d:propfind xmlns:d="DAV:"><d:prop><d:getetag/><d:resourcetype/></d:prop></d:propfind>`
	allprop := `<?xml version="1.0"?><d:propfind xmlns:d="DAV:"><d:allprop/></d:propfind>`
	proppatch := `<?xml version="1.0"?><d:propertyupdate xmlns:d="DAV:"><d:set><d:prop><d:displayname>x</d:displayname></d:prop></d:set><d:remove><d:prop><d:getetag/></d:prop></d:remove></d:propertyupdate>`
	syncReport := `<?xml version="1.0"?><d:sync-collection xmlns:d="DAV:"><d:sync-token/><d:sync-level>1</d:sync-level><d:prop><d:getetag/></d:prop></d:sync-collection>`
	for _, seed := range []struct {
		method                   uint8
		path, depth, dest, ifHdr string
		body                     string
	}{
		{0, "/coll/x.txt", "", "", "", ""},
		{3, "/", "infinity", "", "", propfind},
		{3, "/coll", "1", "", "", allprop},
		{3, "/coll", "0", "", "", "<not-xml"},
		{4, "/coll", "0", "", "", syncReport},
		{5, "/coll/new.txt", "", "", "", "hello"},
		{5, "/coll/x.txt", "", "", `(["x"])`, "changed"},
		{5, "/coll/x.txt", "", "", `</coll/x.txt> (Not <urn:x>["x"])`, "changed"},
		{6, "/coll", "", "", "", ""},
		{7, "/coll/sub", "", "", "", ""},
		{8, "/coll/x.txt", "", "/coll/y.txt", "", ""},
		{9, "/coll", "", "/coll/inner", "", ""},
		{9, "/a.txt", "", "http://example.com/coll/%2e%2e/b.txt", "", ""},
		{10, "/a.txt", "", "", "", proppatch},
		{13, "/a.txt", "", "", "", ""},
	} {
		f.Add(seed.method, seed.path, seed.depth, seed.dest, seed.ifHdr, []byte(seed.body))
	}
	f.Fuzz(func(t *testing.T, method uint8, path, depth, dest, ifHdr string, body []byte) {
		m := fuzzMethods[int(method)%len(fuzzMethods)]
		if !strings.HasPrefix(path, "/") || strings.ContainsAny(path, " \t\r\n#?") {
			return // not a request line httptest can build
		}
		if _, err := url.ParseRequestURI("http://example.com" + path); err != nil {
			return // net/http refuses it before any handler runs
		}
		root := newMemColl("root",
			&memFile{name: "a.txt", contents: []byte("a"), etag: `"a"`},
			newMemColl("coll", &memFile{name: "x.txt", contents: []byte("x"), etag: `"x"`}),
		)
		before := snapshot(t, root)
		s := NewServer("/", root)

		req := httptest.NewRequest(m.name, "http://example.com"+path, bytes.NewReader(body))
		for name, value := range map[string]string{"Depth": depth, "Destination": dest, "If": ifHdr} {
			if value != "" && !strings.ContainsAny(value, "\r\n") {
				req.Header.Set(name, value)
			}
		}
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)

		if rec.Code >= 500 && rec.Code != http.StatusNotImplemented {
			t.Fatalf("%s %s (Depth %q, Destination %q, If %q) = %d: %s",
				m.name, path, depth, dest, ifHdr, rec.Code, rec.Body.String())
		}
		if after := snapshot(t, root); m.readOnly && after != before {
			t.Fatalf("%s %s changed the tree:\n%s\nto\n%s", m.name, path, before, after)
		}
	})
}

// snapshot renders a tree as sorted "path=contents" lines.
func snapshot(t *testing.T, root *memColl) string {
	t.Helper()
	var lines []string
	var walk func(prefix string, c *memColl)
	walk = func(prefix string, c *memColl) {
		children, _ := c.Children(context.Background())
		for _, n := range children {
			p := prefix + "/" + n.Name()
			switch v := n.(type) {
			case *memColl:
				lines = append(lines, p+"/")
				walk(p, v)
			case *memFile:
				r, err := v.Get(context.Background())
				if err != nil {
					t.Fatalf("reading %s: %v", p, err)
				}
				data, _ := io.ReadAll(r)
				r.Close()
				lines = append(lines, p+"="+string(data))
			}
		}
	}
	walk("", root)
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}
