package acl_test

// FuzzCurrentUserPrivileges holds CurrentUserPrivileges to a model written
// out independently here: the RFC 3744 privilege tree, and which ACE
// principals match whom. The fuzzer picks the ACL, who is asking, whether
// they own the node, whether they are an admin, and whether the node is a
// collection. `go test` replays the seeds; fuzz with
//
//	go test ./internal/acl/ -run '^$' -fuzz FuzzCurrentUserPrivileges -fuzztime 5m

import (
	"context"
	"slices"
	"sort"
	"testing"

	"github.com/migadu/calendsd/internal/acl"
	"github.com/migadu/calendsd/internal/dav"
	"github.com/migadu/calendsd/internal/dav/mock"
)

const (
	fuzzMe    = "principals/me"
	fuzzOther = "principals/other"
	fuzzAdmin = "principals/admin"
)

var fuzzPrivileges = []string{
	"{DAV:}all", "{DAV:}read", "{DAV:}write",
	"{DAV:}read-acl", "{DAV:}read-current-user-privilege-set",
	"{DAV:}write-properties", "{DAV:}write-content", "{DAV:}unlock",
	"{DAV:}bind", "{DAV:}unbind", "{DAV:}write-acl",
	"{DAV:}not-a-privilege",
}

var fuzzACEPrincipals = []string{
	"{DAV:}owner", "{DAV:}all", "{DAV:}authenticated", "{DAV:}unauthenticated",
	acl.SameDomain, acl.FreeBusyAudience, fuzzMe, fuzzOther, fuzzAdmin,
}

// aclFile and aclColl are a resource and a collection with a chosen ACL and
// owner.
type aclFile struct {
	*mock.File
	acl   []acl.ACE
	owner string
}

func (n *aclFile) ACL() []acl.ACE { return n.acl }
func (n *aclFile) Owner() string  { return n.owner }

type aclColl struct {
	*mock.Collection
	acl   []acl.ACE
	owner string
}

func (n *aclColl) ACL() []acl.ACE { return n.acl }
func (n *aclColl) Owner() string  { return n.owner }

// modelTree is RFC 3744's aggregation, as this server extends it: bind and
// unbind only on collections, write-acl only on nodes with their own ACL.
func modelTree(collection, ownACL bool) map[string][]string {
	write := []string{"{DAV:}write-properties", "{DAV:}write-content", "{DAV:}unlock"}
	if collection {
		write = append(write, "{DAV:}bind", "{DAV:}unbind")
	}
	if ownACL {
		write = append(write, "{DAV:}write-acl")
	}
	return map[string][]string{
		"{DAV:}all":   {"{DAV:}read", "{DAV:}write"},
		"{DAV:}read":  {"{DAV:}read-acl", "{DAV:}read-current-user-privilege-set"},
		"{DAV:}write": write,
	}
}

// modelMatches says whether an ACE principal applies to the requester. With
// no email domains in this tree, the same-domain and free-busy audiences
// come down to being the owner.
func modelMatches(acePrincipal, me, owner string) bool {
	authenticated := me != ""
	switch acePrincipal {
	case "{DAV:}all":
		return true
	case "{DAV:}authenticated":
		return authenticated
	case "{DAV:}unauthenticated":
		return !authenticated
	case "{DAV:}owner", acl.SameDomain, acl.FreeBusyAudience:
		return authenticated && owner != "" && owner == me
	}
	return authenticated && acePrincipal == me
}

