// Calendar-object write validation (PUT interception) and RFC 5995 Add-Member.

package caldav

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	goical "github.com/emersion/go-ical"

	"github.com/migadu/calendsd/internal/caldav/ical"
	"github.com/migadu/calendsd/internal/dav"
	davxml "github.com/migadu/calendsd/internal/dav/xml"
	"github.com/migadu/calendsd/internal/pathutil"
	"github.com/migadu/calendsd/internal/quota"
)

// InterceptWrite implements dav.WriteInterceptor for calendar-object PUTs: a
// jCal (RFC 7265) body is converted to iCalendar, and the object's component
// type is checked against the calendar's supported-calendar-component-set.
// Runs before the scheduling broker (registration order), so downstream sees
// validated iCalendar.
func (p *Plugin) InterceptWrite(r *http.Request, path string, data []byte, isNew bool) ([]byte, error) {
	calNode, name, isCal := p.calendarOf(r.Context(), path)
	if !isCal {
		return data, nil // not a calendar object write; leave it to other handlers
	}
	return p.validateObject(r.Context(), calNode, name, data, objectWrite{rewrite: true})
}

// ValidateCopy implements dav.CopyValidator: a COPY or MOVE of a file into a
// calendar stores a calendar object there. Without this the copy went
// straight to the backend, and what a PUT refuses because of the calendar
// it is aimed at (a VTODO in an events-only calendar, a second object with
// the same UID) could be copied in instead.
//
// What is checked is the fit with the destination, not the object's own
// form. The bytes are an object this server already stores, possibly from
// before PUT became as strict as it is (several UIDs, a METHOD, more
// attendees than the cap); refusing it here would leave its owner unable to
// move an old event to another calendar without rewriting it.
//
// The scheduling plugin is deliberately not consulted: copying or moving an
// event must not send invitations.
func (p *Plugin) ValidateCopy(r *http.Request, destination string, data []byte) error {
	calNode, name, isCal := p.calendarOf(r.Context(), destination)
	if !isCal {
		return nil
	}
	write := objectWrite{stored: true}
	var moved quota.Transfer
	// A MOVE takes the source away, so the source holding the UID in the
	// destination's own calendar is not a second object with it. (Renaming
	// inside a calendar is refused later, by the node.)
	if r.Method == "MOVE" {
		write.moved = true
		if source, err := p.server.Path(r); err == nil {
			sourceParent, sourceName := pathutil.Split(source)
			if destParent, _ := pathutil.Split(destination); sourceParent == destParent {
				write.leaving = sourceName
			}
			moved = p.transferFrom(r.Context(), sourceParent, int64(len(data)))
		}
	}
	if _, err := p.validateObject(r.Context(), calNode, name, data, write); err != nil {
		return err
	}
	if !p.Quota.Active() {
		return nil
	}
	// The quota is asked here, before the destination is removed to make
	// way: storage would refuse the copy just the same, but only after an
	// overwritten object was gone. What the copy overwrites is counted out,
	// since it will be gone by the time the copy is stored.
	return p.Quota.CheckAddObject(r.Context(),
		quota.Collection{Kind: quota.Calendars, ID: calNode.Info.ID.Calendar}, int64(len(data)), moved,
		storedSize(r.Context(), calNode, name, objectWrite{}))
}

// transferFrom describes the object a MOVE takes out of the calendar at
// sourceParent, and records it on the request for storage to find when it
// stores the object at the destination. Moving between two calendars of
// one owner leaves their total as it was, and an owner at their quota must
// still be able to do it; the total is held against the move only when the
// object changes owners (into or out of a shared calendar). The zero value
// when the source is not a calendar or its owner cannot be told.
func (p *Plugin) transferFrom(ctx context.Context, sourceParent string, size int64) quota.Transfer {
	node, err := p.server.Tree.NodeForPath(ctx, sourceParent)
	if err != nil {
		return quota.Transfer{}
	}
	source, isCal := node.(*Calendar)
	if !isCal {
		return quota.Transfer{}
	}
	owner, err := p.Quota.Owner(ctx, quota.Collection{Kind: quota.Calendars, ID: source.Info.ID.Calendar})
	if err != nil || owner == "" {
		return quota.Transfer{}
	}
	moved := quota.Transfer{Owner: owner, Bytes: size}
	dav.SetRequestValue(ctx, quota.TransferKey{}, moved)
	return moved
}

