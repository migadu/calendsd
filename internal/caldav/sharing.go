package caldav

import (
	"bytes"
	"context"
	"encoding/xml"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/migadu/calendsd/internal/acl"
	"github.com/migadu/calendsd/internal/dav"
	davxml "github.com/migadu/calendsd/internal/dav/xml"
)

// Share access levels and invite statuses (the access levels are also the
// calendarinstances.access column values).
const (
	AccessNotShared   = 0
	AccessSharedOwner = 1
	AccessRead        = 2
	AccessReadWrite   = 3
	AccessNoAccess    = 4 // removal marker in share requests

	InviteNoResponse = 1
	InviteAccepted   = 2
	InviteDeclined   = 3
	InviteInvalid    = 4
)

// Sharee is one entry of a calendar's invite list.
type Sharee struct {
	Href         string
	Principal    string
	CommonName   string
	Comment      string
	Access       int
	InviteStatus int
	// Invitation marks a share across email domains
	// (docs/cross-domain-sharing.md). On a request entry it means: match the
	// roster by this address only, and store a new entry as an invitation
	// awaiting an answer, with no principal unless Principal is set. Principal
	// is then the recipient the invitation may reach, already checked against
	// the recipient domain's policy; the backend may still store the entry
	// unbound (see UpdateInvites). On a roster entry it means the row was
	// made as such an invitation.
	Invitation bool
}

// SharingSupport marks backends that implement calendar sharing.
type SharingSupport interface {
	// UpdateInvites applies a {cs}share request and reports the committed
	// result: at most one ShareChange per sharee instance the request leaves
	// in place (removals report nothing). It returns changes only after the
	// write committed. An entry with no Principal only ever matches a sharee
	// already stored under its address: it never adds one, unless it is an
	// Invitation. An Invitation entry is matched by its address only; a new
	// one is stored pending, bound to its Principal only when the recipient
	// may get it (no refusal of this calendar, no other entry of theirs on
	// it, under MaxInvitationsPerRecipient), and a set never changes the
	// status or unbinds an entry made as an invitation. A request that adds
	// an invitation past MaxOutstandingInvitations is refused whole with
	// TooManyInvitations. A request that
	// would leave more than MaxSharees sharees is refused whole with
	// TooManySharees. Removing a sharee also removes the invite notification
	// (NotificationID) from their inbox, where the backend keeps one.
	UpdateInvites(ctx context.Context, id CalendarID, sharees []Sharee) ([]ShareChange, error)
	Invites(ctx context.Context, id CalendarID) ([]Sharee, error)
}

// ShareChange is one sharee instance UpdateInvites created or updated.
type ShareChange struct {
	Href        string // the address the request used for this sharee
	Principal   string // resolved local principal; "" for an unresolved (invalid) invite
	InstanceID  int64  // the sharee's calendarinstances.id; orders re-shares
	InstanceURI string // the sharee's calendar segment in their own home
	Access      int    // committed access level (AccessRead or AccessReadWrite)
	Comment     string // the request's {cs}summary for this sharee
	// Created is true for a new instance row, and for an unresolved invite
	// that this request turned into a usable local share. An access change or
	// an unchanged re-send is false.
	Created bool
	// Pending is true when the share awaits the sharee's answer: they
	// refused this calendar before, or it is an invitation across domains, so
	// it is an invitation in their inbox and not yet a calendar in their home.
	Pending bool
	// Invitation is true for an entry stored as a cross-domain invitation.
	Invitation bool
}

// InvitationPolicy says whether a recipient domain admits invitations from
// users of another domain (domain_scheduling_policy.share_from). Both domains
// are lower-cased.
type InvitationPolicy interface {
	AdmitsInvitation(ctx context.Context, recipientDomain, senderDomain string) (bool, error)
}

// Limits on cross-domain invitations (docs/cross-domain-sharing.md, 3.5).
const (
	// MaxOutstandingInvitations caps the unanswered cross-domain invitations
	// one owner has across all their calendars, bound or not. A request that
	// would add one more is refused.
	MaxOutstandingInvitations = 100
	// MaxInvitationsPerRecipient caps the unanswered invitations from one
	// owner that reach one recipient. A further one is stored unbound, not
	// refused: a refusal would say that the address is an account.
	MaxInvitationsPerRecipient = 3
	// InvitationLifetime is how long an invitation waits for an answer before
	// the expiry sweep deletes it.
	InvitationLifetime = 30 * 24 * time.Hour
)

