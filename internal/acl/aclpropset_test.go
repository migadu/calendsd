package acl_test

import (
	"strings"
	"testing"

	"github.com/migadu/calendsd/internal/acl"
	"github.com/migadu/calendsd/internal/auth"
	"github.com/migadu/calendsd/internal/dav"
	"github.com/migadu/calendsd/internal/dav/mock"
)

// acl-principal-prop-set lists the principals of a node's ACL, but not the
// administrators to a user who is not one: their ACEs are on every node, so
// any user learned who the administrators are (review-2026-12 D7).
func TestACLPrincipalPropSetHidesAdmins(t *testing.T) {
	backend := &acl.MemoryBackend{Principals: []acl.Principal{
		withEmail("principals/user1", "user1@example.org"),
		withEmail("principals/admin", "admin@example.org"),
	}}
	body := `<?xml version="1.0"?><d:acl-principal-prop-set xmlns:d="DAV:"><d:prop><d:displayname/></d:prop></d:acl-principal-prop-set>`
	for login, wantAdmin := range map[string]bool{"principals/user1": false, "principals/admin": true} {
		w := do(t, proxyServer(t, backend, login), "REPORT", "/principals/user1/", body)
		if w.Code != 207 {
			t.Fatalf("REPORT as %s = %d: %s", login, w.Code, w.Body.String())
		}
		if got := strings.Contains(w.Body.String(), "/principals/admin"); got != wantAdmin {
			t.Errorf("as %s: the report names principals/admin = %v, want %v:\n%s", login, got, wantAdmin, w.Body.String())
		}
	}
}

// sharedColl is a collection with an ACL of its own.
type sharedColl struct {
	*mock.Collection
	aces []acl.ACE
}

func (c *sharedColl) ACL() []acl.ACE { return c.aces }

// An administrator the node's own ACL names (here the owner of a shared
// collection) is listed to the others it is shared with; only the implicit
// administrator ACEs are left out (review of review-2026-12 D7).
func TestACLPrincipalPropSetListsAnAdminOwner(t *testing.T) {
	backend := &acl.MemoryBackend{Principals: []acl.Principal{
		withEmail("principals/user1", "user1@example.org"),
		withEmail("principals/admin", "admin@example.org"),
	}}
	root := mock.NewCollection("root")
	root.Attach(acl.NewPrincipalCollection(backend, "principals"))
	root.Attach(&sharedColl{Collection: mock.NewCollection("shared"), aces: []acl.ACE{
		{Privilege: "{DAV:}all", Principal: "principals/admin", Protected: true},
		{Privilege: "{DAV:}read", Principal: "principals/user1", Protected: true},
	}})
	srv := dav.NewServer("/", root)
	srv.AddPlugin(auth.NewLoggedInPlugin("principals/user1"))
	srv.AddPlugin(&acl.Plugin{AdminPrincipals: []string{"principals/admin"}, PrincipalsReadableByAuthenticated: true})
	body := `<?xml version="1.0"?><d:acl-principal-prop-set xmlns:d="DAV:"><d:prop><d:displayname/></d:prop></d:acl-principal-prop-set>`
	w := do(t, srv, "REPORT", "/shared/", body)
	if w.Code != 207 {
		t.Fatalf("REPORT = %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "/principals/admin") {
		t.Errorf("the owner, an administrator, is missing:\n%s", w.Body.String())
	}
}
