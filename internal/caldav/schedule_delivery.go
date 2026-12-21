// Local delivery of iTIP messages: inbox drops, calendar updates, auto-scheduling.

package caldav

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"time"

	goical "github.com/emersion/go-ical"

	"github.com/migadu/calendsd/internal/caldav/ical"
	"github.com/migadu/calendsd/internal/dav"
	"github.com/migadu/calendsd/internal/pathutil"
	"github.com/migadu/calendsd/internal/quota"
)

// ExternalDeliverer delivers to non-local recipients (iMip email). Returns
// true if it handled the message (set a schedule status). r is the request
// that triggered delivery; it carries the authenticated principal (and, once
// stashed, the submission credential) used to send as the logged-in user.
type ExternalDeliverer interface {
	DeliverExternal(r *http.Request, msg *ical.Message) bool
}

// AsyncExternalDeliverer is an ExternalDeliverer that can hand the send to a
// background queue and return immediately, for deliveries whose triggering
// request must not block on SMTP (cancels on DELETE, invitations on a
// many-attendee PUT). The credential and message are captured before the
// request returns; the actual send runs in the background. objectPath is the
// stored object whose SCHEDULE-STATUS the terminal outcome is written back onto
// ("" when nothing is stored — a DELETE's cancels, a resource REPLY); the
// deliverer owns the write-back (see IMipPlugin.DeliverExternalAsync).
// QueuesExternalSends reports whether async delivery will actually offload the
// send; a caller must not defer a send when it returns false.
type AsyncExternalDeliverer interface {
	DeliverExternalAsync(r *http.Request, msg *ical.Message, objectPath string) bool
	QueuesExternalSends() bool
}

// asyncSendsOffloaded reports whether some external deliverer will move a send
// off the request path via a queue — the precondition for deferring a send to
// AfterWrite. When false, deferring would leave the status stuck at pending, so
// the caller delivers synchronously instead.
func (p *SchedulePlugin) asyncSendsOffloaded() bool {
	for ext := range dav.Hooks[AsyncExternalDeliverer](p.server) {
		if ext.QueuesExternalSends() {
			return true
		}
	}
	return false
}

// deliver routes one iTIP message: local delivery first, then any external
// deliverers (iMip). When async is set, external sends are handed to a
// background queue so the triggering request does not block on SMTP, and the
// deliverer writes the terminal SCHEDULE-STATUS back onto the object at
// objectPath ("" when nothing is stored) once the send settles; local
// delivery stays synchronous either way (it is a fast storage write, and a
// local attendee should see the change at once).
//
// Local means localRecipient says so: an account of another email domain
// takes the external path, exactly as an address that is no account does.
func (p *SchedulePlugin) deliver(r *http.Request, msg *ical.Message, async bool, objectPath string) {
	if to := p.localRecipient(r.Context(), msg.Sender, msg.Recipient); to != "" {
		p.scheduleLocalDelivery(r, msg, to)
	} else {
		for _, plugin := range p.server.Plugins() {
			if async {
				if ext, ok := plugin.(AsyncExternalDeliverer); ok {
					if ext.DeliverExternalAsync(r, msg, objectPath) {
						break
					}
					continue
				}
			}
			if ext, ok := plugin.(ExternalDeliverer); ok {
				if ext.DeliverExternal(r, msg) {
					break
				}
			}
		}
	}
	if msg.ScheduleStatus == "" {
		msg.ScheduleStatus = "5.2;There was no system capable of delivering the scheduling message"
	}
	// Insignificant messages that couldn't be delivered don't taint the
	// object.
	code, _, _ := strings.Cut(msg.ScheduleStatus, ".")
	if !msg.SignificantChange && (code == "3" || code == "5") {
		msg.ScheduleStatus = ""
	}
}