// TooManyInvitations is the refusal UpdateInvites returns when a request
// would leave the owner with more than MaxOutstandingInvitations.
func TooManyInvitations() error {
	return dav.ErrForbidden("You have %d invitations to people in other domains that are not answered yet; "+
		"remove some, or wait until they are answered or expire", MaxOutstandingInvitations)
}

// PublishSupport marks backends supporting calendar publishing.
type PublishSupport interface {
	SetPublishStatus(ctx context.Context, id CalendarID, value bool) error
}

// ReplySupport marks backends handling share invite replies.
type ReplySupport interface {
	// ShareReply records the replying principal's accept/decline of the share
	// identified by href (the invite's hosturl) and returns the accepted
	// calendar's path relative to the request (the replying principal's
	// calendar home) — a bare segment, no leading slash, which the caller
	// resolves against the base-carrying request URL — or "" on decline.
	ShareReply(ctx context.Context, principalURI, href string, status int, calendarURI, inReplyTo, summary string) (string, error)
}

// MockSharingBackend is an in-memory sharing backend (with notification
// support so the sharee round-trip can be exercised).
type MockSharingBackend struct {
	MockBackend
	MemoryNotificationsBackend
	Shares map[CalendarID][]Sharee
}

func (m *MockSharingBackend) UpdateInvites(ctx context.Context, id CalendarID, sharees []Sharee) ([]ShareChange, error) {
	if m.Shares == nil {
		m.Shares = map[CalendarID][]Sharee{}
	}
	var changes []ShareChange
	added := false
	before := slices.Clone(m.Shares[id]) // restored if the request is refused
	for _, sharee := range finalSharees(sharees, "") {
		existing := -1
		for i, cur := range m.Shares[id] {
			if sameSharee(cur, sharee) {
				existing = i
			}
		}
		if sharee.Invitation && sharee.Access != AccessNoAccess {
			// As storage does: matched by address; an entry keeps its
			// principal and status, an unbound one is bound when it can be.
			if existing >= 0 {
				cur := &m.Shares[id][existing]
				created := cur.Principal == "" && sharee.Principal != "" && m.mayBind(id, sharee.Principal)
				if created {
					cur.Principal = sharee.Principal
				}
				cur.Access, cur.Comment = sharee.Access, sharee.Comment
				if sharee.CommonName != "" {
					cur.CommonName = sharee.CommonName
				}
				changes = append(changes, m.change(id, *cur, created))
				continue
			}
			if sharee.Principal != "" && !m.mayBind(id, sharee.Principal) {
				sharee.Principal = ""
			}
			sharee.InviteStatus = InviteNoResponse
			m.Shares[id] = append(m.Shares[id], sharee)
			changes = append(changes, m.change(id, sharee, true))
			added = true
			continue
		}
		sharee.InviteStatus = InviteNoResponse
		switch {
		case sharee.Access == AccessNoAccess && existing >= 0:
			// The share is gone, so its invitation is too.
			if gone := m.Shares[id][existing].Principal; gone != "" {
				m.DeleteNotification(ctx, gone, NotificationID(id.Calendar, gone))
			}
			m.Shares[id] = append(m.Shares[id][:existing], m.Shares[id][existing+1:]...)
		case sharee.Access == AccessNoAccess:
		case existing >= 0:
			created := m.Shares[id][existing].Principal == "" && sharee.Principal != ""
			m.Shares[id][existing] = sharee
			changes = append(changes, m.change(id, sharee, created))
		case sharee.Principal == "":
			// An address that names no principal is never stored anew.
		default:
			m.Shares[id] = append(m.Shares[id], sharee)
			changes = append(changes, m.change(id, sharee, true))
			added = true
		}
	}
	if added && len(m.Shares[id]) > MaxSharees {
		m.Shares[id] = before
		return nil, TooManySharees()
	}
	return changes, nil
}

