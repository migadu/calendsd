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

// A delegate must share the owner's email domain. An account of another
// domain and one that does not exist are refused alike, so the answer says
// nothing about which accounts exist; a delegation that predates the rule
// may stay when the list is edited.
func TestDelegatesAreScopedToTheOwnersDomain(t *testing.T) {
	const group = "principals/user1/calendar-proxy-read"
	backend := &acl.MemoryBackend{
		Principals: []acl.Principal{
			withEmail("principals/user1", "user1@example.org"),
			withEmail("principals/user2", "user2@example.org"),
			withEmail("principals/outsider", "outsider@elsewhere.example"),
			withEmail("principals/legacy", "legacy@elsewhere.example"),
			{URI: "principals/noemail"},
			{URI: group},
			{URI: "principals/admin"},
		},
		Groups: map[string][]string{group: {"principals/legacy"}},
	}
	set := func(loginAs string, members ...string) string {
		t.Helper()
		var hrefs strings.Builder
		for _, m := range members {
			hrefs.WriteString("<d:href>/" + m + "/</d:href>")
		}
		return do(t, proxyServer(t, backend, loginAs), "PROPPATCH", "/"+group+"/",
			`<?xml version="1.0"?><d:propertyupdate xmlns:d="DAV:"><d:set><d:prop>`+
				`<d:group-member-set>`+hrefs.String()+`</d:group-member-set>`+
				`</d:prop></d:set></d:propertyupdate>`).Body.String()
	}
	for _, refused := range []string{"principals/outsider", "principals/nobody", "principals/noemail"} {
		if body := set("principals/user1", "principals/user2", refused); !strings.Contains(body, "403") {
			t.Errorf("delegate %s accepted:\n%s", refused, body)
		}
	}
	if got := backend.Groups[group]; len(got) != 1 || got[0] != "principals/legacy" {
		t.Fatalf("a refused PROPPATCH changed the members to %v", got)
	}
	// Same domain is fine, and the earlier cross-domain member may stay.
	if body := set("principals/user1", "principals/user2", "principals/legacy"); strings.Contains(body, "403") {
		t.Fatalf("same-domain delegate plus an existing member refused:\n%s", body)
	}
	// Once removed, it cannot be added back.
	if body := set("principals/user1", "principals/user2"); strings.Contains(body, "403") {
		t.Fatalf("removing the legacy member refused:\n%s", body)
	}
	if body := set("principals/user1", "principals/user2", "principals/legacy"); !strings.Contains(body, "403") {
		t.Errorf("a removed cross-domain delegate was added back:\n%s", body)
	}
	// An admin is not restricted.
	if body := set("principals/admin", "principals/outsider"); strings.Contains(body, "403") {
		t.Errorf("admin refused:\n%s", body)
	}
}

// A principal of another email domain looks absent to a stranger, but not
// to the owner's delegate, who has to do with it whatever the domain.
func TestConcealedPrincipalIsVisibleToItsDelegate(t *testing.T) {
	const group = "principals/user1/calendar-proxy-read"
	backend := &acl.MemoryBackend{
		Principals: []acl.Principal{
			withEmail("principals/user1", "user1@example.org"),
			withEmail("principals/delegate", "delegate@elsewhere.example"),
			withEmail("principals/stranger", "stranger@elsewhere.example"),
			{URI: group},
		},
		Groups: map[string][]string{group: {"principals/delegate"}},
	}
	const body = `<?xml version="1.0"?><d:propfind xmlns:d="DAV:"><d:prop><d:displayname/></d:prop></d:propfind>`
	for _, path := range []string{"/principals/user1/", "/" + group + "/"} {
		if rec := do(t, proxyServer(t, backend, "principals/stranger"), "PROPFIND", path, body); rec.Code != 404 {
			t.Errorf("stranger PROPFIND %s = %d, want 404", path, rec.Code)
		}
		if rec := do(t, proxyServer(t, backend, "principals/delegate"), "PROPFIND", path, body); rec.Code != 207 {
			t.Errorf("delegate PROPFIND %s = %d, want 207: %s", path, rec.Code, rec.Body.String())
		}
	}
	// The stranger gets the same words for it as for a principal that is
	// not there.
	hidden := do(t, proxyServer(t, backend, "principals/stranger"), "PROPFIND", "/principals/user1/", body).Body.String()
	missing := do(t, proxyServer(t, backend, "principals/stranger"), "PROPFIND", "/principals/nobody/", body).Body.String()
	if strings.ReplaceAll(hidden, "user1", "X") != strings.ReplaceAll(missing, "nobody", "X") {
		t.Errorf("a concealed principal and a missing one are answered differently:\n%s\n---\n%s", hidden, missing)
	}
}