// scheduleLocalDelivery drops the message into the inbox of principalURI,
// the recipient localRecipient resolved, and updates their calendar copy.
//
// What it writes is never refused for the recipient's storage quota (see
// quota.Exempt): the recipient did not ask for these bytes, and an account
// at its limit must go on receiving invitations rather than silently miss
// them. The copy counts toward the recipient's usage once it is stored.
func (p *SchedulePlugin) scheduleLocalDelivery(r *http.Request, msg *ical.Message, principalURI string) {
	ctx := quota.Exempt(r.Context())
	_, name := pathutil.Split(principalURI)
	homePath := "calendars/" + name

	// An invitation over the message limit is stored for its organizer but
	// not sent: the same bound email delivery has, for the local case where
	// each attendee would be handed a copy in their calendar and another in
	// their inbox, neither held against a quota. Only an object stored
	// before the size limit existed can be this large. A CANCEL or a REPLY
	// is delivered whatever its size: an attendee must not keep a live copy
	// of an event because the event was too large to say it is cancelled.
	encoded := ical.EncodeLenient(msg.Calendar)
	if msg.Method == "REQUEST" && len(encoded) > p.messageLimit() {
		msg.ScheduleStatus = statusTooLargeLocal
		return
	}

	inboxNode, err := p.server.Tree.NodeForPath(ctx, homePath+"/inbox")
	if err != nil {
		msg.ScheduleStatus = "5.2;Could not find local inbox"
		return
	}
	inbox, isInbox := inboxNode.(*Inbox)
	if !isInbox {
		msg.ScheduleStatus = "5.2;Could not find local inbox"
		return
	}
	component := msg.Component
	if component == "" {
		component = goical.CompEvent
	}
	defaultCalendar := p.defaultCalendarPath(ctx, principalURI, component)
	if defaultCalendar == "" {
		msg.ScheduleStatus = "5.2;Could not find a schedule-default-calendar-URL property"
		return
	}

	// The raw iTIP message lands in the inbox, once, however often the
	// calendar write below is retried.
	fileName := "calendsd-" + randomToken() + ".ics"
	inboxed := false
	toInbox := func() bool {
		if inboxed {
			return true
		}
		if _, err := inbox.CreateFile(ctx, fileName, bytes.NewReader(encoded)); err != nil {
			msg.ScheduleStatus = "5.2;Could not deliver to local inbox"
			return false
		}
		inboxed = true
		return true
	}
	inboxOnly := func(status string) {
		if toInbox() {
			msg.ScheduleStatus = status
		}
	}

	// A REQUEST or CANCEL speaks for its sender, the organizer the broker
	// established from the object that was written. A payload naming anyone
	// else as ORGANIZER of any of its components is not applied: the stored
	// copy would be checked against one organizer and overwritten with a
	// component claiming another. The message still reaches the inbox so the
	// user sees it; only the automatic write is withheld.
	if (msg.Method == "REQUEST" || msg.Method == "CANCEL") && !payloadOrganizerIs(msg.Calendar, msg.Sender) {
		inboxOnly(statusOrganizerMismatch)
		return
	}

	// One delivery to this recipient at a time, from looking up their copy
	// to writing it (review-2026-12 S3). Without it, two bookings of one
	// room for the same hour each found the room free and both were
	// accepted, and two deliveries of one new event each found no copy
	// and stored one. The write-back locker spans nodes when it is an
	// AdvisoryLocker. Nothing below takes another lock of that locker,
	// so a key that shares an in-process stripe with a write-back only
	// waits for it.
	unlock := p.writeBackLocker().Lock(ctx, "deliver:"+principalURI)
	defer unlock()

	// The copy is read, changed and written back. Two messages for the same
	// event can arrive at once (two attendees answering), and a plain write
	// would let the second undo the first, so the write is conditional on the
	// ETag read here. On a mismatch the copy is read again and the message
	// applied to that revision, the way patchScheduleStatus does it.
	for attempt := 1; ; attempt++ {
		lastAttempt := attempt >= writeBackAttempts

		// A failure to read the recipient's calendars must not pass for "no
		// copy stored": a REQUEST would then add a second copy of the event,
		// and a CANCEL report success having cancelled nothing.
		existingObj, err := p.storedCopy(ctx, homePath, msg.UID)
		if err != nil {
			msg.ScheduleStatus = "5.2;Could not read the recipient calendars"
			return
		}
		var existingCal *goical.Calendar
		var expected string
		if existingObj != nil {
			if existingCal, err = ical.DecodeStored(existingObj.Data()); err != nil {
				msg.ScheduleStatus = "5.2;Could not read the recipient's copy of the event"
				return
			}
			expected = existingObj.ETag()
		}

		// A REQUEST or CANCEL may only replace or cancel a stored copy that
		// the same organizer owns. Anyone who knows a UID can otherwise
		// overwrite the recipient's own event, or cancel it, by sending a
		// message for that UID. On a mismatch the message still reaches the
		// inbox; only the automatic write is withheld.
		if existingCal != nil && (msg.Method == "REQUEST" || msg.Method == "CANCEL") &&
			!p.sameOrganizer(ctx, existingCal, msg.Sender) {
			inboxOnly(statusOrganizerMismatch)
			return
		}
		// A REPLY changes the stored copy only when that copy is the
		// organizer's, the recipient being its ORGANIZER, and the sender is
		// one of its attendees. Anyone who knows a UID could otherwise write
		// to the organizer's event by answering an invitation they never got.
		if existingCal != nil && msg.Method == "REPLY" &&
			!p.replyApplies(ctx, existingCal, principalURI, msg.Sender) {
			inboxOnly(statusReplyNotApplied)
			return
		}
		newObject, err := ical.ProcessMessage(msg, existingCal)
		if err != nil || (newObject == nil && msg.Method != "CANCEL") {
			msg.ScheduleStatus = "5.0;iTip message was not processed by the server, likely because we didn't understand it."
			return
		}

		if p.AutoSchedule != nil && p.AutoSchedule(principalURI) {
			if p.autoProcess(r, msg, principalURI, defaultCalendar, newObject, existingObj, expected) && !lastAttempt {
				continue
			}
			return
		}

		if !toInbox() {
			return
		}
		if newObject == nil {
			break
		}
		serialized := ical.EncodeLenient(newObject)
		if existingObj != nil {
			_, err := existingObj.PutIfMatch(ctx, serialized, expected)
			if errors.Is(err, ErrETagMismatch) && !lastAttempt {
				continue
			}
			if err != nil {
				msg.ScheduleStatus = "5.2;Could not update the recipient calendar"
				return
			}
			break
		}
		calendarNode, err := p.server.Tree.NodeForPath(ctx, defaultCalendar)
		if err != nil {
			msg.ScheduleStatus = "5.2;Could not find the default calendar"
			return
		}
		coll, ok := calendarNode.(dav.Collection)
		if !ok {
			msg.ScheduleStatus = "5.2;Could not find the default calendar"
			return
		}
		if _, err := coll.CreateFile(ctx, fileName, strings.NewReader(string(serialized))); err != nil {
			msg.ScheduleStatus = "5.2;Could not deliver to the default calendar"
			return
		}
		break
	}
	msg.ScheduleStatus = "1.2;Message delivered locally"
}