// mayBind reports whether the mock may bind an invitation to principal: it
// has no other entry on the calendar (the mock records no refusals or
// per-recipient counts).
func (m *MockSharingBackend) mayBind(id CalendarID, principal string) bool {
	for _, cur := range m.Shares[id] {
		if cur.Principal == principal {
			return false
		}
	}
	return true
}

// change reports a mock share with a stable per-(calendar, sharee) identity;
// the mock has no instance rows, so the id is the sharee's position + 1.
func (m *MockSharingBackend) change(id CalendarID, s Sharee, created bool) ShareChange {
	var n int64
	for i, cur := range m.Shares[id] {
		if sameSharee(cur, s) {
			n = int64(i + 1)
		}
	}
	return ShareChange{
		Href: s.Href, Principal: s.Principal, InstanceID: n,
		InstanceURI: "shared-" + id.Calendar + "-" + strings.TrimPrefix(s.Principal, "principals/"),
		Access:      s.Access, Comment: s.Comment, Created: created,
		Pending: s.Invitation, Invitation: s.Invitation,
	}
}

func (m *MockSharingBackend) Invites(ctx context.Context, id CalendarID) ([]Sharee, error) {
	return m.Shares[id], nil
}

func (m *MockSharingBackend) SetPublishStatus(ctx context.Context, id CalendarID, value bool) error {
	return nil
}

// ShareReply returns a fixed calendar path when accepting.
func (m *MockSharingBackend) ShareReply(ctx context.Context, principalURI, href string, status int, calendarURI, inReplyTo, summary string) (string, error) {
	if status == InviteAccepted {
		return "calendars/blabla/calendar", nil
	}
	return "", nil
}

// SharingPlugin handles the calendarserver sharing POSTs.
type SharingPlugin struct {
	// Notifier, when non-nil, is told about every sharee a {cs}share request
	// newly granted a usable local share, so it can email them.
	Notifier ShareNotifier
	// Invitations decides which recipient domains admit invitations from
	// which other domains. Nil admits none: a cross-domain address is still
	// stored as a pending invitation, but it reaches nobody.
	Invitations InvitationPolicy
	// Now stamps invite notifications; nil uses time.Now (tests pin it).
	Now func() time.Time

	server *dav.Server
}

func (p *SharingPlugin) PluginName() string { return "sharing" }

func (p *SharingPlugin) Init(s *dav.Server) { p.server = s }

func (p *SharingPlugin) Features() []string {
	return []string{"calendarserver-sharing"}
}

func (p *SharingPlugin) Methods(ctx context.Context, path string) []string { return []string{"POST"} }

func (p *SharingPlugin) HandleMethod(w http.ResponseWriter, r *http.Request) (bool, error) {
	if r.Method != "POST" {
		return false, nil
	}
	contentType := r.Header.Get("Content-Type")
	if !strings.Contains(contentType, "application/xml") && !strings.Contains(contentType, "text/xml") {
		return false, nil
	}
	path, err := p.server.Path(r)
	if err != nil {
		return false, nil
	}
	node, err := p.server.Tree.NodeForPath(r.Context(), path)
	if err != nil {
		return false, nil
	}
	// Only calendars and calendar homes take sharing POSTs; leave every other
	// body unread for the plugins after this one.
	switch node.(type) {
	case *Calendar, *CalendarHome:
	default:
		return false, nil
	}
	body, err := io.ReadAll(r.Body)
	r.Body.Close()
	if err != nil {
		return true, err
	}
	// A body that is not a sharing document belongs to a later plugin, which
	// reads r.Body itself: hand it back intact.
	r.Body = io.NopCloser(bytes.NewReader(body))
	root, err := rootName(body)
	if err != nil {
		return true, dav.ErrBadRequest("%s", err)
	}

	cs := func(local string) xml.Name {
		return xml.Name{Space: davxml.NSCalendarServer, Local: local}
	}
	switch root {
	case cs("share"):
		return true, p.shareRequest(w, r, path, node, body)
	case cs("invite-reply"):
		home, isHome := node.(*CalendarHome)
		if !isHome {
			return false, nil
		}
		return true, p.inviteReply(w, r, path, home, body)
	case cs("publish-calendar"):
		return p.publish(w, r, path, node, true)
	case cs("unpublish-calendar"):
		return p.publish(w, r, path, node, false)
	}
	return false, nil
}