// calendarOf resolves the calendar that path names an object of.
func (p *Plugin) calendarOf(ctx context.Context, path string) (*Calendar, string, bool) {
	parentPath, name := pathutil.Split(path)
	parent, err := p.server.Tree.NodeForPath(ctx, parentPath)
	if err != nil {
		return nil, "", false
	}
	calNode, isCal := parent.(*Calendar)
	return calNode, name, isCal
}

// objectWrite says how validateObject is being used.
type objectWrite struct {
	// rewrite allows the stored form to differ from the body: jCal is
	// converted and missing VTIMEZONEs are attached. A PUT sets it; a copy
	// stores the source's bytes as they are.
	rewrite bool
	// leaving names an object of the same calendar that this write removes
	// (the source of a MOVE), which therefore does not conflict with it.
	leaving string
	// stored marks bytes that are an object the server already holds (the
	// source of a COPY or MOVE): the rules about an object's own form are
	// not applied to it again, only its fit with this calendar.
	stored bool
	// moved marks the source of a MOVE: the object is not new to the
	// server and does not grow by changing calendars, so one stored before
	// the size limit existed may still be moved.
	moved bool
}

// maxObjectNameLength and maxUIDLength are the widths of the columns an
// object's name and UID are stored in. A longer value used to reach the
// database and come back as its length error, a 500.
const (
	maxObjectNameLength = 200
	maxUIDLength        = 200
)

// validateObject checks data as the calendar object name of calNode and
// returns the bytes to store.
func (p *Plugin) validateObject(ctx context.Context, calNode *Calendar, name string, data []byte, write objectWrite) ([]byte, error) {
	// Checked on the body as sent, before any parsing.
	if max := p.Quota.Limits().MaxEventBytes; max > 0 && int64(len(data)) > max && !write.moved {
		if quota.ObjectTooLarge(int64(len(data)), storedSize(ctx, calNode, name, write), max) {
			e := dav.ErrForbidden("The calendar object exceeds the maximum resource size of %d bytes", max)
			e.Precondition = []xml.Name{{Space: davxml.NSCalDAV, Local: "max-resource-size"}}
			return nil, e
		}
	}
	if len(name) > maxObjectNameLength {
		return nil, dav.ErrForbidden("The name of a calendar object may be at most %d bytes long", maxObjectNameLength)
	}

	// A PUT body becomes UTF-8 before anything reads it (dav.EnsureUTF8). A
	// copy is of bytes the server already stores.
	if write.rewrite {
		converted, err := dav.EnsureUTF8(data)
		if err != nil {
			return nil, invalidCalendarData("Invalid iCalendar data: %s", err)
		}
		data = converted
	}

	// jCal → iCalendar. Malformed jCal is rejected rather than stored raw.
	if write.rewrite && ical.IsJCal(data) {
		decoded, err := ical.DecodeJCal(data)
		if err != nil {
			return nil, dav.ErrBadRequest("Invalid jCal request body: %s", err)
		}
		data = ical.EncodeLenient(decoded)
	}

	// A body that will not parse as iCalendar is rejected up front rather
	// than handed to the backend, which would surface the failure as an
	// opaque 500.
	cal, err := ical.Decode(data)
	if err != nil {
		return nil, dav.ErrUnsupportedMediaType(
			"This resource only supports valid iCalendar 2.0 data. Parse error: %s", err)
	}
	compType := ical.ComponentType(cal)
	if compType == "" {
		return nil, invalidComponentType("iCalendar object must contain a VEVENT, VTODO or VJOURNAL component")
	}
	if allowed := calNode.SupportedComponents(); !slices.Contains(allowed, compType) {
		return nil, invalidComponentType(fmt.Sprintf(
			"This calendar only supports %s; the object is a %s", strings.Join(allowed, ", "), compType))
	}
	var uid string
	if write.stored {
		uid = firstUID(cal)
	} else if uid, err = objectResourceUID(cal, compType); err != nil {
		return nil, err
	}
	// RFC 5545 §3.6.5: every TZID used needs a VTIMEZONE. Clients (calweb
	// among them) send bare IANA names; attach a definition generated from the
	// same zone data expansion uses (docs/dst-recurring-events.md §5). A zone
	// whose future rule can't be written faithfully rejects the PUT rather
	// than store an approximation.
	if write.rewrite && p.AddVTimezones {
		withTZ, err := ical.AddMissingVTimezones(data, cal)
		if err != nil {
			return nil, invalidCalendarData("Cannot attach a time zone definition: %s", err)
		}
		data = withTZ
	}
	// The backend denormalizes every stored object (first/last occurrence,
	// recurrence bounds). Run that here so data which parses structurally but
	// is semantically invalid — a malformed DURATION, date, or RRULE — fails
	// as a 400 carrying the CalDAV valid-calendar-data precondition instead of
	// an opaque backend 500 leaking an internal error string.
	if _, err := ical.Denormalize(data); err != nil {
		return nil, invalidCalendarData("Invalid iCalendar data: %s", err)
	}
	if uid != "" {
		if err := checkUIDConflict(ctx, calNode, name, uid, write.leaving); err != nil {
			return nil, err
		}
	}
	return data, nil
}