// storedCopy locates the recipient's existing copy of the event by UID
// across the calendars they OWN, or returns nil when they have none. Shared
// instances are skipped: a message addressed to the sharee must never write
// into the sharer's calendar through them. An error is one of storage, and
// says nothing about whether a copy exists.
func (p *SchedulePlugin) storedCopy(ctx context.Context, homePath, uid string) (*CalendarObject, error) {
	home, err := p.server.Tree.NodeForPath(ctx, homePath)
	if err != nil {
		return nil, err
	}
	coll, ok := home.(dav.Collection)
	if !ok {
		return nil, errors.New("calendar home is not a collection")
	}
	children, err := coll.Children(ctx)
	if err != nil {
		return nil, err
	}
	for _, child := range children {
		calNode, isCal := child.(*Calendar)
		if !isCal || !calNode.ownedInstance() {
			continue
		}
		obj, err := calNode.ObjectByUID(ctx, uid)
		if err != nil {
			return nil, err
		}
		if obj != nil {
			return obj, nil
		}
	}
	return nil, nil
}

// statusOrganizerMismatch is the delivery status for a REQUEST or CANCEL whose
// ORGANIZER differs from the one on the recipient's stored copy of that UID.
// 3.x is the "recipient-side, permanent" class alongside 3.7 (unknown
// principal); the message was delivered to the inbox only.
const statusOrganizerMismatch = "3.8;Organizer does not match the stored event; delivered to the inbox only"

// statusReplyNotApplied is the delivery status for a REPLY to a stored copy
// that the recipient does not organize or the sender is not invited to. Like
// an organizer mismatch it is 3.8, "no authority": the message was delivered
// to the inbox only.
const statusReplyNotApplied = "3.8;Sender is not an attendee of the stored event; delivered to the inbox only"

// ownedInstance reports whether this calendar view belongs to its principal
// (not a shared instance of someone else's calendar).
func (c *Calendar) ownedInstance() bool {
	return c.Info.ShareAccess == AccessNotShared || c.Info.ShareAccess == AccessSharedOwner
}

