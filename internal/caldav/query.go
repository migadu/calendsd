package caldav

import (
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"strings"
	"time"

	goical "github.com/emersion/go-ical"

	"github.com/migadu/calendsd/internal/caldav/ical"
	"github.com/migadu/calendsd/internal/dav"
)

// maxFilterDepth caps element nesting in a REPORT filter body. Real CalDAV
// filters nest a handful of levels (VCALENDAR > VEVENT > VALARM); this bound is
// generous while stopping a deeply-nested body from exhausting the stack when
// xml.Unmarshal and the recursive filter walk recurse per level.
const maxFilterDepth = 100

// checkXMLNestingDepth rejects XML whose element nesting exceeds max. It scans
// tokens iteratively so the check itself cannot stack-overflow, and runs before
// the recursive struct unmarshal.
func checkXMLNestingDepth(body []byte, max int) error {
	dec := xml.NewDecoder(bytes.NewReader(body))
	depth := 0
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return nil // let the real parser report malformed XML
		}
		switch tok.(type) {
		case xml.StartElement:
			depth++
			if depth > max {
				return dav.ErrBadRequest("request body XML nesting exceeds %d levels", max)
			}
		case xml.EndElement:
			depth--
		}
	}
}

// Filter trees mirror RFC 4791 §9.7.

// CompFilter matches a component by name, sub-filters, or time range.
type CompFilter struct {
	Name         string
	IsNotDefined bool
	TimeRange    *TimeRange
	CompFilters  []CompFilter
	PropFilters  []PropFilter
}

// PropFilter matches a property.
type PropFilter struct {
	Name         string
	IsNotDefined bool
	TimeRange    *TimeRange
	ParamFilters []ParamFilter
	TextMatch    *TextMatch
}

// ParamFilter matches a property parameter.
type ParamFilter struct {
	Name         string
	IsNotDefined bool
	TextMatch    *TextMatch
}

// TextMatch is a collation-aware substring match.
type TextMatch struct {
	Collation string
	Negate    bool
	Value     string
}

// TimeRange bounds a filter; zero times are unbounded.
type TimeRange struct {
	Start, End time.Time
}

// queryXML parses the calendar-query request body.
type queryXML struct {
	XMLName xml.Name `xml:"urn:ietf:params:xml:ns:caldav calendar-query"`
	Prop    *struct {
		Names []reqProp `xml:",any"`
	} `xml:"DAV: prop"`
	Filter struct {
		CompFilters []compFilterXML `xml:"comp-filter"`
	} `xml:"filter"`
}

type reqProp struct {
	XMLName xml.Name
	// Expand and ContentType are only meaningful inside calendar-data.
	Expand      *expandXML `xml:"expand"`
	ContentType string     `xml:"content-type,attr"`
}

type expandXML struct {
	Start string `xml:"start,attr"`
	End   string `xml:"end,attr"`
}

type compFilterXML struct {
	Name         string          `xml:"name,attr"`
	IsNotDefined *struct{}       `xml:"is-not-defined"`
	TimeRange    *timeRangeXML   `xml:"time-range"`
	CompFilters  []compFilterXML `xml:"comp-filter"`
	PropFilters  []propFilterXML `xml:"prop-filter"`
}

type propFilterXML struct {
	Name         string           `xml:"name,attr"`
	IsNotDefined *struct{}        `xml:"is-not-defined"`
	TimeRange    *timeRangeXML    `xml:"time-range"`
	ParamFilters []paramFilterXML `xml:"param-filter"`
	TextMatch    *textMatchXML    `xml:"text-match"`
}

type paramFilterXML struct {
	Name         string        `xml:"name,attr"`
	IsNotDefined *struct{}     `xml:"is-not-defined"`
	TextMatch    *textMatchXML `xml:"text-match"`
}

type textMatchXML struct {
	Collation string `xml:"collation,attr"`
	Negate    string `xml:"negate-condition,attr"`
	Value     string `xml:",chardata"`
}

