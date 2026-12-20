package storage_test

import (
	"encoding/xml"
	"slices"
	"testing"

	"github.com/migadu/calendsd/internal/acl"
	"github.com/migadu/calendsd/internal/dav"
	"github.com/migadu/calendsd/internal/storage"
	"github.com/migadu/calendsd/internal/storage/storagetest"
)

// The scoped principal search returns only the requester's email domain and
// the requester itself, never the proxy sub-principals, and no more than
// its limit, whatever the search string.
func TestSearchPrincipalsScoped(t *testing.T) {
	db := storagetest.NewDB(t, "calserver_b_principals_search")
	mustExec(t, db, domainCorpus)
	principals := &storage.Principals{DB: db}
	email := xml.Name{Space: "urn:calendsd", Local: "email-address"}
	name := xml.Name{Space: "DAV:", Local: "displayname"}
	search := func(scope dav.ChildScope, match map[xml.Name]string, test string, limit int) []string {
		t.Helper()
		var terms []acl.SearchTerm
		for n, m := range match {
			terms = append(terms, acl.SearchTerm{Name: n, Match: m})
		}
		got, err := principals.SearchPrincipalsScoped(t.Context(), "principals", terms, test, scope, limit)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	user1 := dav.ChildScope{Principal: "principals/user1", Domain: "a.example"}

	// An empty search string matches everyone; the scope keeps a.example.
	got := search(user1, map[xml.Name]string{email: ""}, "allof", 100)
	want := []string{"principals/twoat", "principals/upper", "principals/user1", "principals/user2"}
	if !slices.Equal(got, want) {
		t.Errorf("empty search for a.example = %v, want %v", got, want)
	}
	if got := search(user1, map[xml.Name]string{email: ""}, "allof", 2); len(got) != 2 {
		t.Errorf("limit 2 returned %v", got)
	}
	if got := search(user1, map[xml.Name]string{name: "u3"}, "allof", 100); len(got) != 0 {
		t.Errorf("a match in another domain was returned: %v", got)
	}
	if got := search(user1, map[xml.Name]string{name: "U2", email: "nomatch"}, "anyof", 100); !slices.Equal(got, []string{"principals/user2"}) {
		t.Errorf("anyof search = %v, want [principals/user2]", got)
	}
	// A requester without an email domain finds only itself.
	noemail := dav.ChildScope{Principal: "principals/noemail"}
	if got := search(noemail, map[xml.Name]string{name: ""}, "allof", 100); !slices.Equal(got, []string{"principals/noemail"}) {
		t.Errorf("search without a domain = %v, want only the requester", got)
	}
	// An unknown property matches nothing, as in the unscoped search.
	if got := search(user1, map[xml.Name]string{{Space: "x", Local: "y"}: "a"}, "allof", 100); got != nil {
		t.Errorf("unknown property matched %v", got)
	}
}