// modelPrivileges is the set the model grants: every matching ACE's
// privilege and everything it aggregates. A node without its own ACL (nil
// aces) is readable by every authenticated user and writable by nobody.
func modelPrivileges(aces []acl.ACE, me, owner string, admin, collection bool) []string {
	ownACL := aces != nil
	if !ownACL {
		aces = []acl.ACE{{Privilege: "{DAV:}read", Principal: "{DAV:}authenticated"}}
	}
	if admin && me != "" {
		aces = append(slices.Clone(aces), acl.ACE{Privilege: "{DAV:}all", Principal: me})
	}
	tree := modelTree(collection, ownACL)
	held := map[string]bool{}
	var grant func(string)
	grant = func(p string) {
		if held[p] {
			return
		}
		held[p] = true
		for _, sub := range tree[p] {
			grant(sub)
		}
	}
	for _, ace := range aces {
		if modelMatches(ace.Principal, me, owner) {
			grant(ace.Privilege)
		}
	}
	out := make([]string, 0, len(held))
	for p := range held {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

func FuzzCurrentUserPrivileges(f *testing.F) {
	// flags: bit 0 authenticated, 1 owner is me, 2 admin, 3 collection,
	// 4 a node without an ACL of its own (raw is then ignored).
	// aces: (privilege, principal) index pairs.
	f.Add(uint8(0b0011), []byte{0, 0})          // owner gets all
	f.Add(uint8(0b0001), []byte{0, 0})          // non-owner gets nothing
	f.Add(uint8(0b0000), []byte{1, 3})          // unauthenticated read
	f.Add(uint8(0b0001), []byte{1, 3})          // ...which an authenticated user lacks
	f.Add(uint8(0b1011), []byte{2, 6, 8, 0})    // write on a collection includes bind
	f.Add(uint8(0b0011), []byte{8, 0})          // bind granted on a file directly
	f.Add(uint8(0b0101), []byte{})              // admin, empty ACL
	f.Add(uint8(0b0001), []byte{1, 4, 11, 6})   // a group ACE, an unknown privilege
	f.Add(uint8(0b0011), []byte{3, 4, 1, 5})    // the extension pseudo-principals
	f.Add(uint8(0b0001), []byte{0, 7, 1, 1, 2}) // odd trailing byte
	f.Add(uint8(0b11011), []byte{})             // fixed collection: read only, even for its "owner"
	f.Add(uint8(0b10000), []byte{})             // ...and nothing without a login
	f.Add(uint8(0b11101), []byte{})             // ...but all for an admin, without write-acl
	f.Fuzz(func(t *testing.T, flags uint8, raw []byte) {
		authenticated := flags&1 != 0
		mine := flags&2 != 0
		admin := flags&4 != 0
		collection := flags&8 != 0
		fixed := flags&16 != 0

		aces := []acl.ACE{} // non-nil: the node has an ACL, maybe empty
		if fixed {
			aces = nil
		}
		for i := 0; !fixed && i+1 < len(raw) && len(aces) < 32; i += 2 {
			aces = append(aces, acl.ACE{
				Privilege: fuzzPrivileges[int(raw[i])%len(fuzzPrivileges)],
				Principal: fuzzACEPrincipals[int(raw[i+1])%len(fuzzACEPrincipals)],
			})
		}
		me := ""
		if authenticated {
			me = fuzzMe
			if admin {
				me = fuzzAdmin
			}
		}
		owner := fuzzOther
		if mine {
			owner = me
		}

		var node dav.Node
		switch {
		case fixed && collection:
			node = mock.NewCollection("c")
		case fixed:
			node = mock.NewFile("x.ics", "x")
		case collection:
			node = &aclColl{Collection: mock.NewCollection("c"), acl: aces, owner: owner}
		default:
			node = &aclFile{File: mock.NewFile("x.ics", "x"), acl: aces, owner: owner}
		}
		if fixed {
			owner = "" // the fixed nodes have no owner
		}
		plugin := &acl.Plugin{AdminPrincipals: []string{fuzzAdmin}}
		srv := dav.NewServer("/", mock.NewCollection("root"))
		srv.AddPlugin(plugin)

		ctx := context.Background()
		if me != "" {
			ctx = dav.ContextWithPrincipal(ctx, me)
		}
		got, err := plugin.CurrentUserPrivileges(ctx, node)
		if err != nil {
			t.Fatalf("CurrentUserPrivileges: %v", err)
		}
		sorted := slices.Sorted(slices.Values(got))
		unique := slices.Compact(slices.Clone(sorted))
		if len(unique) != len(sorted) {
			t.Errorf("duplicates in %v", got)
		}
		want := modelPrivileges(aces, me, owner, admin, collection)
		if !slices.Equal(unique, want) {
			t.Fatalf("me=%q owner=%q admin=%v collection=%v fixed=%v ACL %v:\n got %v\nwant %v",
				me, owner, admin, collection, fixed, aces, unique, want)
		}
	})
}
