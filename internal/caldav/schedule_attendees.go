package caldav

import (
	"encoding/xml"
	"strings"

	goical "github.com/emersion/go-ical"

	"github.com/migadu/calendsd/internal/caldav/ical"
	"github.com/migadu/calendsd/internal/dav"
	davxml "github.com/migadu/calendsd/internal/dav/xml"
)

// DefaultMaxAttendees caps the distinct ATTENDEEs one calendar object may
// schedule ([scheduling] max_attendees). Every attendee is one iTIP message
// and, for an external address, one email, so an uncapped PUT or DELETE was
// a mail-amplification lever for any authenticated user (audit 4.4). The
// value equals the group-expansion cap so one limit covers both paths.
const DefaultMaxAttendees = maxExpandedAttendees

// maxAttendeesPrecondition is RFC 4791 §5.3.2.1's name for the limit; it is
// also advertised as the CALDAV:max-attendees-per-instance property so a
// client can learn the cap before hitting it.
var maxAttendeesPrecondition = xml.Name{Space: davxml.NSCalDAV, Local: "max-attendees-per-instance"}

func effectiveMaxAttendees(configured int) int {
	if configured > 0 {
		return configured
	}
	return DefaultMaxAttendees
}

// distinctAttendees counts the distinct ATTENDEE addresses across every
// VEVENT of the object (master plus overrides), case-insensitively.
func distinctAttendees(cal *goical.Calendar) int {
	seen := map[string]bool{}
	for _, comp := range cal.Children {
		if comp.Name != goical.CompEvent {
			continue
		}
		for _, a := range comp.Props.Values("ATTENDEE") {
			seen[strings.ToLower(a.Value)] = true
		}
	}
	return len(seen)
}

// errTooManyAttendees is the PUT-time refusal: 403 with the RFC precondition.
func errTooManyAttendees(count, limit int) error {
	e := dav.ErrForbidden("The object has %d attendees; this server schedules at most %d per object (CALDAV:max-attendees-per-instance)", count, limit)
	e.Precondition = []xml.Name{maxAttendeesPrecondition}
	return e
}

// sameOrganizerPrecondition is RFC 6638 §3.2.4.2's name for the rule that
// every component of a scheduling object carries the same ORGANIZER.
var sameOrganizerPrecondition = xml.Name{Space: davxml.NSCalDAV, Local: "same-organizer-in-all-components"}

// componentOrganizer returns a component's ORGANIZER calendar-user address,
// normalized: lower-cased, parameters ignored. "" when it has none.
func componentOrganizer(comp *goical.Component) string {
	if p := comp.Props.Get("ORGANIZER"); p != nil {
		return strings.ToLower(strings.TrimSpace(p.Value))
	}
	return ""
}

// schedulingComponent reports whether comp is one the scheduling rules
// apply to, as opposed to a VTIMEZONE and the like.
func schedulingComponent(comp *goical.Component) bool {
	return comp.Name == goical.CompEvent || comp.Name == goical.CompToDo || comp.Name == goical.CompJournal
}

// checkSameOrganizer refuses an object whose components do not all name the
// same ORGANIZER. The broker reads the organizer off one component and
// sends each attendee the components they are on, so an object mixing
// organizers was a way to send, under one's own name, a component that
// claims somebody else as its organizer: enough to replace a victim's copy
// of that person's event, or to plant an invitation that seems to come from
// them. A component with two ORGANIZER lines counts as a mismatch for the
// same reason.
//
// A component with no ORGANIZER at all is fine next to ones that have it:
// RFC 6638 asks for the same organizer where one is present, and inviting
// people to a single occurrence of an otherwise private series is exactly
// that shape. It opens nothing: such a component names nobody, and delivery
// separately requires every component it applies to name the sender.
func checkSameOrganizer(cal *goical.Calendar) error {
	var want string
	for _, comp := range cal.Children {
		if !schedulingComponent(comp) {
			continue
		}
		org := componentOrganizer(comp)
		if org == "" {
			continue
		}
		if want == "" {
			want = org
		}
		if org != want || len(comp.Props.Values("ORGANIZER")) > 1 {
			e := dav.ErrForbidden("Every component of a scheduling object must carry the same ORGANIZER (CALDAV:same-organizer-in-all-components)")
			e.Precondition = []xml.Name{sameOrganizerPrecondition}
			return e
		}
	}
	return nil
}