// organizerAddress returns the normalized ORGANIZER calendar-user address of
// the first component carrying one: lower-cased, parameters ignored. "" when
// there is none.
func organizerAddress(cal *goical.Calendar) string {
	if cal == nil {
		return ""
	}
	for _, c := range cal.Children {
		if org := componentOrganizer(c); org != "" {
			return org
		}
	}
	return ""
}

// payloadOrganizerIs reports whether every scheduling component of an iTIP
// payload names sender, and nobody else, as its ORGANIZER.
func payloadOrganizerIs(payload *goical.Calendar, sender string) bool {
	if payload == nil {
		return false
	}
	want := strings.ToLower(strings.TrimSpace(sender))
	found := false
	for _, comp := range payload.Children {
		if !schedulingComponent(comp) {
			continue
		}
		if want == "" || componentOrganizer(comp) != want || len(comp.Props.Values("ORGANIZER")) > 1 {
			return false
		}
		found = true
	}
	return found
}

// sameOrganizer reports whether sender, the organizer a REQUEST or CANCEL
// was sent by, is the ORGANIZER of the stored copy. The comparison is with
// the sender the broker established, not with an ORGANIZER read out of the
// message, which its author controls. A stored copy with no ORGANIZER (the
// recipient's own, unscheduled event) never matches.
//
// Addresses that differ as text still match when they name the same
// principal: an organizer whose client switches between the mailto: and the
// principal-href form of their address is still the organizer of their own
// event.
func (p *SchedulePlugin) sameOrganizer(ctx context.Context, stored *goical.Calendar, sender string) bool {
	have := organizerAddress(stored)
	if have == "" {
		return false
	}
	want := strings.ToLower(strings.TrimSpace(sender))
	if have == want {
		return true
	}
	principal := p.principalOfAddress(ctx, have)
	return principal != "" && principal == p.principalOfAddress(ctx, want)
}

// replyApplies reports whether a REPLY from sender may change the stored
// copy of the recipient principalURI: the copy has to be the organizer's
// own, its ORGANIZER one of the recipient's addresses, and sender one of
// its attendees.
func (p *SchedulePlugin) replyApplies(ctx context.Context, stored *goical.Calendar, principalURI, sender string) bool {
	organizer := organizerAddress(stored)
	if organizer == "" {
		return false
	}
	own := false
	for _, a := range p.addressesForPrincipal(ctx, principalURI) {
		if strings.EqualFold(a, organizer) {
			own = true
			break
		}
	}
	if !own {
		return false
	}
	for _, comp := range stored.Children {
		if comp.Name != goical.CompEvent {
			continue
		}
		for _, att := range comp.Props.Values("ATTENDEE") {
			if strings.EqualFold(strings.TrimSpace(att.Value), strings.TrimSpace(sender)) {
				return true
			}
		}
	}
	return false
}

