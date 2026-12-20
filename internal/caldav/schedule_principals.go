// Principal/address resolution and group-attendee expansion for scheduling.

package caldav

import (
	"context"
	"encoding/xml"
	"slices"
	"strings"

	goical "github.com/emersion/go-ical"

	"github.com/migadu/calendsd/internal/acl"
	"github.com/migadu/calendsd/internal/dav"
	davxml "github.com/migadu/calendsd/internal/dav/xml"
	"github.com/migadu/calendsd/internal/pathutil"
)

// defaultCalendarPath picks the calendar scheduling messages for the
// principal are stored in: the first calendar of their own that accepts the
// component type (VEVENT, VTODO). A calendar somebody shared with them is
// never picked, although it is listed in their home: delivering there would
// write an invitation addressed to the sharee into the sharer's calendar.
// Nor is one that does not hold the component, which the PUT path would
// have refused.
func (p *SchedulePlugin) defaultCalendarPath(ctx context.Context, principalURI, component string) string {
	_, name := pathutil.Split(principalURI)
	home, err := p.server.Tree.NodeForPath(ctx, "calendars/"+name)
	if err != nil {
		return ""
	}
	coll, ok := home.(dav.Collection)
	if !ok {
		return ""
	}
	children, err := coll.Children(ctx)
	if err != nil {
		return ""
	}
	for _, child := range children {
		calNode, isCal := child.(*Calendar)
		if !isCal || !calNode.ownedInstance() {
			continue
		}
		if !slices.Contains(calNode.SupportedComponents(), strings.ToUpper(component)) {
			continue
		}
		return "calendars/" + name + "/" + calNode.Name()
	}
	return ""
}

// principalOfAddress resolves a calendar user address to the local principal
// it names, in either of the forms a principal advertises in its
// calendar-user-address-set: a mailto: address or the principal's own href.
// "" when it names none.
func (p *SchedulePlugin) principalOfAddress(ctx context.Context, address string) string {
	address = strings.TrimSpace(address)
	if uri := principalForAddress(ctx, p.server, address); uri != "" {
		return uri
	}
	if !strings.HasPrefix(address, "/") {
		return ""
	}
	// Resolved like any other href, so the base URI and percent-escapes are
	// handled the one way the server handles them.
	path, err := p.server.ResolveHref(address)
	if err != nil || !strings.HasPrefix(path, "principals/") {
		return ""
	}
	node, err := p.server.Tree.NodeForPath(ctx, path)
	if err != nil {
		return ""
	}
	ph, ok := node.(acl.PrincipalHolder)
	if !ok {
		return ""
	}
	return ph.PrincipalURL()
}

// sameDomain reports whether two principals are in the same email domain.
// A principal with no email domain is in the same domain only as itself.
func (p *SchedulePlugin) sameDomain(ctx context.Context, a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	domain := p.principalDomain(ctx, a)
	return domain != "" && domain == p.principalDomain(ctx, b)
}

// localRecipient returns the principal a scheduling message from sender to
// recipient is delivered to on this server, or "" when the message has to
// leave by the external path (iMIP).
//
// Unrelated customers share the server, and everything else on it is scoped
// by email domain: listings, the principal search, free-busy, delegation.
// Scheduling follows the same rule. A recipient in another domain than the
// one the message is sent on behalf of is treated exactly like an address
// that is no account here: nothing is written into their calendar or inbox,
// and the invitation goes out by email, through the same filtering as any
// other mail. Otherwise an invitation would land in a stranger's calendar
// unasked, the delivery status would tell the organizer which addresses of
// other domains are accounts, and an auto-accepting room of another domain
// would answer whether it is free. Every place that decides between local
// and external delivery asks here, so the two cases cannot be told apart by
// the status either.
//
// The sender's domain is that of the principal the sender address names:
// the organizer for a REQUEST or CANCEL, the attendee for a REPLY. A sender
// that names no principal has no domain and delivers nothing locally.
func (p *SchedulePlugin) localRecipient(ctx context.Context, sender, recipient string) string {
	from := p.principalOfAddress(ctx, sender)
	if from == "" {
		return ""
	}
	// A principal href (calendar-user-address-set advertises it) as well as a
	// mailto: (review-2026-12 S6).
	to := p.principalOfAddress(ctx, recipient)
	if to == "" || !p.sameDomain(ctx, from, to) {
		return ""
	}
	return to
}

// addressesForPrincipal returns a principal's calendar user addresses.
func (p *SchedulePlugin) addressesForPrincipal(ctx context.Context, principalURI string) []string {
	node, err := p.server.Tree.NodeForPath(ctx, principalURI)
	if err != nil {
		return nil
	}
	ph, ok := node.(acl.PrincipalHolder)
	if !ok {
		return nil
	}
	return append(ph.AlternateURISet(), p.server.Href(ph.PrincipalURL())+"/")
}