// storedSize is the size of the object a PUT of name replaces, zero when
// there is none. Only an oversized body asks: an object that was already
// over the limit when the limit arrived may be saved again as long as it
// does not grow. A copy replaces nothing it could inherit a size from; the
// object at its destination is a different one.
func storedSize(ctx context.Context, calNode *Calendar, name string, write objectWrite) int64 {
	if write.stored {
		return 0
	}
	existing, err := calNode.Child(ctx, name)
	if err != nil {
		return 0
	}
	obj, isObj := existing.(*CalendarObject)
	if !isObj {
		return 0
	}
	// The stored size is the payload's length; an in-memory backend does
	// not record one.
	if raw, err := obj.data(); err == nil && int64(len(raw)) > obj.obj.Size {
		return int64(len(raw))
	}
	return obj.obj.Size
}

// firstUID is the UID an object is indexed under: its first component's.
func firstUID(cal *goical.Calendar) string {
	for _, child := range cal.Children {
		if child.Name == goical.CompTimezone {
			continue
		}
		if prop := child.Props.Get(goical.PropUID); prop != nil {
			return prop.Value
		}
		return ""
	}
	return ""
}

// objectResourceUID enforces what RFC 4791 §4.1 requires of a calendar
// object resource beyond parsing, and returns its UID:
//
//   - one component type. Only the first component used to be checked
//     against the calendar's supported set, so a VTODO behind a VEVENT got
//     into an events-only calendar.
//   - one UID, present on every component. The object is indexed under a
//     single UID (the first component's); a second one could not be found
//     again, and scheduling looks objects up by UID.
//   - no METHOD. That marks an iTIP message, which belongs in the inbox or
//     outbox, not in a calendar.
//
// VTIMEZONE components are definitions, not part of the object's identity.
func objectResourceUID(cal *goical.Calendar, compType string) (string, error) {
	if cal.Props.Get(goical.PropMethod) != nil {
		return "", invalidObjectResource("A calendar object must not have a METHOD property")
	}
	uid, haveUID := "", false
	for _, child := range cal.Children {
		if child.Name == goical.CompTimezone {
			continue
		}
		if child.Name != compType {
			return "", invalidObjectResource(
				"A calendar object must not mix component types; this one has %s and %s", compType, child.Name)
		}
		prop := child.Props.Get(goical.PropUID)
		if prop == nil || prop.Value == "" {
			return "", invalidObjectResource("Every %s of a calendar object needs a UID", compType)
		}
		if haveUID && prop.Value != uid {
			return "", invalidObjectResource("The components of a calendar object must share one UID")
		}
		uid, haveUID = prop.Value, true
	}
	if len(uid) > maxUIDLength {
		return "", invalidObjectResource("The UID of a calendar object may be at most %d bytes long", maxUIDLength)
	}
	return uid, nil
}

// checkUIDConflict refuses an object whose UID another object of the calendar
// already has (RFC 4791 §5.3.2.1, no-uid-conflict). Nothing in the schema
// stops two names from sharing a UID, and a lookup by UID then finds only
// one of them, so scheduling updates one copy and the client shows both.
//
// Writing over the object that holds the UID is fine, and so is an update
// that leaves an object's UID as it was: calendars written before this rule
// may hold duplicates, and their owners must still be able to edit them.
func checkUIDConflict(ctx context.Context, calNode *Calendar, name, uid, leaving string) error {
	holder, err := calNode.ObjectByUID(ctx, uid)
	if err != nil {
		return err
	}
	if holder == nil || holder.Name() == name || (leaving != "" && holder.Name() == leaving) {
		return nil
	}
	if existing, err := calNode.Child(ctx, name); err == nil {
		if obj, isObj := existing.(*CalendarObject); isObj {
			if raw, err := obj.data(); err == nil {
				if d, err := ical.Denormalize(raw); err == nil && d.UID == uid {
					return nil
				}
			}
		}
	}
	return UIDConflictError()
}