// shareRequest applies a {cs}share document to a shareable calendar.
func (p *SharingPlugin) shareRequest(w http.ResponseWriter, r *http.Request, calPath string, node dav.Node, body []byte) error {
	calNode, isCal := node.(*Calendar)
	if !isCal {
		return dav.ErrForbidden("Sharing is not allowed on this node")
	}
	// Sharing requires the {DAV:}share privilege — granted only on the
	// owner's own view, so a sharee's POST yields NeedPrivileges (403).
	if err := p.checkPrivilege(r, calPath, "{DAV:}share"); err != nil {
		return err
	}
	sharing, supported := calNode.backend.(SharingSupport)
	if !supported {
		return dav.ErrForbidden("Sharing is not allowed on this node")
	}

	sharees, err := parseShareBody(body)
	if err != nil {
		return dav.ErrBadRequest("%s", err)
	}
	// A request setting more entries than a calendar may have sharees cannot
	// be meant; each costs lookups under the calendar's sharing lock.
	// Removals are not counted, so a calendar that has more sharees than
	// the cap from before it existed can still be cleared in one request;
	// the request body's size bounds those.
	setting := 0
	for _, s := range sharees {
		if s.Access != AccessNoAccess {
			setting++
		}
	}
	if setting > MaxSharees {
		return dav.ErrForbidden("A share request may name at most %d sharees; this one names %d", MaxSharees, setting)
	}
	roster, err := sharing.Invites(r.Context(), calNode.Info.ID)
	if err != nil {
		return err
	}
	sharees = p.admitSharees(r.Context(), calNode.Owner(), roster, sharees)
	changes, err := sharing.UpdateInvites(r.Context(), calNode.Info.ID, sharees)
	if err != nil {
		return err
	}
	// Drop an invite-notification into the inbox of each local sharee the
	// committed result keeps, so their client's notification feed surfaces
	// the share. The request's raw entries are not used: a set overridden by
	// a later remove, or a duplicate spelling, did not share anything. The
	// share has committed, so a failed notification is logged rather than
	// failing the request.
	if notif, ok := calNode.backend.(NotificationsBackend); ok {
		// The card names the sharer by their primary address and carries the
		// calendar's name: a recipient in another domain cannot look either
		// up before accepting.
		ownerAddress, _ := acl.PrincipalEmail(r.Context(), p.server, calNode.Owner())
		calName := calendarDisplayName(calNode)
		for _, c := range changes {
			if c.Principal == "" || c.Principal == calNode.Owner() {
				continue
			}
			// A sharee who refused the calendar is invited once per share:
			// the owner changing that share afterwards must not put the
			// invitation back in an inbox it was dismissed from.
			if c.Pending && !c.Created {
				continue
			}
			// One notification per (calendar, sharee), however the request
			// spelled their address, and the sharer's text capped: the
			// {cs}summary is otherwise bounded only by the request body limit.
			err := notif.AddNotification(r.Context(), c.Principal, InviteNotification{
				ID:            NotificationID(calNode.Info.ID.Calendar, c.Principal),
				DTStamp:       p.now(),
				HostURL:       calPath,
				Organizer:     calNode.Owner(),
				OrganizerName: ownerAddress,
				CalendarName:  calName,
				Access:        c.Access,
				InviteStatus:  InviteNoResponse,
				Summary:       capComment(c.Comment),
			})
			if err != nil {
				slog.Warn("share invite notification not stored",
					"calendar", calPath, "principal", c.Principal, "err", err)
			}
		}
	}
	// Email each newly usable local sharee (best effort, never fails the
	// share). The notifier applies the owner/resource exclusions and the
	// recipient domain's policy.
	if p.Notifier != nil {
		for _, c := range changes {
			if !c.Created || c.Principal == "" || c.Principal == calNode.Owner() {
				continue
			}
			// No same-domain mail for an invitation that awaits an answer:
			// that notice says the calendar is in the sharee's list, which it
			// is not, and someone who refused it should not be mailed about
			// it again. The invitation is in their inbox. A cross-domain
			// invitation gets its own, fixed notice pointing there.
			if c.Pending && !c.Invitation {
				continue
			}
			p.Notifier.NotifyShare(r, ShareNotice{
				CalendarID:     calNode.Info.ID.Calendar,
				CalendarPath:   calPath,
				OwnerPrincipal: calNode.Owner(),
				Principal:      c.Principal,
				InstanceID:     c.InstanceID,
				InstanceURI:    c.InstanceURI,
				Comment:        c.Comment,
				Invitation:     c.Invitation,
			})
		}
	}
	w.WriteHeader(http.StatusOK)
	return nil
}

