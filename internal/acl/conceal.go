package acl

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/xml"
	"slices"
	"strings"

	"github.com/migadu/calendsd/internal/dav"
	davxml "github.com/migadu/calendsd/internal/dav/xml"
	"github.com/migadu/calendsd/internal/pathutil"
)

var _ dav.Concealer = (*Plugin)(nil)

// Concealed implements dav.Concealer. Unrelated customers share the server
// and everything on it is scoped by email domain; a resource of another
// domain that the requester has nothing to do with must not even be seen to
// exist. Asked for by path it is answered exactly as a path that does not
// exist: with the error its parent gives for a missing child, and, for
// anything beneath a concealed home, the error the missing home would give.
//
// Within a domain nothing changes: a colleague's resources are refused with
// 403 as before, since who exists in one's own domain is in every listing.
// Neither does it for a requester or an owner without an email domain,
// whose domain cannot be compared. Someone who has to do with the resource
// is not affected either, whatever the domain: they hold a privilege on it
// (a sharee, somebody on a free-busy allow list) or are the owner's
// delegate.
//
// A failure to work any of this out is returned as it is: answering as if
// nothing were concealed would turn a flaky lookup into the very signal
// this exists to remove.
//
// What stays visible is timing: concealing costs the lookups that find the
// resource, where a missing one stops at the first segment.
func (p *Plugin) Concealed(ctx context.Context, path string) error {
	current := dav.Principal(ctx)
	if current == "" || slices.Contains(p.AdminPrincipals, current) {
		return nil
	}
	// Empty segments are skipped, as the tree skips them.
	var segs []string
	for _, seg := range strings.Split(path, "/") {
		if seg != "" {
			segs = append(segs, seg)
		}
	}
	if len(segs) < 2 {
		return nil // the root and the collections directly under it
	}
	// The requester's own home and principal: nearly every request, and
	// never concealed, so it is answered without a lookup.
	if _, own := pathutil.Split(current); segs[1] == own {
		return nil
	}
	memo := p.concealMemo(ctx)
	key := strings.Join(segs, "/")
	if v, known := memo[key]; known {
		return v.err
	}
	// The objects of a collection the requester was let into are not
	// looked at one by one: they are open to whoever the collection is.
	if v, known := memo[strings.Join(segs[:len(segs)-1], "/")]; known && v.open {
		return nil
	}
	err, open := p.conceal(ctx, current, segs)
	memo[key] = concealVerdict{err: err, open: open}
	return err
}

// concealVerdict is what Concealed found for one path of a request: the
// error to answer with, and whether the path is an existing resource the
// requester is let into.
type concealVerdict struct {
	err  error
	open bool
}

type concealMemoKey struct{}

// concealMemo is the request's cache of verdicts. A request asks about the
// same path several times (the method gate, the privilege check, the
// property lookup), and a report asks about every object of a collection.
func (p *Plugin) concealMemo(ctx context.Context) map[string]concealVerdict {
	if v, ok := dav.RequestValue(ctx, concealMemoKey{}); ok {
		return v.(map[string]concealVerdict)
	}
	memo := map[string]concealVerdict{}
	dav.SetRequestValue(ctx, concealMemoKey{}, memo)
	return memo
}

