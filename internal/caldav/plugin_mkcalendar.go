// MKCALENDAR handling (RFC 4791 §5.3.1) and its request-body parsing.

package caldav

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/migadu/calendsd/internal/caldav/ical"
	"github.com/migadu/calendsd/internal/dav"
	davxml "github.com/migadu/calendsd/internal/dav/xml"
	"github.com/migadu/calendsd/internal/pathutil"
)

// The widths of the columns a calendar's name and text properties are
// stored in. Postgres refuses a longer value; unchecked, that refusal came
// back from MKCALENDAR as a 500.
const (
	maxCalendarNameLength        = 200
	maxCalendarDisplayNameLength = 100
	maxCalendarColorLength       = 10
	// maxCalendarTimezoneBytes bounds a calendar-timezone value. One zone
	// with its full history is a few KiB; the value is decoded again on
	// every expand, free-busy and export request (review-2026-12 C2).
	maxCalendarTimezoneBytes = 64 << 10
)

// storableComponents are the component types a calendar can be created
// for: the ones calendar objects are stored, queried and exported as. The
// stored set has no room for more than these three.
var storableComponents = []string{"VEVENT", "VTODO", "VJOURNAL"}

var (
	nameDisplayName   = xml.Name{Space: davxml.NSDav, Local: "displayname"}
	nameCalendarColor = xml.Name{Space: "http://apple.com/ns/ical/", Local: "calendar-color"}
	nameCalendarOrder = xml.Name{Space: "http://apple.com/ns/ical/", Local: "calendar-order"}
	nameComponentSet  = xml.Name{Space: davxml.NSCalDAV, Local: "supported-calendar-component-set"}
	nameCalendarTZ    = xml.Name{Space: davxml.NSCalDAV, Local: "calendar-timezone"}
)

// calendarPropProblem says what is wrong with value as the calendar property
// name, or "" when it can be stored. It covers the properties the backend
// keeps in sized or typed columns; removal (nil) is always fine.
func calendarPropProblem(name xml.Name, value any) string {
	var text string
	switch v := value.(type) {
	case nil:
		return ""
	case string:
		text = v
	case []byte:
		text = string(v)
	default:
		return ""
	}
	switch name {
	case nameDisplayName:
		if utf8.RuneCountInString(text) > maxCalendarDisplayNameLength {
			return fmt.Sprintf("The displayname of a calendar may be at most %d characters long", maxCalendarDisplayNameLength)
		}
	case nameCalendarColor:
		if utf8.RuneCountInString(text) > maxCalendarColorLength {
			return fmt.Sprintf("The calendar-color may be at most %d characters long", maxCalendarColorLength)
		}
	case nameCalendarOrder:
		if _, err := strconv.ParseInt(strings.TrimSpace(text), 10, 32); err != nil {
			return "The calendar-order must be a whole number"
		}
	case nameCalendarTZ:
		return calendarTimezoneProblem(text)
	case nameComponentSet:
		names, err := componentSetNames(text)
		if err != nil {
			return "The supported-calendar-component-set could not be read"
		}
		for _, n := range names {
			if !slices.Contains(storableComponents, strings.ToUpper(n)) {
				return fmt.Sprintf("This server stores %s; a calendar cannot be created for %q components",
					strings.Join(storableComponents, ", "), n)
			}
			// Storage reads the set with its own, stricter pattern: an
			// upper-case name in double quotes. A spelling it does not
			// recognise would be dropped without a word and the calendar
			// created with the default set, so it is refused here instead.
			if !strings.Contains(text, `name="`+n+`"`) || n != strings.ToUpper(n) {
				return fmt.Sprintf("Write the component name as name=\"%s\"", strings.ToUpper(n))
			}
		}
	}
	return ""
}