// admitSharees resolves each entry of a share request to a local principal
// and drops the ones that may not become sharees.
//
// Inside the owner's email domain a new sharee has to be a principal of that
// domain, the scope listings, the directory search, free-busy and delegation
// already have. An address of the owner's domain that names nobody is
// dropped, and nothing the owner can read afterwards says whether it was an
// account; inside a domain the directory search answers that anyway.
//
// An address of another domain is a cross-domain invitation
// (docs/cross-domain-sharing.md). Every one is let through, marked
// Invitation, whether or not it is an account, the recipient's domain admits
// the owner's, or the domain is hosted here at all, so the roster looks the
// same for all of them. Only one that resolves, to someone other than the
// owner, in a domain whose policy admits the owner's, keeps its Principal;
// storage still decides whether it may be bound. Shares are never planted
// across domains: an invitation waits for the recipient to accept it.
//
// A same-domain sharee the calendar already has may stay: its entry is let
// through so its access can be changed, and a share made before the domain
// rule does not block editing the roster. That includes a stored entry for
// an address that never resolved. Removals are always let through. Admins are
// not restricted to the owner's domain, and their shares are not invitations.
func (p *SharingPlugin) admitSharees(ctx context.Context, owner string, roster, sharees []Sharee) []Sharee {
	admin := p.requesterIsAdmin(ctx)
	ownerDomain := principalEmailDomain(ctx, p.server, owner)
	onRoster := func(match func(Sharee) bool) bool {
		for _, cur := range roster {
			if (cur.Access == AccessRead || cur.Access == AccessReadWrite) && !cur.Invitation && match(cur) {
				return true
			}
		}
		return false
	}
	out := make([]Sharee, 0, len(sharees))
	for _, s := range sharees {
		if domain := mailtoDomain(s.Href); !admin && ownerDomain != "" && domain != "" && domain != ownerDomain {
			// Matched by address only, also for a removal: a removal by
			// principal would take away a row stored under another address
			// and so tell the owner whose address this is.
			s.Invitation = true
			s.Principal = ""
			if s.Access != AccessNoAccess {
				s.Principal = p.invitee(ctx, s.Href, owner, ownerDomain)
			}
			out = append(out, s)
			continue
		}
		s.Principal = principalForAddress(ctx, p.server, s.Href)
		if s.Access == AccessNoAccess {
			out = append(out, s)
			continue
		}
		if s.Principal != "" && !admin &&
			(ownerDomain == "" || principalEmailDomain(ctx, p.server, s.Principal) != ownerDomain) &&
			!onRoster(func(cur Sharee) bool { return cur.Principal == s.Principal }) {
			s.Principal = "" // from here on, an address that names nobody
		}
		if s.Principal == "" && !onRoster(func(cur Sharee) bool { return strings.EqualFold(cur.Href, s.Href) }) {
			continue
		}
		out = append(out, s)
	}
	return out
}

// invitee is the principal a cross-domain invitation to address may reach,
// or "" when it may reach nobody: the address names no account, names the
// owner, or the account's domain does not admit invitations from
// ownerDomain. A policy that cannot be read admits nothing.
func (p *SharingPlugin) invitee(ctx context.Context, address, owner, ownerDomain string) string {
	principal := principalForAddress(ctx, p.server, address)
	if principal == "" || principal == owner || p.Invitations == nil {
		return ""
	}
	domain := principalEmailDomain(ctx, p.server, principal)
	if domain == "" || domain == ownerDomain {
		return ""
	}
	ok, err := p.Invitations.AdmitsInvitation(ctx, domain, ownerDomain)
	if err != nil {
		slog.Warn("share invitation policy not read", "domain", domain, "err", err)
		return ""
	}
	if !ok {
		return ""
	}
	return principal
}