// principalEmail returns a principal node's email address, if any.
func principalEmail(ctx context.Context, node dav.Node) string {
	pn, ok := node.(dav.PropNode)
	if !ok {
		return ""
	}
	props, err := pn.Props(ctx, []xml.Name{davxml.PropEmailAddress})
	if err != nil {
		return ""
	}
	if v, ok := props[davxml.PropEmailAddress].(string); ok {
		return v
	}
	return ""
}

// principalName returns a principal node's display name, if any.
func principalName(ctx context.Context, node dav.Node) string {
	pn, ok := node.(dav.PropNode)
	if !ok {
		return ""
	}
	props, err := pn.Props(ctx, []xml.Name{{Space: davxml.NSDav, Local: "displayname"}})
	if err != nil {
		return ""
	}
	if v, ok := props[xml.Name{Space: davxml.NSDav, Local: "displayname"}].(string); ok {
		return v
	}
	return ""
}

// AddressResolver is implemented by principal backends that resolve a
// calendar user address with an indexed lookup (storage.Principals) rather
// than by listing every principal.
type AddressResolver interface {
	// PrincipalByAddress returns the principal directly under prefix owning
	// address, or "" when none does.
	PrincipalByAddress(ctx context.Context, prefix, address string) (string, error)
}

// principalForAddress finds the principal owning a calendar user address
// (via calendar-user-address-set). Scheduling and
// sharing both resolve through here. The calendar root's principal backend
// answers directly when it is an AddressResolver; otherwise every principal
// is listed and its alternate-URI-set compared.
func principalForAddress(ctx context.Context, s *dav.Server, address string) string {
	if node, err := s.Tree.NodeForPath(ctx, "calendars"); err == nil {
		if root, ok := node.(*CalendarRoot); ok {
			if resolver, ok := root.principals.(AddressResolver); ok {
				uri, err := resolver.PrincipalByAddress(ctx, root.principalPrefix, address)
				if err != nil {
					return ""
				}
				return uri
			}
		}
	}
	principals, err := s.Tree.NodeForPath(ctx, "principals")
	if err != nil {
		return ""
	}
	coll, ok := principals.(dav.Collection)
	if !ok {
		return ""
	}
	children, err := coll.Children(ctx)
	if err != nil {
		return ""
	}
	for _, child := range children {
		ph, isPrincipal := child.(acl.PrincipalHolder)
		if !isPrincipal {
			continue
		}
		for _, candidate := range ph.AlternateURISet() {
			if strings.EqualFold(candidate, address) {
				return ph.PrincipalURL()
			}
		}
	}
	return ""
}

// groupMemberInfo is one expanded member of a group attendee.
type groupMemberInfo struct{ address, name, email string }

// groupMembers reports whether the calendar-user address is a group
// principal, and if so its members' scheduling info. A principal counts as a
// group when it carries a non-empty {DAV:}group-member-set (only groups and
// proxy sub-principals do, and proxy sub-principals are never attendees).
//
// Only a group in the email domain of ownerURI, the principal the object is
// scheduled on behalf of, counts. Expansion writes the members into the
// writer's own stored object, so expanding a group of another domain would
// hand its member list to anyone who put the group's address on an event.
//
// At most maxGroupMembersRead members are looked up: past that, more than
// one event can invite are read and the expansion is cut short (truncated).
// Before, a group of 50,000 cost 50,000 principal lookups per PUT
// (review-2026-12 S7).
func (p *SchedulePlugin) groupMembers(ctx context.Context, address, ownerURI string) (members []groupMemberInfo, groupEmail string, isGroup, truncated bool) {
	uri := principalForAddress(ctx, p.server, address)
	if uri == "" || !p.sameDomain(ctx, ownerURI, uri) {
		return nil, "", false, false
	}
	node, err := p.server.Tree.NodeForPath(ctx, uri)
	if err != nil {
		return nil, "", false, false
	}
	holder, ok := node.(acl.PrincipalHolder)
	if !ok {
		return nil, "", false, false
	}
	set, err := holder.GroupMemberSet(ctx)
	if err != nil || len(set) == 0 {
		return nil, "", false, false
	}
	groupEmail = principalEmail(ctx, node)
	if len(set) > maxGroupMembersRead {
		set, truncated = set[:maxGroupMembersRead], true
	}
	for _, memberURI := range set {
		mnode, err := p.server.Tree.NodeForPath(ctx, memberURI)
		if err != nil {
			continue
		}
		mh, ok := mnode.(acl.PrincipalHolder)
		if !ok {
			continue
		}
		addr := ""
		for _, a := range mh.AlternateURISet() {
			if strings.HasPrefix(strings.ToLower(a), "mailto:") {
				addr = a
				break
			}
		}
		if addr == "" {
			addr = p.server.Href(memberURI) + "/"
		}
		members = append(members, groupMemberInfo{
			address: addr, name: principalName(ctx, mnode), email: principalEmail(ctx, mnode),
		})
	}
	return members, groupEmail, true, truncated
}