// autoProcess handles a scheduling message for an auto-schedule principal
// (Calendar-Server resource/location semantics): no inbox drop; REQUESTs are
// stored with PARTSTAT=ACCEPTED — or declined when the booking window
// conflicts with existing events, and then not stored, a copy from before
// the update removed — and a REPLY is sent to the organizer;
// a CANCEL of the event removes the copy, and one of some occurrences
// marks them cancelled in it.
//
// The update of an existing copy is conditional on expected, the ETag the
// caller read it at. When the copy changed in between, autoProcess does
// nothing and returns true, and the caller reads it again and retries.
func (p *SchedulePlugin) autoProcess(r *http.Request, msg *ical.Message, principalURI, defaultCalendar string, newObject *goical.Calendar, existingObj *CalendarObject, expected string) (changed bool) {
	// A delivery, like the one scheduleLocalDelivery makes: not refused
	// for the resource's quota.
	ctx := quota.Exempt(r.Context())
	if msg.Method == "CANCEL" && existingObj != nil && newObject != nil && ical.CancelsOccurrences(msg.Calendar) {
		// Some occurrences are off and the rest of the booking stands:
		// the copy keeps them, marked cancelled, which frees their time.
		_, err := existingObj.PutIfMatch(ctx, ical.EncodeLenient(newObject), expected)
		if errors.Is(err, ErrETagMismatch) {
			return true
		}
		if err != nil {
			msg.ScheduleStatus = "5.2;Could not update the recipient calendar"
			return false
		}
		msg.ScheduleStatus = "1.2;Message delivered locally"
		return false
	}
	if msg.Method == "CANCEL" {
		if existingObj != nil {
			if err := existingObj.Delete(r.Context()); err != nil {
				msg.ScheduleStatus = "5.2;Could not update the recipient calendar"
				return false
			}
		}
		msg.ScheduleStatus = "1.2;Message delivered locally"
		return false
	}

	// Decide participation: decline on a free-busy conflict, else accept.
	preState := ical.EncodeLenient(newObject) // pre-decision copy for the REPLY diff
	partStat := "ACCEPTED"
	if p.hasConflict(r.Context(), principalURI, preState) {
		partStat = "DECLINED"
	}
	setAttendeePartStat(newObject, msg.Recipient, partStat)
	serialized := ical.EncodeLenient(newObject)

	if existingObj != nil && partStat == "DECLINED" && msg.Method == "REQUEST" {
		// An update the resource declines takes its copy off the calendar,
		// as a declined new booking never lands there. Stored with
		// PARTSTAT=DECLINED the copy still counted as busy time, at the
		// hours the resource had just refused (review-2026-12 S4). Only a
		// REQUEST is a booking to refuse: a REPLY to an event the resource
		// organizes is applied to its copy whatever else is on the calendar.
		if err := existingObj.Delete(ctx); err != nil {
			msg.ScheduleStatus = "5.2;Could not update the recipient calendar"
			return false
		}
	} else if existingObj != nil {
		_, err := existingObj.PutIfMatch(ctx, serialized, expected)
		if errors.Is(err, ErrETagMismatch) {
			msg.ScheduleStatus = "5.2;Could not update the recipient calendar"
			return true
		}
		if err != nil {
			msg.ScheduleStatus = "5.2;Could not update the recipient calendar"
			return false
		}
	} else if partStat == "ACCEPTED" {
		// Declined bookings never land on the resource calendar, like CS.
		calendarNode, err := p.server.Tree.NodeForPath(r.Context(), defaultCalendar)
		if err != nil {
			msg.ScheduleStatus = "5.2;Could not find the default calendar"
			return false
		}
		coll, ok := calendarNode.(dav.Collection)
		if !ok {
			msg.ScheduleStatus = "5.2;Could not find the default calendar"
			return false
		}
		fileName := "calendsd-" + randomToken() + ".ics"
		if _, err := coll.CreateFile(ctx, fileName, strings.NewReader(string(serialized))); err != nil {
			msg.ScheduleStatus = "5.2;Could not deliver to the default calendar"
			return false
		}
	}
	msg.ScheduleStatus = "1.2;Message delivered locally"

	// Generate the REPLY to the organizer, but queue it rather than deliver
	// it from inside this delivery: the organizer's object is having its
	// own statuses written back, and the reply updates the same object. The
	// drain that is delivering this message picks the queue up next.
	oldCal, _ := ical.Decode(preState)
	replies, err := ical.ParseEvent(newObject, p.addressesForPrincipal(r.Context(), principalURI), oldCal)
	if err != nil {
		return false
	}
	for _, reply := range replies {
		if reply.Method == "REPLY" {
			reply.AutoReply = true
			p.queueReply(r, reply)
		}
	}
	return false
}

// queueReply records a REPLY to deliver once the triggering request's write
// has been persisted.
func (p *SchedulePlugin) queueReply(r *http.Request, reply *ical.Message) {
	w := p.pendingWorkFor(r)
	w.replies = append(w.replies, reply)
}

// conflictHorizon is how far ahead of a booking's anchor its instances are
// conflict-checked: the same span free-busy answers (audit 4.6). Instances
// of a standing booking beyond it are accepted unchecked; the alternative,
// declining every open-ended booking, is not what a room should do.
const conflictHorizon = maxFreeBusySpanDays * 24 * time.Hour