// mailtoDomain is the lower-cased domain of a mailto: address, or "" for any
// other href.
func mailtoDomain(href string) string {
	if len(href) < len("mailto:") || !strings.EqualFold(href[:len("mailto:")], "mailto:") {
		return ""
	}
	return acl.EmailDomain(href[len("mailto:"):])
}

// calendarDisplayName is the owner's name for a calendar, one line and capped
// like the names in a share notice, or "" when it has none.
func calendarDisplayName(c *Calendar) string {
	name, _ := c.Info.Props[xml.Name{Space: davxml.NSDav, Local: "displayname"}].(string)
	return truncateRunes(oneLine(name), shareNameMax)
}

// requesterIsAdmin reports whether the request comes from one of the ACL
// plugin's admin principals.
func (p *SharingPlugin) requesterIsAdmin(ctx context.Context) bool {
	current := dav.Principal(ctx)
	for plugin := range dav.Hooks[*acl.Plugin](p.server) {
		if slices.Contains(plugin.AdminPrincipals, current) {
			return true
		}
	}
	return false
}

// principalEmailDomain is the email domain of a principal path, or "" when
// the principal does not exist, has no address, or could not be read.
func principalEmailDomain(ctx context.Context, s *dav.Server, principalPath string) string {
	domain, _ := acl.PrincipalEmailDomain(ctx, s, principalPath)
	return domain
}

// MaxSharees caps how many sharees one calendar has, and how many entries
// one share request names. Without a limit a single request stored thousands
// of rows, and every later request re-read them all under the calendar's
// sharing lock. A hundred is far past any real shared calendar.
const MaxSharees = 100

// TooManySharees is the refusal a SharingSupport backend returns from
// UpdateInvites when the request would leave the calendar with more than
// MaxSharees sharees. The backend makes the check, under its own lock, so
// concurrent requests cannot pass it together.
func TooManySharees() error {
	return dav.ErrForbidden("A calendar can be shared with at most %d people; remove some sharees first", MaxSharees)
}

// finalSharees reduces a share request to its final effect per sharee, in
// first-seen order: the last entry for a sharee wins, so a remove (parsed
// after every set) beats a set of the same sharee in the same POST. A
// resolved sharee is identified by principal — so address spellings and
// aliases collapse — and an unresolved one, or an invitation, by its
// address. Entries for the owner are dropped: sharing a calendar with its
// owner means nothing.
func finalSharees(sharees []Sharee, owner string) []Sharee {
	var order []string
	last := map[string]Sharee{}
	for _, s := range sharees {
		if owner != "" && s.Principal == owner {
			continue
		}
		k := shareeKey(s)
		if _, seen := last[k]; !seen {
			order = append(order, k)
		}
		last[k] = s
	}
	out := make([]Sharee, 0, len(order))
	for _, k := range order {
		out = append(out, last[k])
	}
	return out
}

func shareeKey(s Sharee) string {
	if s.Principal != "" && !s.Invitation {
		return "p:" + s.Principal
	}
	return "h:" + strings.ToLower(s.Href)
}

// sameSharee reports whether an existing roster entry is the sharee s names:
// the same principal, or the same address for an entry not yet bound to a
// principal — or for an s that doesn't resolve (its address still names the
// entry it was shared under).
func sameSharee(cur, s Sharee) bool {
	if s.Invitation {
		return strings.EqualFold(cur.Href, s.Href)
	}
	if s.Principal != "" && cur.Principal == s.Principal {
		return true
	}
	return (cur.Principal == "" || s.Principal == "") && strings.EqualFold(cur.Href, s.Href)
}

// FinalSharees exposes finalSharees to backends outside this package, which
// must apply the same normalization inside their own transaction.
func FinalSharees(sharees []Sharee, owner string) []Sharee { return finalSharees(sharees, owner) }