type timeRangeXML struct {
	Start string `xml:"start,attr"`
	End   string `xml:"end,attr"`
}

// CalendarQuery is a parsed calendar-query REPORT.
type CalendarQuery struct {
	// Props are the requested property names.
	Props []xml.Name
	// Expand, when set, expands recurrences in calendar-data.
	Expand *TimeRange
	// JSON requests calendar-data as jCal.
	JSON bool
	// Filter is the root filter (name VCALENDAR).
	Filter CompFilter
}

// prefilterHints returns the top-level component type and time range the backend
// can prefilter candidates on, or "" / zero times when there is no single
// unambiguous constraint. A nested or is-not-defined filter yields no hint, so
// the backend returns a superset and the validator decides.
func (q *CalendarQuery) prefilterHints() (componentType string, start, end time.Time) {
	if len(q.Filter.CompFilters) != 1 {
		return "", time.Time{}, time.Time{}
	}
	inner := q.Filter.CompFilters[0]
	if inner.IsNotDefined {
		return "", time.Time{}, time.Time{}
	}
	componentType = inner.Name
	if inner.TimeRange != nil {
		start, end = inner.TimeRange.Start, inner.TimeRange.End
	}
	return componentType, start, end
}

// ParseCalendarQuery parses a calendar-query REPORT body.
func ParseCalendarQuery(body []byte) (*CalendarQuery, error) {
	if err := checkXMLNestingDepth(body, maxFilterDepth); err != nil {
		return nil, err
	}
	var q queryXML
	if err := xml.NewDecoder(bytes.NewReader(body)).Decode(&q); err != nil {
		return nil, err
	}
	if len(q.Filter.CompFilters) != 1 {
		return nil, errors.New("the {urn:ietf:params:xml:ns:caldav}filter element must have exactly one comp-filter")
	}
	filter, err := convertCompFilter(q.Filter.CompFilters[0])
	if err != nil {
		return nil, err
	}
	out := &CalendarQuery{Filter: filter}
	if q.Prop != nil {
		for _, p := range q.Prop.Names {
			out.Props = append(out.Props, p.XMLName)
			if p.XMLName.Local == "calendar-data" {
				if p.Expand != nil {
					tr, err := parseExpandRange(p.Expand)
					if err != nil {
						return nil, err
					}
					out.Expand = tr
				}
				out.JSON = p.ContentType == "application/calendar+json"
			}
		}
	}
	return out, nil
}

// multigetXML parses the calendar-multiget request body.
type multigetXML struct {
	XMLName xml.Name `xml:"urn:ietf:params:xml:ns:caldav calendar-multiget"`
	Prop    *struct {
		Names []reqProp `xml:",any"`
	} `xml:"DAV: prop"`
	Hrefs []string `xml:"DAV: href"`
}

// CalendarMultiget is a parsed calendar-multiget REPORT.
type CalendarMultiget struct {
	Props  []xml.Name
	Expand *TimeRange
	JSON   bool
	Hrefs  []string
}

// ParseCalendarMultiget parses a calendar-multiget REPORT body.
func ParseCalendarMultiget(body []byte) (*CalendarMultiget, error) {
	if err := checkXMLNestingDepth(body, maxFilterDepth); err != nil {
		return nil, err
	}
	var q multigetXML
	if err := xml.NewDecoder(bytes.NewReader(body)).Decode(&q); err != nil {
		return nil, err
	}
	out := &CalendarMultiget{Hrefs: q.Hrefs}
	if q.Prop != nil {
		for _, p := range q.Prop.Names {
			out.Props = append(out.Props, p.XMLName)
			if p.XMLName.Local == "calendar-data" {
				if p.Expand != nil {
					tr, err := parseExpandRange(p.Expand)
					if err != nil {
						return nil, err
					}
					out.Expand = tr
				}
				out.JSON = p.ContentType == "application/calendar+json"
			}
		}
	}
	return out, nil
}

