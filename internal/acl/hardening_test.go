package acl_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/migadu/calendsd/internal/acl"
	"github.com/migadu/calendsd/internal/auth"
	"github.com/migadu/calendsd/internal/dav"
	"github.com/migadu/calendsd/internal/dav/mock"
)

// The depth limit bounds how deep an expand-property nests, not how wide it
// fans out: a group and its members point at each other, so every two
// levels multiply the work by the member count. The total is bounded too.
func TestExpandPropertyTotalLimit(t *testing.T) {
	const group = "principals/p0/calendar-proxy-read"
	backend := &acl.MemoryBackend{Groups: map[string][]string{}}
	for i := 0; i < 20; i++ {
		uri := fmt.Sprintf("principals/p%d", i)
		backend.Principals = append(backend.Principals, acl.Principal{URI: uri})
		backend.Groups[group] = append(backend.Groups[group], uri)
	}
	backend.Principals = append(backend.Principals, acl.Principal{URI: group}, acl.Principal{URI: "principals/admin"})
	srv := proxyServer(t, backend, "principals/admin") // reads everything

	// member-set, then each member's membership (the group again), and so
	// on: 20, 20, 400, 400, 8000, 8000 resources at the six levels.
	nested := func(levels int) string {
		var b strings.Builder
		b.WriteString(`<?xml version="1.0"?><d:expand-property xmlns:d="DAV:">`)
		for i := 0; i < levels; i++ {
			name := "group-member-set"
			if i%2 == 1 {
				name = "group-membership"
			}
			b.WriteString(`<d:property name="` + name + `">`)
		}
		b.WriteString(`<d:property name="displayname"/>`)
		for i := 0; i < levels; i++ {
			b.WriteString(`</d:property>`)
		}
		b.WriteString(`</d:expand-property>`)
		return b.String()
	}
	if w := report(t, srv, "/"+group+"/", nested(3)); w.Code != 207 {
		t.Fatalf("a small expansion = %d, want 207:\n%s", w.Code, w.Body.String())
	}
	w := report(t, srv, "/"+group+"/", nested(6))
	if w.Code != 400 || !strings.Contains(w.Body.String(), "expands more than") {
		t.Fatalf("an expansion of thousands of resources = %d, want 400:\n%s", w.Code, w.Body.String())
	}
}

// A directory search returns at most a page of the requester's own domain,
// however broad the search string.
func TestPrincipalSearchIsBounded(t *testing.T) {
	email := xmlName{Space: "http://sabredav.org/ns", Local: "email-address"}
	backend := &acl.MemoryBackend{}
	for i := 0; i < 300; i++ {
		backend.Principals = append(backend.Principals, acl.Principal{
			URI:   fmt.Sprintf("principals/u%03d", i),
			Props: map[xmlName]any{email: fmt.Sprintf("u%03d@big.example", i)},
		})
	}
	backend.Principals = append(backend.Principals, acl.Principal{
		URI: "principals/other", Props: map[xmlName]any{email: "other@elsewhere.example"},
	})
	root := mock.NewCollection("root")
	root.Attach(acl.NewPrincipalCollection(backend, "principals"))
	srv := dav.NewServer("/", root)
	srv.AddPlugin(auth.NewLoggedInPlugin("principals/u000"))
	srv.AddPlugin(&acl.Plugin{AdminPrincipals: []string{"principals/admin"}})

	w := report(t, srv, "/principals/", `<?xml version="1.0"?>
<d:principal-property-search xmlns:d="DAV:" xmlns:s="http://sabredav.org/ns">
  <d:property-search><d:prop><s:email-address/></d:prop><d:match></d:match></d:property-search>
  <d:prop><d:displayname/></d:prop>
</d:principal-property-search>`)
	if w.Code != 207 {
		t.Fatalf("search = %d:\n%s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	// 200 principals and the 507 that says there were more.
	if n := strings.Count(body, "<d:response>"); n != 201 || !strings.Contains(body, "507") {
		t.Errorf("an empty search string returned %d responses (507 present: %v), want 200 principals and a 507",
			n, strings.Contains(body, "507"))
	}
	if strings.Contains(body, "/principals/other") {
		t.Error("the search returned a principal of another domain")
	}
}

// A proxy group's member list is bounded.
func TestProxyMemberListIsBounded(t *testing.T) {
	backend := &acl.MemoryBackend{
		Principals: []acl.Principal{{URI: "principals/user1"}, {URI: "principals/user1/calendar-proxy-read"}},
		Groups:     map[string][]string{},
	}
	srv := proxyServer(t, backend, "principals/user1")
	var hrefs strings.Builder
	for i := 0; i < 201; i++ {
		fmt.Fprintf(&hrefs, "<d:href>/principals/m%d/</d:href>", i)
	}
	rec := do(t, srv, "PROPPATCH", "/principals/user1/calendar-proxy-read/",
		`<?xml version="1.0"?><d:propertyupdate xmlns:d="DAV:"><d:set><d:prop>`+
			`<d:group-member-set>`+hrefs.String()+`</d:group-member-set>`+
			`</d:prop></d:set></d:propertyupdate>`)
	if !strings.Contains(rec.Body.String(), "403") || len(backend.Groups) != 0 {
		t.Errorf("201 members accepted: %d\n%s", rec.Code, rec.Body.String())
	}
}