func (p *SharingPlugin) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

// checkPrivilege enforces priv on the target path via the ACL plugin. POST is
// not covered by the ACL BeforeMethod table, so the sharing actions must check
// explicitly to keep a non-owner from mutating another principal's state.
// The right privilege depends on the target node: publish/unpublish and share
// act on a Calendar (owner-only {DAV:}share), while invite-reply acts on the
// sharee's own CalendarHome, which grants {DAV:}write (not {DAV:}share) to its
// owner.
func (p *SharingPlugin) checkPrivilege(r *http.Request, path, priv string) error {
	checker, err := RequirePrivilegeChecker(p.server)
	if err != nil {
		return err
	}
	return checker.CheckPrivileges(r.Context(), path, priv)
}

// inviteReply processes a sharee's accept/decline. It targets the sharee's own
// CalendarHome, so it requires {DAV:}write there (owner and write-proxies), not
// the calendar-level {DAV:}share — the home never grants {DAV:}share.
func (p *SharingPlugin) inviteReply(w http.ResponseWriter, r *http.Request, path string, home *CalendarHome, body []byte) error {
	if err := p.checkPrivilege(r, path, "{DAV:}write"); err != nil {
		return err
	}
	reply, err := parseInviteReply(body)
	if err != nil {
		return dav.ErrBadRequest("%s", err)
	}
	replies, supported := home.backend.(ReplySupport)
	if !supported {
		return dav.ErrNotImplemented("Sharing is not implemented on this backend")
	}
	url, err := replies.ShareReply(r.Context(), home.principalURI, reply.href, reply.status, reply.calendarURI, reply.inReplyTo, reply.summary)
	if err != nil {
		return err
	}
	if url != "" {
		// The returned href resolves relative to the request URL, so a home
		// at /calendars/user1 yields /calendars/<returned-path>. The request path
		// already carries the BaseURI, so a request-relative return keeps the
		// prefix — an absolute (leading-slash) return would drop it.
		// The request names the home, a collection: resolve against it with
		// its slash, so POST /calendars/bob answers /calendars/bob/x, not
		// /calendars/x (review-2026-12 C8).
		home := r.URL.Path
		if !strings.HasSuffix(home, "/") {
			home += "/"
		}
		body, err := xml.Marshal(sharedAsXML{Href: resolveHref(home, url)})
		if err != nil {
			return err
		}
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusOK)
		_, err = w.Write(append([]byte(xml.Header), body...))
		return err
	}
	w.WriteHeader(http.StatusOK)
	return nil
}

func (p *SharingPlugin) publish(w http.ResponseWriter, r *http.Request, path string, node dav.Node, value bool) (bool, error) {
	calNode, isCal := node.(*Calendar)
	if !isCal {
		return false, nil
	}
	// Publishing changes the calendar's sharing state, so it requires the
	// {DAV:}share privilege (owner-only) just like shareRequest.
	if err := p.checkPrivilege(r, path, "{DAV:}share"); err != nil {
		return true, err
	}
	publisher, supported := calNode.backend.(PublishSupport)
	if !supported {
		return false, nil
	}
	if err := publisher.SetPublishStatus(r.Context(), calNode.Info.ID, value); err != nil {
		return true, err
	}
	if value {
		// iCloud sends back the 202, so we do too.
		w.WriteHeader(http.StatusAccepted)
	} else {
		w.WriteHeader(http.StatusOK)
	}
	return true, nil
}

// sharedAsXML is the {cs}shared-as answer to an accepted invite.
type sharedAsXML struct {
	XMLName xml.Name `xml:"http://calendarserver.org/ns/ shared-as"`
	Href    string   `xml:"DAV: href"`
}

// hrefXML is an element whose only child is a {DAV:}href.
type hrefXML struct {
	Href string `xml:"DAV: href"`
}

// shareAccessXML is a {cs}access element: read-write or read.
type shareAccessXML struct {
	ReadWrite *struct{} `xml:"http://calendarserver.org/ns/ read-write"`
	Read      *struct{} `xml:"http://calendarserver.org/ns/ read"`
}