// allowedAttendeeChangePrecondition is RFC 6638's name for the rule that an
// attendee may change only their own part of a scheduling object.
var allowedAttendeeChangePrecondition = xml.Name{Space: davxml.NSCalDAV, Local: "allowed-attendee-scheduling-object-change"}

// checkOrganizerKept refuses a write that turns an attendee's copy of
// somebody else's meeting into the writer's own: the stored ORGANIZER is
// another person and the new one is one of addresses (the calendar owner's).
// Stored that way, the copy would make its owner the organizer, and the PUT
// would send the meeting to every attendee again in their name
// (review-2026-12 W1, which calweb did on any edit). Keeping the organizer,
// or removing it (a private copy), stays allowed.
func checkOrganizerKept(oldCal, newCal *goical.Calendar, addresses []string) error {
	if oldCal == nil || isOrganizerOf(oldCal, addresses) {
		return nil
	}
	org := organizerAddress(newCal)
	if org == "" || org == organizerAddress(oldCal) || !isOrganizerOf(newCal, addresses) {
		return nil
	}
	e := dav.ErrForbidden("This is an invitation from %s; its organizer cannot be changed (CALDAV:allowed-attendee-scheduling-object-change)",
		strings.TrimPrefix(organizerAddress(oldCal), "mailto:"))
	e.Precondition = []xml.Name{allowedAttendeeChangePrecondition}
	return e
}

// attendeesOverCap returns the attendee addresses (lower-cased) beyond the
// first limit distinct ones, in document order. When mark is set, each such
// ATTENDEE property gets SCHEDULE-STATUS=5.3, the same way the group
// expansion marks members it could not invite, so the organizer can see who
// was not scheduled. This is the backstop behind the PUT-time check for
// objects that predate the cap, came from sabre, or grew past it through
// group expansion (which runs after the PUT-time check).
func attendeesOverCap(cal *goical.Calendar, limit int, mark bool) map[string]bool {
	allowed := map[string]bool{}
	over := map[string]bool{}
	for _, comp := range cal.Children {
		if comp.Name != goical.CompEvent {
			continue
		}
		atts := comp.Props.Values("ATTENDEE")
		for i := range atts {
			addr := strings.ToLower(atts[i].Value)
			if allowed[addr] {
				continue
			}
			if !over[addr] && len(allowed) < limit {
				allowed[addr] = true
				continue
			}
			over[addr] = true
			if mark {
				if atts[i].Params == nil {
					atts[i].Params = goical.Params{}
				}
				atts[i].Params.Set("SCHEDULE-STATUS", "5.3")
			}
		}
		if mark && len(atts) > 0 {
			comp.Props["ATTENDEE"] = atts
		}
	}
	return over
}

// withoutRecipients drops the messages addressed to the over-cap attendees.
func withoutRecipients(messages []*ical.Message, over map[string]bool) []*ical.Message {
	if len(over) == 0 {
		return messages
	}
	kept := messages[:0]
	for _, m := range messages {
		if !over[strings.ToLower(m.Recipient)] {
			kept = append(kept, m)
		}
	}
	return kept
}

// isOrganizerOf reports whether the object is scheduled by one of the
// principal's addresses: it carries no ORGANIZER (a plain object, which the
// cap still bounds in case one is added) or its ORGANIZER is one of them.
func isOrganizerOf(cal *goical.Calendar, addresses []string) bool {
	org := organizerAddress(cal)
	if org == "" {
		return true
	}
	for _, a := range addresses {
		if strings.EqualFold(a, org) {
			return true
		}
	}
	return false
}

// checkAttendeeCap is the PUT-time refusal, applied by the scheduling plugin
// to the organizer's copy before any message is built.
func checkAttendeeCap(cal *goical.Calendar, limit int) error {
	if n := distinctAttendees(cal); n > limit {
		return errTooManyAttendees(n, limit)
	}
	return nil
}