func parseExpandRange(e *expandXML) (*TimeRange, error) {
	start, err := parseICalTime(e.Start)
	if err != nil {
		return nil, dav.ErrBadRequest("The 'start' attribute of the expand element is invalid")
	}
	end, err := parseICalTime(e.End)
	if err != nil {
		return nil, dav.ErrBadRequest("The 'end' attribute of the expand element is invalid")
	}
	if start.IsZero() || end.IsZero() || !end.After(start) {
		return nil, dav.ErrBadRequest("The 'start' attribute must come before the 'end' attribute in the expand element")
	}
	if err := checkExpandSpan(start, end); err != nil {
		return nil, err
	}
	return &TimeRange{Start: start, End: end}, nil
}

// maxExpandSpanDays bounds the window of a calendar-data <expand>, in a
// calendar-query or a multiget. Expansion copies a recurring event once per
// occurrence in the window, and the window is client-chosen: a single 20 KB
// daily event expanded over twenty years is a 77 MB response. 366 days is
// the free-busy bound (maxFreeBusySpanDays) and leaves room for the widest
// view a client draws, a year; the bundled web client asks for six weeks at
// most. A wider window is refused rather than truncated, for the same
// reason as free-busy: a truncated answer looks complete.
const maxExpandSpanDays = 366

// checkExpandSpan refuses an expansion window wider than maxExpandSpanDays.
func checkExpandSpan(start, end time.Time) error {
	if end.Sub(start) > maxExpandSpanDays*24*time.Hour {
		return dav.ErrForbidden("Recurrences can be expanded over at most %d days at a time", maxExpandSpanDays)
	}
	return nil
}

func parseICalTime(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	return time.Parse("20060102T150405Z", s)
}

func convertCompFilter(in compFilterXML) (CompFilter, error) {
	out := CompFilter{Name: in.Name, IsNotDefined: in.IsNotDefined != nil}
	tr, err := convertTimeRange(in.TimeRange)
	if err != nil {
		return out, err
	}
	out.TimeRange = tr
	for _, cf := range in.CompFilters {
		converted, err := convertCompFilter(cf)
		if err != nil {
			return out, err
		}
		out.CompFilters = append(out.CompFilters, converted)
	}
	for _, pf := range in.PropFilters {
		converted, err := convertPropFilter(pf)
		if err != nil {
			return out, err
		}
		out.PropFilters = append(out.PropFilters, converted)
	}
	return out, nil
}

func convertPropFilter(in propFilterXML) (PropFilter, error) {
	out := PropFilter{Name: in.Name, IsNotDefined: in.IsNotDefined != nil}
	tr, err := convertTimeRange(in.TimeRange)
	if err != nil {
		return out, err
	}
	out.TimeRange = tr
	for _, pf := range in.ParamFilters {
		pfilter, err := convertParamFilter(pf)
		if err != nil {
			return out, err
		}
		out.ParamFilters = append(out.ParamFilters, pfilter)
	}
	tm, err := convertTextMatch(in.TextMatch)
	if err != nil {
		return out, err
	}
	out.TextMatch = tm
	return out, nil
}

func convertParamFilter(in paramFilterXML) (ParamFilter, error) {
	tm, err := convertTextMatch(in.TextMatch)
	if err != nil {
		return ParamFilter{}, err
	}
	return ParamFilter{
		Name:         in.Name,
		IsNotDefined: in.IsNotDefined != nil,
		TextMatch:    tm,
	}, nil
}

func convertTextMatch(in *textMatchXML) (*TextMatch, error) {
	if in == nil {
		return nil, nil
	}
	collation := in.Collation
	if collation == "" {
		collation = "i;ascii-casemap"
	}
	switch collation {
	case "i;octet", "i;ascii-casemap", "i;unicode-casemap":
	default:
		return nil, dav.ErrBadRequest("Collation type: %s is not supported", collation)
	}
	return &TextMatch{
		Collation: collation,
		Negate:    in.Negate == "yes",
		Value:     in.Value,
	}, nil
}

