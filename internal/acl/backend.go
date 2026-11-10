// Package acl implements principals and access control: principal nodes, the
// principal backend abstraction, and the ACL plugin.
package acl

import (
	"context"
	"encoding/xml"
	"strings"

	"github.com/migadu/calendsd/internal/dav"
	davxml "github.com/migadu/calendsd/internal/dav/xml"
	"github.com/migadu/calendsd/internal/pathutil"
)

// Principal is one principal's identity and properties.
type Principal struct {
	// URI is the principal path, e.g. "principals/admin".
	URI string
	// Props carries principal properties ({DAV:}displayname, the sabredav
	// email-address extension, ...).
	Props map[xml.Name]any
}

// Backend provides principal storage.
type Backend interface {
	// PrincipalsByPrefix lists principals directly under a prefix such as
	// "principals".
	PrincipalsByPrefix(ctx context.Context, prefix string) ([]Principal, error)
	// PrincipalByPath returns the principal at path, or nil.
	PrincipalByPath(ctx context.Context, path string) (*Principal, error)
	// GroupMemberSet lists members of a group principal.
	GroupMemberSet(ctx context.Context, principal string) ([]string, error)
	// GroupMembership lists groups a principal belongs to.
	GroupMembership(ctx context.Context, principal string) ([]string, error)
	// SetGroupMemberSet replaces the members of a group principal. Used to
	// configure calendar-proxy delegation via PROPPATCH group-member-set.
	SetGroupMemberSet(ctx context.Context, principal string, members []string) error
	// SearchPrincipals returns principal paths under prefix whose
	// properties match every (test=allof) or any (test=anyof) of the
	// searched name→substring pairs.
	SearchPrincipals(ctx context.Context, prefix string, search map[xml.Name]string, test string) ([]string, error)
}

// ScopedSearcher is implemented by backends that can run SearchPrincipals
// for one requester in one query (storage.Principals): the matches in the
// scope's email domain plus the requester itself, at most limit of them in
// URI order. Without it the plugin searches every principal and filters the
// result, one lookup per match.
type ScopedSearcher interface {
	SearchPrincipalsScoped(ctx context.Context, prefix string, search map[xml.Name]string, test string, scope dav.ChildScope, limit int) ([]string, error)
}

// MemoryBackend is an in-memory principal backend, used by tests and the
// corpus runner.
// DomainLister is implemented by backends that can list the principals of an
// email domain in one indexed query (storage.Principals); ScopedPrincipals
// filters the full listing in Go otherwise.
type DomainLister interface {
	// PrincipalsByPrefixInDomain is PrincipalsByPrefix narrowed to the
	// principals whose email-address domain is domain, by EmailDomain's rule.
	PrincipalsByPrefixInDomain(ctx context.Context, prefix, domain string) ([]Principal, error)
}

// PageRequest selects one page of a principal listing ordered by URI: the
// first Limit principals after After (exclusive) or, with Before set
// instead, the last Limit before it. Search keeps the principals whose name
// (the URI's last segment) or email starts with it, case-insensitively.
type PageRequest struct {
	Search string
	After  string
	Before string
	Limit  int
}

// Pager is implemented by backends that can list principals a page at a
// time with keyset pagination (storage.Principals). The admin panel and
// calctl page their listings through PagePrincipals instead of loading every
// principal (docs/slow-queries.md, item 5).
type Pager interface {
	PrincipalsPage(ctx context.Context, prefix string, page PageRequest) ([]Principal, error)
}

// EmailDomain returns the lowercased domain of an email address: what follows
// the last "@", or "" when there is no "@" or nothing follows it. It is the
// one definition of "domain" for the same-domain rules; storage's SQL
// (split_part(email, '@', -1)) restates it.
func EmailDomain(email string) string {
	if at := strings.LastIndex(email, "@"); at >= 0 && at < len(email)-1 {
		return strings.ToLower(email[at+1:])
	}
	return ""
}

// principalEmail returns a principal's {sabredav}email-address, or "".
func principalEmail(p Principal) string {
	email, _ := p.Props[xml.Name{Space: davxml.NSSabreDAV, Local: "email-address"}].(string)
	return email
}

type MemoryBackend struct {
	Principals []Principal
	// Groups maps group principal path to member paths.
	Groups map[string][]string
}

func (m *MemoryBackend) PrincipalsByPrefix(ctx context.Context, prefix string) ([]Principal, error) {
	var out []Principal
	for _, p := range m.Principals {
		if parent, _ := pathutil.Split(p.URI); parent == prefix {
			out = append(out, p)
		}
	}
	return out, nil
}

func (m *MemoryBackend) PrincipalByPath(ctx context.Context, path string) (*Principal, error) {
	for _, p := range m.Principals {
		if p.URI == path {
			return &p, nil
		}
	}
	return nil, nil
}

func (m *MemoryBackend) GroupMemberSet(ctx context.Context, principal string) ([]string, error) {
	return m.Groups[principal], nil
}

func (m *MemoryBackend) SetGroupMemberSet(ctx context.Context, principal string, members []string) error {
	if m.Groups == nil {
		m.Groups = map[string][]string{}
	}
	m.Groups[principal] = members
	return nil
}

func (m *MemoryBackend) GroupMembership(ctx context.Context, principal string) ([]string, error) {
	var out []string
	for group, members := range m.Groups {
		for _, member := range members {
			if member == principal {
				out = append(out, group)
			}
		}
	}
	return out, nil
}

func (m *MemoryBackend) SearchPrincipals(ctx context.Context, prefix string, search map[xml.Name]string, test string) ([]string, error) {
	if len(search) == 0 {
		return nil, nil
	}
	var out []string
	for _, p := range m.Principals {
		if parent, _ := pathutil.Split(p.URI); parent != prefix {
			continue
		}
		matches, misses := 0, 0
		for name, needle := range search {
			v, _ := p.Props[name].(string)
			if strings.Contains(strings.ToLower(v), strings.ToLower(needle)) {
				matches++
			} else {
				misses++
			}
		}
		if (test == "anyof" && matches > 0) || (test != "anyof" && misses == 0) {
			out = append(out, p.URI)
		}
	}
	return out, nil
}

var _ dav.Node = (*PrincipalNode)(nil)