// expandGroupAttendees rewrites each group ATTENDEE into a display-only
// X-SERVER-GROUP placeholder and appends one real ATTENDEE per member,
// mirroring Calendar Server's GroupAttendeeReconciliation. Returns whether it
// changed the calendar.
// maxExpandedAttendees caps how many members a single event's group ATTENDEEs
// expand into, bounding scheduling/iMIP fan-out (mail-amplification defense).
const maxExpandedAttendees = 250

// maxGroupMembersRead is how many of a group's members are looked up: the
// expansion cap, with as many again for members already invited directly.
const maxGroupMembersRead = 2 * maxExpandedAttendees

func (p *SchedulePlugin) expandGroupAttendees(ctx context.Context, cal *goical.Calendar, ownerURI string) bool {
	changed := false
	// Each address is resolved once per object. The same attendees repeat on
	// every override of a series, and the member cap below only limits what
	// is added, not what is looked up: without the memo an object with many
	// components cost a principal lookup, and for a group a load of every
	// member, per ATTENDEE line.
	type lookup struct {
		members    []groupMemberInfo
		groupEmail string
		isGroup    bool
		truncated  bool
	}
	memo := map[string]lookup{}
	groupMembers := func(address string) ([]groupMemberInfo, string, bool, bool) {
		key := strings.ToLower(strings.TrimSpace(address))
		l, known := memo[key]
		if !known {
			l.members, l.groupEmail, l.isGroup, l.truncated = p.groupMembers(ctx, address, ownerURI)
			memo[key] = l
		}
		return l.members, l.groupEmail, l.isGroup, l.truncated
	}
	for _, comp := range cal.Children {
		if comp.Name != goical.CompEvent {
			continue
		}
		atts := comp.Props["ATTENDEE"]
		// Existing attendee addresses, so a member already invited directly
		// is not added twice.
		present := map[string]bool{}
		for i := range atts {
			present[strings.ToLower(atts[i].Value)] = true
		}
		var added []goical.Prop
		for i := range atts {
			if atts[i].Params.Get("CUTYPE") == "X-SERVER-GROUP" {
				continue // already expanded
			}
			members, groupEmail, isGroup, truncated := groupMembers(atts[i].Value)
			if !isGroup {
				continue
			}
			changed = true
			// The group attendee becomes a non-schedulable placeholder.
			if atts[i].Params == nil {
				atts[i].Params = make(goical.Params)
			}
			atts[i].Params.Set("CUTYPE", "X-SERVER-GROUP")
			atts[i].Params.Set("SCHEDULE-STATUS", "2.7")
			if groupEmail != "" {
				atts[i].Params.Set("EMAIL", groupEmail)
			}
			atts[i].Params.Del("PARTSTAT")
			atts[i].Params.Del("RSVP")
			if truncated {
				// Members past those read are not invited.
				atts[i].Params.Set("SCHEDULE-STATUS", "5.3")
			}

			for _, m := range members {
				// Bound fan-out: a huge (or maliciously crafted) group must not
				// expand into an unbounded number of attendees — each becomes an
				// iTIP message and potentially an iMIP email. Past the cap the
				// group stays a placeholder with the remaining members
				// uninvited; narrow the group instead.
				if len(added) >= maxExpandedAttendees {
					atts[i].Params.Set("SCHEDULE-STATUS", "5.3")
					break
				}
				if present[strings.ToLower(m.address)] {
					continue
				}
				present[strings.ToLower(m.address)] = true
				member := goical.NewProp("ATTENDEE")
				member.Value = m.address
				member.Params.Set("CUTYPE", "INDIVIDUAL")
				member.Params.Set("PARTSTAT", "NEEDS-ACTION")
				member.Params.Set("RSVP", "TRUE")
				member.Params.Set("MEMBER", atts[i].Value)
				if m.name != "" {
					member.Params.Set("CN", m.name)
				}
				if m.email != "" {
					member.Params.Set("EMAIL", m.email)
				}
				added = append(added, *member)
			}
		}
		if len(added) > 0 {
			comp.Props["ATTENDEE"] = append(atts, added...)
		}
	}
	return changed
}