// timeRangeableProps are the date properties that allow time-range
// filters.
var timeRangeableProps = map[string]bool{
	"COMPLETED": true, "CREATED": true, "DTEND": true, "DTSTAMP": true,
	"DTSTART": true, "DUE": true, "LAST-MODIFIED": true,
}

// convertTimeRange rejects malformed time attributes (a bad value must be a
// 400, not a silently unbounded filter).
func convertTimeRange(in *timeRangeXML) (*TimeRange, error) {
	if in == nil {
		return nil, nil
	}
	start, err := parseICalTime(in.Start)
	if err != nil {
		return nil, dav.ErrBadRequest("The 'start' attribute of the time-range element is invalid: %s", in.Start)
	}
	end, err := parseICalTime(in.End)
	if err != nil {
		return nil, dav.ErrBadRequest("The 'end' attribute of the time-range element is invalid: %s", in.End)
	}
	// Reject an inverted range (only when both bounds are given) at parse
	// time; an open-ended range is still allowed.
	if !start.IsZero() && !end.IsZero() && !end.After(start) {
		return nil, dav.ErrBadRequest("The end-date must be larger than the start-date")
	}
	return &TimeRange{Start: start, End: end}, nil
}

// bounds applies the defaults for open-ended ranges.
func (tr *TimeRange) bounds() (time.Time, time.Time) {
	start, end := tr.Start, tr.End
	if start.IsZero() {
		start = time.Date(1900, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	if end.IsZero() {
		end = time.Date(3000, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	return start, end
}

// Validator checks calendar objects against a filter tree. loc resolves
// floating times.
type Validator struct {
	Loc *time.Location
	// cal is the object being validated (recurring-VALARM checks need
	// access to overridden sibling instances).
	cal *goical.Calendar
}

// Validate reports whether the calendar object matches the root filter.
func (v *Validator) Validate(cal *goical.Calendar, filter CompFilter) (bool, error) {
	if cal.Name != filter.Name {
		return false, nil
	}
	// Outlook TZIDs ("W. Europe Standard Time") are not IANA names; map them
	// first, as expansion and free-busy do, or every time-range test on such
	// an event fails. cal is the caller's own decoded copy.
	ical.ResolveNonIANATZIDs(cal)
	v.cal = cal
	return v.validateComponent(cal.Component, filter.CompFilters, filter.PropFilters)
}

func (v *Validator) loc() *time.Location {
	if v.Loc != nil {
		return v.Loc
	}
	return time.UTC
}

func (v *Validator) validateComponent(parent *goical.Component, compFilters []CompFilter, propFilters []PropFilter) (bool, error) {
	ok, err := v.validateCompFilters(parent, compFilters)
	if err != nil || !ok {
		return false, err
	}
	return v.validatePropFilters(parent, propFilters)
}

func childrenNamed(parent *goical.Component, name string) []*goical.Component {
	var out []*goical.Component
	for _, c := range parent.Children {
		if c.Name == name {
			out = append(out, c)
		}
	}
	return out
}

func (v *Validator) validateCompFilters(parent *goical.Component, filters []CompFilter) (bool, error) {
nextFilter:
	for _, filter := range filters {
		children := childrenNamed(parent, filter.Name)
		if filter.IsNotDefined {
			if len(children) > 0 {
				return false, nil
			}
			continue
		}
		if len(children) == 0 {
			return false, nil
		}

		if filter.TimeRange != nil {
			start, end := filter.TimeRange.bounds()
			for _, sub := range children {
				in, err := v.componentInTimeRange(sub, parent, start, end)
				if err != nil {
					return false, err
				}
				if in {
					continue nextFilter
				}
			}
			return false, nil
		}

		if len(filter.CompFilters) == 0 && len(filter.PropFilters) == 0 {
			continue
		}
		for _, sub := range children {
			ok, err := v.validateComponent(sub, filter.CompFilters, filter.PropFilters)
			if err != nil {
				return false, err
			}
			if ok {
				continue nextFilter
			}
		}
		return false, nil
	}
	return true, nil
}

func (v *Validator) validatePropFilters(parent *goical.Component, filters []PropFilter) (bool, error) {
nextFilter:
	for _, filter := range filters {
		props := parent.Props.Values(filter.Name)
		if filter.IsNotDefined {
			if len(props) > 0 {
				return false, nil
			}
			continue
		}
		if len(props) == 0 {
			return false, nil
		}

		if filter.TimeRange != nil {
			// Property time-ranges are restricted to the date properties
			// and match with an inclusive end (start <= dt <= end).
			if !timeRangeableProps[filter.Name] {
				return false, dav.ErrBadRequest("You cannot create a time-range filter on a %s component", filter.Name)
			}
			start, end := filter.TimeRange.bounds()
			for _, prop := range props {
				t, err := prop.DateTime(v.loc())
				if err != nil {
					continue
				}
				if !start.After(t) && !end.Before(t) {
					continue nextFilter
				}
			}
			return false, nil
		}

		if len(filter.ParamFilters) == 0 && filter.TextMatch == nil {
			continue
		}
		for _, prop := range props {
			ok, err := v.validateParamFilters(&prop, filter.ParamFilters)
			if err != nil {
				return false, err
			}
			if ok && (filter.TextMatch == nil || matchText(prop.Value, filter.TextMatch)) {
				continue nextFilter
			}
		}
		return false, nil
	}
	return true, nil
}

func (v *Validator) validateParamFilters(prop *goical.Prop, filters []ParamFilter) (bool, error) {
nextFilter:
	for _, filter := range filters {
		values := prop.Params.Values(filter.Name)
		if filter.IsNotDefined {
			if len(values) > 0 {
				return false, nil
			}
			continue
		}
		if len(values) == 0 {
			return false, nil
		}
		if filter.TextMatch == nil {
			continue
		}
		for _, value := range values {
			if matchText(value, filter.TextMatch) {
				continue nextFilter
			}
		}
		return false, nil
	}
	return true, nil
}

// matchText implements text-match for the two mandatory collations (both
// effectively case-insensitive substring matching; octet is case-sensitive).
func matchText(haystack string, tm *TextMatch) bool {
	// Fold per collation:
	// i;ascii-casemap uppercases ASCII a-z only, i;unicode-casemap uppercases
	// with full Unicode, i;octet is byte-exact. CalDAV text-match has no
	// match-type, so the comparison is always "contains".
	matched := strings.Contains(foldCollation(haystack, tm.Collation), foldCollation(tm.Value, tm.Collation))
	return tm.Negate != matched
}

// foldCollation case-folds s per the RFC 4790 collation.
func foldCollation(s, collation string) string {
	switch collation {
	case "i;octet":
		return s
	case "i;ascii-casemap":
		return strings.Map(func(r rune) rune {
			if r >= 'a' && r <= 'z' {
				return r - ('a' - 'A')
			}
			return r
		}, s)
	default: // i;unicode-casemap
		return strings.ToUpper(s)
	}
}

// componentInTimeRange dispatches per component type.
func (v *Validator) componentInTimeRange(comp, parent *goical.Component, start, end time.Time) (bool, error) {
	switch comp.Name {
	case goical.CompEvent:
		return ical.EventInTimeRangeIn(v.cal, comp, start, end, v.loc())
	case "VALARM":
		if parent.Name == goical.CompEvent && v.cal != nil {
			if ical.IsRecurring(parent) {
				return ical.AlarmsInTimeRangeRecurring(v.cal, parent, start, end, v.loc())
			}
		}
		return ical.AlarmInTimeRange(comp, parent, start, end, v.loc())
	case goical.CompToDo:
		return ical.TodoInTimeRange(comp, start, end, v.loc())
	case "VJOURNAL":
		return ical.JournalInTimeRange(comp, start, end, v.loc())
	default:
		return false, dav.ErrBadRequest("time-range filters are not supported on %s components", comp.Name)
	}
}