// calendarTimezoneProblem checks a calendar-timezone value: an iCalendar
// object with exactly one VTIMEZONE and nothing else (RFC 4791 §5.2.2), of
// at most maxCalendarTimezoneBytes. An empty value is left alone.
func calendarTimezoneProblem(text string) string {
	if strings.TrimSpace(text) == "" {
		return ""
	}
	if len(text) > maxCalendarTimezoneBytes {
		return fmt.Sprintf("The calendar-timezone may be at most %d bytes long", maxCalendarTimezoneBytes)
	}
	cal, err := ical.Decode([]byte(text))
	if err != nil {
		return "The calendar-timezone is not a valid iCalendar object"
	}
	if len(cal.Children) != 1 || cal.Children[0].Name != "VTIMEZONE" {
		return "The calendar-timezone must hold exactly one VTIMEZONE and nothing else"
	}
	return ""
}

// componentSetNames reads the name attributes of the <comp> elements in a
// supported-calendar-component-set value (the property's inner XML).
func componentSetNames(inner string) ([]string, error) {
	dec := xml.NewDecoder(strings.NewReader("<set>" + inner + "</set>"))
	var names []string
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return names, nil
		}
		if err != nil {
			return nil, err
		}
		if start, isStart := tok.(xml.StartElement); isStart && start.Name.Local == "comp" {
			for _, attr := range start.Attr {
				if attr.Name.Local == "name" {
					names = append(names, attr.Value)
				}
			}
		}
	}
}

// validateNewCalendar checks the name and properties a calendar is about to
// be created with, so that anything the backend cannot store is a 403 for
// the client to read rather than a database error.
func validateNewCalendar(name string, props map[xml.Name]any) error {
	if len(name) > maxCalendarNameLength {
		return dav.ErrForbidden("The name of a calendar may be at most %d bytes long", maxCalendarNameLength)
	}
	for propName, value := range props {
		if problem := calendarPropProblem(propName, value); problem != "" {
			return dav.ErrForbidden("%s", problem)
		}
	}
	return nil
}

// PrePropPatch implements dav.PrePropPatchHook: a calendar property the
// backend could not store is refused before any handler runs, with the 403
// the failed write would have ended in, and without the write.
func (p *Plugin) PrePropPatch(ctx context.Context, path string, node dav.Node, pp *dav.PropPatch) error {
	if _, isCal := node.(*Calendar); !isCal {
		return nil
	}
	for _, name := range []xml.Name{nameDisplayName, nameCalendarColor, nameCalendarOrder, nameCalendarTZ} {
		if value, mutated := pp.Mutation(name); mutated && calendarPropProblem(name, value) != "" {
			pp.SetResultCode([]xml.Name{name}, http.StatusForbidden)
		}
	}
	return nil
}

// mkcalendar creates a calendar collection (RFC 4791 §5.3.1).
func (p *Plugin) mkcalendar(w http.ResponseWriter, r *http.Request) error {
	path, err := p.server.Path(r)
	if err != nil {
		return err
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return err
	}
	// iCal abuses MKCALENDAR to create subscriptions: a resourcetype in
	// the body overrides the default.
	resourceTypes := []xml.Name{
		{Space: davxml.NSDav, Local: "collection"}, nameCalendar,
	}
	props := map[xml.Name]any{}
	if len(body) > 0 {
		types, parsed, err := davxml.ParseMkcalendar(body)
		if err != nil {
			return dav.ErrBadRequest("%s", err)
		}
		if types != nil {
			resourceTypes = types
		}
		props = parsed
	}

	if exists, err := p.server.Tree.NodeExists(r.Context(), path); err != nil {
		return err
	} else if exists {
		return dav.ErrMethodNotAllowed("The resource you tried to create already exists")
	}
	parentPath, name := pathutil.Split(path)
	parent, err := p.server.Tree.NodeForPath(r.Context(), parentPath)
	if err != nil {
		return err
	}
	home, isHome := parent.(*CalendarHome)
	if !isHome {
		return dav.ErrMethodNotAllowed("You can only create calendars inside a calendar home")
	}
	if err := home.CreateExtendedCollection(r.Context(), name, resourceTypes, props); err != nil {
		return err
	}
	w.Header().Set("Content-Length", "0")
	w.WriteHeader(http.StatusCreated)
	return nil
}