// UIDConflictError is the 403 with the no-uid-conflict precondition. The
// storage backend answers it too, when a concurrent write got the UID in
// first.
func UIDConflictError() error {
	e := dav.ErrForbidden("Another object in this calendar already has this UID")
	e.Precondition = []xml.Name{{Space: davxml.NSCalDAV, Local: "no-uid-conflict"}}
	return e
}

// invalidObjectResource reports iCalendar that is valid in itself but not a
// calendar object resource, as a 403 carrying the RFC 4791
// {CALDAV:}valid-calendar-object-resource precondition.
func invalidObjectResource(format string, args ...any) error {
	e := dav.ErrForbidden(format, args...)
	e.Precondition = []xml.Name{{Space: davxml.NSCalDAV, Local: "valid-calendar-object-resource"}}
	return e
}

// invalidCalendarData reports iCalendar that parses but is not usable (bad
// durations, dates, or recurrence rules) as a 400 carrying the RFC 4791
// {CALDAV:}valid-calendar-data precondition, rather than leaking an internal
// error as a 500.
func invalidCalendarData(format string, args ...any) error {
	e := dav.ErrBadRequest(format, args...)
	e.Precondition = []xml.Name{{Space: davxml.NSCalDAV, Local: "valid-calendar-data"}}
	return e
}

// invalidComponentType is a 403 carrying the InvalidComponentType exception
// name, which clients see in the error body.
func invalidComponentType(msg string) error {
	return &dav.Error{
		Status:    http.StatusForbidden,
		Exception: "InvalidComponentType",
		Message:   msg,
	}
}

// addMemberSegment is the trailing path segment RFC 5995 Add-Member POSTs
// target (Calendar Server's convention).
const addMemberSegment = ";add-member"

// handleAddMember implements RFC 5995: a POST to "<calendar>/;add-member"
// stores the body as a new calendar object under a server-assigned name and
// returns 201 with its Location. Non-add-member POSTs (the scheduling outbox)
// fall through to the next plugin.
func (p *Plugin) handleAddMember(w http.ResponseWriter, r *http.Request) (bool, error) {
	path, err := p.server.Path(r)
	if err != nil {
		return false, nil
	}
	if !strings.HasSuffix(path, "/"+addMemberSegment) {
		return false, nil
	}
	calPath := strings.TrimSuffix(path, "/"+addMemberSegment)
	node, err := p.server.Tree.NodeForPath(r.Context(), calPath)
	if err != nil {
		return true, err
	}
	cal, isCal := node.(*Calendar)
	if !isCal {
		return true, dav.ErrForbidden("Add-Member is only supported on calendar collections")
	}
	// Add-Member creates a new object in the calendar, so it requires the same
	// {DAV:}bind privilege a PUT-create is gated by. POST is not covered by the
	// ACL beforeMethod table, so enforce it here — otherwise Add-Member is a
	// write-authorization bypass (any authenticated user writing into another
	// principal's calendar).
	checker, err := RequirePrivilegeChecker(p.server)
	if err != nil {
		return true, err
	}
	if err := checker.CheckPrivileges(r.Context(), calPath, "{DAV:}bind"); err != nil {
		return true, err
	}

	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return true, err
	}
	name := randomToken() + ".ics"
	targetPath := calPath + "/" + name

	// Run the same write-interceptor chain a PUT would (validation +
	// scheduling), so an Add-Member POST is not a validation bypass.
	sent := raw
	for wi := range dav.Hooks[dav.WriteInterceptor](p.server) {
		raw, err = wi.InterceptWrite(r, targetPath, raw, true)
		if err != nil {
			return true, err
		}
	}
	etag, err := cal.CreateFile(r.Context(), name, bytes.NewReader(raw))
	if err != nil {
		return true, err
	}
	for hook := range dav.Hooks[dav.AfterWriteHook](p.server) {
		hook.AfterWrite(r, targetPath)
	}
	// As for a PUT (RFC 4791 §5.3.4): what is stored is not what was sent,
	// and the after-write hooks may have written it once more (scheduling
	// records its outcome on the object), so no tag is offered for it.
	if !bytes.Equal(sent, raw) {
		etag = ""
	}

	h := w.Header()
	h.Set("Location", p.server.Href(targetPath))
	if etag != "" {
		h.Set("ETag", etag)
	}
	h.Set("Content-Length", "0")
	w.WriteHeader(http.StatusCreated)
	return true, nil
}