func accessXML(access int) shareAccessXML {
	if access == AccessReadWrite {
		return shareAccessXML{ReadWrite: &struct{}{}}
	}
	return shareAccessXML{Read: &struct{}{}}
}

// inviteStatusXML holds the one {cs}invite-* element naming an invite status.
type inviteStatusXML struct {
	Accepted   *struct{} `xml:"http://calendarserver.org/ns/ invite-accepted"`
	Declined   *struct{} `xml:"http://calendarserver.org/ns/ invite-declined"`
	Invalid    *struct{} `xml:"http://calendarserver.org/ns/ invite-invalid"`
	NoResponse *struct{} `xml:"http://calendarserver.org/ns/ invite-noresponse"`
}

func statusXML(status int) inviteStatusXML {
	switch status {
	case InviteAccepted:
		return inviteStatusXML{Accepted: &struct{}{}}
	case InviteDeclined:
		return inviteStatusXML{Declined: &struct{}{}}
	case InviteInvalid:
		return inviteStatusXML{Invalid: &struct{}{}}
	}
	return inviteStatusXML{NoResponse: &struct{}{}}
}

type shareXML struct {
	XMLName xml.Name `xml:"http://calendarserver.org/ns/ share"`
	Set     []struct {
		Href       string    `xml:"DAV: href"`
		CommonName string    `xml:"common-name"`
		Summary    string    `xml:"summary"`
		ReadWrite  *struct{} `xml:"read-write"`
	} `xml:"set"`
	Remove []struct {
		Href string `xml:"DAV: href"`
	} `xml:"remove"`
}

func parseShareBody(body []byte) ([]Sharee, error) {
	var parsed shareXML
	if err := xml.NewDecoder(bytes.NewReader(body)).Decode(&parsed); err != nil {
		return nil, err
	}
	var out []Sharee
	for _, set := range parsed.Set {
		access := AccessRead
		if set.ReadWrite != nil {
			access = AccessReadWrite
		}
		out = append(out, Sharee{
			Href: set.Href, CommonName: set.CommonName,
			Comment: set.Summary, Access: access,
		})
	}
	for _, rem := range parsed.Remove {
		out = append(out, Sharee{Href: rem.Href, Access: AccessNoAccess})
	}
	return out, nil
}

type inviteReplyXML struct {
	XMLName   xml.Name  `xml:"http://calendarserver.org/ns/ invite-reply"`
	HostHref  string    `xml:"hosturl>href"`
	InReplyTo string    `xml:"in-reply-to"`
	Summary   string    `xml:"summary"`
	Accepted  *struct{} `xml:"invite-accepted"`
	Declined  *struct{} `xml:"invite-declined"`
}

type inviteReply struct {
	href, calendarURI, inReplyTo, summary string
	status                                int
}

func parseInviteReply(body []byte) (*inviteReply, error) {
	var parsed inviteReplyXML
	if err := xml.NewDecoder(bytes.NewReader(body)).Decode(&parsed); err != nil {
		return nil, err
	}
	if parsed.HostHref == "" {
		return nil, dav.ErrBadRequest("The {http://calendarserver.org/ns/}hosturl element is required")
	}
	status := InviteDeclined
	if parsed.Accepted != nil {
		status = InviteAccepted
	}
	return &inviteReply{
		href: parsed.HostHref, inReplyTo: parsed.InReplyTo,
		summary: parsed.Summary, status: status,
	}, nil
}

// resolveHref resolves a relative href against a request path, replacing the
// last path segment (RFC 3986 relative resolution).
func resolveHref(requestPath, href string) string {
	if strings.HasPrefix(href, "/") {
		return href
	}
	base := requestPath
	if i := strings.LastIndexByte(base, '/'); i >= 0 {
		base = base[:i+1]
	}
	return base + href
}

func rootName(body []byte) (xml.Name, error) {
	dec := xml.NewDecoder(bytes.NewReader(body))
	for {
		tok, err := dec.Token()
		if err != nil {
			return xml.Name{}, err
		}
		if start, ok := tok.(xml.StartElement); ok {
			return start.Name, nil
		}
	}
}