// hasConflict reports whether any instance of the incoming booking overlaps
// busy time on the principal's calendars, ignoring copies of the same UID.
//
// The check is per instance within a horizon, the way Calendar Server does
// it. The first draft compared the booking's whole occurrence hull — for a
// weekly booking DTSTART→2038 — against the room's free-busy over that hull,
// so a standing booking was declined if the room had anything at all, and it
// expanded every room event across the hull on every booking.
//
// The horizon is anchored at the booking's first instance; for a series that
// has already started it is anchored at now, so a years-old standing booking
// being re-sent is checked for the coming year, not its past.
func (p *SchedulePlugin) hasConflict(ctx context.Context, principalURI string, data []byte) bool {
	d, err := ical.Denormalize(data)
	if err != nil || d.FirstOccurrence == nil || d.LastOccurrence == nil {
		return false
	}
	first := time.Unix(*d.FirstOccurrence, 0).UTC()
	last := time.Unix(*d.LastOccurrence, 0).UTC()
	if !last.After(first) {
		return false
	}
	cal, err := ical.Decode(data)
	if err != nil {
		return false
	}
	anchor := first
	if now := p.now().UTC(); now.After(first) && last.After(now) {
		anchor = now
	}
	horizonEnd := anchor.Add(conflictHorizon)
	if last.Before(horizonEnd) {
		horizonEnd = last
	}
	instances, err := ical.InstancePeriods(cal, anchor, horizonEnd, time.UTC)
	if errors.Is(err, ical.ErrTooManyInstances) {
		return true // too dense to check is a conflict, not a free pass
	}
	if err != nil || len(instances) == 0 {
		return false
	}

	_, name := pathutil.Split(principalURI)
	home, err := p.server.Tree.NodeForPath(ctx, "calendars/"+name)
	if err != nil {
		return false
	}
	coll, ok := home.(dav.Collection)
	if !ok {
		return false
	}
	children, err := coll.Children(ctx)
	if err != nil {
		return false
	}
	var payloads [][]byte
	for _, child := range children {
		calNode, isCal := child.(*Calendar)
		if !isCal || calNode.transparent() {
			continue
		}
		// The backend prefilter (occurrence bounds) keeps a room with years
		// of past bookings from being loaded and expanded on every request.
		objs, err := calNode.QueryObjects(ctx, "VEVENT", anchor, horizonEnd)
		if err != nil {
			continue
		}
		for _, obj := range objs {
			if od, err := ical.Denormalize(obj.Data()); err == nil && od.UID == d.UID {
				continue // rescheduling the same booking is not a conflict
			}
			payloads = append(payloads, obj.Data())
		}
	}
	if len(payloads) == 0 {
		return false
	}
	// The room's busy time once over the horizon, then intersect.
	busy, err := ical.BusyPeriods(payloads, anchor, horizonEnd, time.UTC)
	if err != nil {
		return false
	}
	for _, inst := range instances {
		for _, b := range busy {
			if b.Start.Before(inst.End) && b.End.After(inst.Start) {
				return true
			}
		}
	}
	return false
}

// setAttendeePartStat sets PARTSTAT (and clears RSVP) on every ATTENDEE
// matching the calendar-user address across the object's components.
func setAttendeePartStat(cal *goical.Calendar, address, partStat string) {
	for _, comp := range cal.Children {
		if comp.Name == goical.CompTimezone {
			continue
		}
		atts := comp.Props["ATTENDEE"]
		for i := range atts {
			if !strings.EqualFold(atts[i].Value, address) {
				continue
			}
			if atts[i].Params == nil {
				atts[i].Params = make(goical.Params)
			}
			atts[i].Params.Set("PARTSTAT", partStat)
			atts[i].Params.Del("RSVP")
		}
	}
}

// applyScheduleStatus writes each message's delivery status onto the
// matching ATTENDEE (or ORGANIZER for replies) of the stored object.
func applyScheduleStatus(cal *goical.Calendar, messages []*ical.Message) {
	for _, msg := range messages {
		if msg.ScheduleStatus == "" {
			continue
		}
		code := msg.ScheduleStatusCode()
		target := "ATTENDEE"
		if msg.Method == "REPLY" {
			target = "ORGANIZER"
		}
		for _, comp := range cal.Children {
			if comp.Name != goical.CompEvent {
				continue
			}
			props := comp.Props.Values(target)
			for i := range props {
				if strings.EqualFold(props[i].Value, msg.Recipient) {
					if props[i].Params == nil {
						props[i].Params = goical.Params{}
					}
					props[i].Params.Set("SCHEDULE-STATUS", code)
				}
			}
			if len(props) > 0 {
				comp.Props[target] = props
			}
		}
	}
}

func randomToken() string {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		panic(err)
	}
	return hex.EncodeToString(buf)
}