func (p *Plugin) conceal(ctx context.Context, current string, segs []string) (answer error, open bool) {
	myDomain, err := p.emailDomainOf(ctx, current)
	if err != nil {
		return err, false
	}
	if myDomain == "" {
		return nil, false
	}
	principals, err := p.CurrentUserPrincipals(ctx)
	if err != nil {
		return err, false
	}
	node, err := p.server.Tree.NodeForPath(ctx, "")
	if err != nil {
		return err, false
	}
	domains := map[string]string{} // owner principal → email domain
	hidden := func(n dav.Node) (bool, error) {
		owned, ok := n.(interface{ Owner() string })
		if !ok {
			return false, nil
		}
		owner := owned.Owner()
		if owner == "" || owner == current {
			return false, nil
		}
		domain, known := domains[owner]
		if !known {
			var err error
			if domain, err = p.emailDomainOf(ctx, owner); err != nil {
				return false, err
			}
			domains[owner] = domain
		}
		if domain == "" || domain == myDomain {
			return false, nil
		}
		// The owner's delegate has to do with everything of the owner's,
		// including the principal resources, whose ACLs name only the owner.
		for _, group := range principals {
			if strings.HasPrefix(group, owner+"/") {
				return false, nil
			}
		}
		held, err := p.CurrentUserPrivileges(ctx, n)
		if err != nil {
			return false, err
		}
		for _, privilege := range held {
			// Anybody may deliver a scheduling message to an inbox; that
			// says nothing about the two having to do with each other.
			if !strings.HasPrefix(privilege, "{"+davxml.NSCalDAV+"}schedule-deliver") {
				return false, nil
			}
		}
		return true, nil
	}
	// absent is what the first concealed node on the way answers when it
	// does not exist; nil while nothing on the way is concealed.
	var absent error
	last := false // whether the node reached is itself hidden
	for _, seg := range segs {
		coll, isColl := node.(dav.Collection)
		if !isColl {
			return absent, false // the path runs on past a file: it does not exist
		}
		child, err := coll.Child(ctx, seg)
		if err != nil {
			if dav.IsNotFound(err) {
				// It really does not exist. Beneath something concealed
				// the answer must still be the concealed one's, or the
				// difference tells the two apart.
				return absent, false
			}
			return err, false
		}
		if last, err = hidden(child); err != nil {
			return err, false
		}
		if absent == nil && last {
			absent = missingChildError(ctx, coll, seg)
		}
		node = child
	}
	// The resource exists. It is concealed only if it is itself hidden: a
	// privilege on it (a shared calendar, a free-busy grant) reaches through
	// a home the requester otherwise sees nothing of.
	if last {
		return absent, false
	}
	return nil, true
}

// missingChildError is the error coll gives for a child that does not
// exist, worded for name. It is obtained by asking coll for a child that
// cannot exist and putting name where the probe's name is, so a concealed
// child is answered in the collection's own words, whatever they are.
func missingChildError(ctx context.Context, coll dav.Collection, name string) error {
	fallback := dav.ErrNotFound("File not found: %s", name)
	token := make([]byte, 12)
	if _, err := rand.Read(token); err != nil {
		return fallback
	}
	probe := name + "." + hex.EncodeToString(token)
	_, err := coll.Child(ctx, probe)
	if !dav.IsNotFound(err) {
		return fallback
	}
	missing := *dav.AsError(err)
	missing.Message = strings.ReplaceAll(missing.Message, probe, name)
	return &missing
}

// emailDomainOf is PrincipalEmailDomain on the plugin's server.
func (p *Plugin) emailDomainOf(ctx context.Context, principalPath string) (string, error) {
	return PrincipalEmailDomain(ctx, p.server, principalPath)
}

// PrincipalEmailDomain is the email domain (EmailDomain) of the principal at
// principalPath: "" when it does not exist or has no address, an error when
// that could not be read. It is the one lookup behind every rule that
// scopes by domain (listings, search, delegation, sharing, scheduling,
// concealment), so they cannot come to disagree about whose domain is what.
func PrincipalEmailDomain(ctx context.Context, s *dav.Server, principalPath string) (string, error) {
	email, err := PrincipalEmail(ctx, s, principalPath)
	return EmailDomain(email), err
}

// PrincipalEmail is the {sabredav}email-address of a principal path: its
// primary address. "" (and no error) when the principal does not exist or
// has none.
func PrincipalEmail(ctx context.Context, s *dav.Server, principalPath string) (string, error) {
	node, err := s.Tree.NodeForPath(ctx, principalPath)
	if err != nil {
		if dav.IsNotFound(err) {
			return "", nil
		}
		return "", err
	}
	pn, ok := node.(dav.PropNode)
	if !ok {
		return "", nil
	}
	emailName := xml.Name{Space: davxml.NSSabreDAV, Local: "email-address"}
	props, err := pn.Props(ctx, []xml.Name{emailName})
	if err != nil {
		return "", err
	}
	email, _ := props[emailName].(string)
	return email, nil
}
