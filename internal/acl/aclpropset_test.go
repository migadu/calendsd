package acl_test

import (
	"strings"
	"testing"

	"github.com/migadu/calendsd/internal/acl"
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
