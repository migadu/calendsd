package caldav

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	goical "github.com/emersion/go-ical"

	"github.com/migadu/calendsd/internal/caldav/ical"
	"github.com/migadu/calendsd/internal/dav"
)

// handleExport implements calendar export: GET ?export on a calendar
// streams the merged calendar as iCalendar or jCal, with optional
// start/end/expand/componentType filtering.
func (p *Plugin) handleExport(w http.ResponseWriter, r *http.Request) (bool, error) {
	if !r.URL.Query().Has("export") {
		return false, nil
	}
	path, err := p.server.Path(r)
	if err != nil {
		return true, err
	}
	node, err := p.server.Tree.NodeForPath(r.Context(), path)
	if err != nil {
		return true, err
	}
	calNode, isCal := node.(*Calendar)
	if !isCal {
		return false, nil // not a calendar; let other handlers try
	}

	query := r.URL.Query()
	var start, end time.Time
	if v := query.Get("start"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return true, dav.ErrBadRequest("The start= parameter must contain a unix timestamp")
		}
		start = time.Unix(n, 0).UTC()
	}
	if v := query.Get("end"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return true, dav.ErrBadRequest("The end= parameter must contain a unix timestamp")
		}
		end = time.Unix(n, 0).UTC()
	}
	expand := false
	componentType := ""
	if v := query.Get("expand"); v != "" && v != "0" {
		if start.IsZero() || end.IsZero() {
			return true, dav.ErrBadRequest("If you'd like to expand recurrences, you must specify both a start= and end= parameter.")
		}
		// The window is not held to maxExpandSpanDays as a report's is: the
		// pinned sabre/dav corpus exports with expand over decades and
		// expects an answer. What an export can expand to is bounded in
		// bytes instead (maxExportExpandedBytes), charged to the
		// requester's memory share as it is built.
		expand = true
		componentType = "VEVENT"
	}
	if v := query.Get("componentType"); v != "" {
		if v != "VEVENT" && v != "VTODO" && v != "VJOURNAL" {
			return true, dav.ErrBadRequest("You are not allowed to search for components of type: %s here", v)
		}
		componentType = v
	}

	format := negotiateExportFormat(r.Header.Get("Accept"))
	if a := query.Get("accept"); a == "application/calendar+json" || a == "jcal" {
		format = "application/calendar+json"
	}

	meter := p.server.MemoryMeter(r.Context())
	defer meter.Release()
	blobs, err := p.exportBlobs(r.Context(), calNode, path, start, end, componentType, meter)
	if err != nil {
		return true, err
	}
	merged, err := mergeCalendars(calNode.Info, blobs)
	if err != nil {
		return true, err
	}
	if expand {
		merged, err = ical.ExpandWithin(merged, start, end, p.calendarTimeZone(r.Context(), path), p.maxExportExpandedBytes(),
			func(size int) error { return meter.Add(int64(size)) })
		if errors.Is(err, ical.ErrExpansionTooLarge) {
			return true, errCalendarDataTooLarge()
		}
		if err != nil {
			return true, err
		}
	}

	var body []byte
	ext := ".ics"
	if format == "application/calendar+json" {
		ext = ".json"
		body, err = ical.JCal(merged)
		if err != nil {
			return true, err
		}
	} else {
		body = ical.EncodeLenient(merged)
	}

	filename := exportFilenameRe.ReplaceAllString(calNode.Name(), "") +
		"-" + time.Now().Format("2006-01-02") + ext
	h := w.Header()
	h.Set("Content-Disposition", `attachment; filename="`+filename+`"`)
	h.Set("Content-Type", format)
	w.WriteHeader(http.StatusOK)
	_, err = w.Write(body)
	return true, err
}

var exportFilenameRe = regexp.MustCompile(`[^a-zA-Z0-9-_ ]`)

// negotiateExportFormat picks between text/calendar and
// application/calendar+json from the Accept header; anything else defaults
// to text/calendar.
func negotiateExportFormat(accept string) string {
	for _, part := range strings.Split(accept, ",") {
		mediaType, _, _ := strings.Cut(strings.TrimSpace(part), ";")
		switch strings.TrimSpace(mediaType) {
		case "text/calendar":
			return "text/calendar"
		case "application/calendar+json":
			return "application/calendar+json"
		}
	}
	return "text/calendar"
}

// maxExportObjects caps how many objects a single export merges. A whole-
// calendar export loads, decodes, merges, (optionally) recurrence-expands and
// re-encodes every object in memory; without a bound a very large calendar is a
// memory/CPU DoS on an unauthenticated-size GET. Beyond this, the client must
// narrow with start=/end=. The bytes are bounded separately, by
// maxCalendarDataBytes.
const defaultMaxExportObjects = 50000

// maxExportObjects is Plugin.MaxExportObjects, or its default.
func (p *Plugin) maxExportObjects() int {
	if p.MaxExportObjects > 0 {
		return p.MaxExportObjects
	}
	return defaultMaxExportObjects
}

// maxExportExpandedBytes is Plugin.MaxExportBytes, or its default.
func (p *Plugin) maxExportExpandedBytes() int {
	if p.MaxExportBytes > 0 {
		return p.MaxExportBytes
	}
	return defaultMaxExportExpandedBytes
}

// exportLoadBytes and exportLoadObjects bound one batch of payloads an
// export reads from the backend: it stops at whichever is reached first (a
// single object larger than the byte bound is a batch of its own).
const (
	exportLoadBytes   = 8 << 20
	exportLoadObjects = 500
)

// errTooManyToExport refuses an export over limit objects.
func errTooManyToExport(limit int) error {
	return dav.ErrForbidden(
		"This calendar has too many objects to export at once (limit %d); narrow the export with start= and end= parameters.",
		limit)
}

// maxExportExpandedBytes bounds the instances an export with expand=1 may
// produce. An export has no cap on its time window (see handleExport), so
// this is what limits it; it is smaller than a report's bound because
// nothing else holds an export's window down.
const defaultMaxExportExpandedBytes = 16 << 20

// exportBlobs collects the calendar objects to merge, filtered when
// start/end/componentType are given.
//
// The limits have to hold before the payloads are in memory, or they protect
// nothing. So the calendar is listed without payloads first (over a
// MetaLister): a whole-calendar export over the object or byte limit is
// refused from the listing alone, and the payloads are then read a batch at
// a time, each object dropped again unless it is part of the export.
func (p *Plugin) exportBlobs(ctx context.Context, calNode *Calendar, path string, start, end time.Time, componentType string, meter *dav.MemoryMeter) ([][]byte, error) {
	var listed []ObjectInfo
	var err error
	lister, lazy := calNode.backend.(MetaLister)
	if lazy {
		listed, err = lister.CalendarObjectsMeta(ctx, calNode.Info.ID)
	} else {
		listed, err = calNode.backend.CalendarObjects(ctx, calNode.Info.ID)
	}
	if err != nil {
		return nil, err
	}
	exportAll := start.IsZero() && end.IsZero() && componentType == ""
	if exportAll {
		if len(listed) > p.maxExportObjects() {
			return nil, errTooManyToExport(p.maxExportObjects())
		}
		// The stored sizes say whether everything can fit. A read-only view
		// serves redacted, smaller objects, so there the answer waits for
		// the payloads.
		if !calNode.readOnly() {
			var stored int64
			for _, obj := range listed {
				stored += obj.Size
			}
			if stored > maxCalendarDataBytes {
				return nil, errCalendarDataTooLarge()
			}
		}
	}
	var filter CompFilter
	var validator *Validator
	if !exportAll {
		name := componentType
		if name == "" {
			name = "VEVENT"
		}
		filter = CompFilter{Name: "VCALENDAR", CompFilters: []CompFilter{{
			Name:      name,
			TimeRange: &TimeRange{Start: start, End: end},
		}}}
		validator = &Validator{Loc: p.calendarTimeZone(ctx, path)}
	}
	var out [][]byte
	total := 0
	// add takes one loaded object into the export, or leaves it out.
	add := func(obj ObjectInfo) error {
		// Serve each object as this view sees it, so a read-only sharee's
		// export is redacted like their GET.
		data := (&CalendarObject{calendar: calNode.Info, obj: obj}).viewData()
		if len(out) >= p.maxExportObjects() {
			return errTooManyToExport(p.maxExportObjects())
		}
		if !exportAll {
			cal, err := ical.DecodeStored(data)
			if err != nil {
				return nil
			}
			match, err := validator.Validate(cal, filter)
			if err != nil || !match {
				return nil
			}
		}
		if total += len(data); total > maxCalendarDataBytes {
			return errCalendarDataTooLarge()
		}
		if err := meter.Add(int64(len(data))); err != nil {
			return err
		}
		out = append(out, data)
		return nil
	}
	if !lazy {
		for _, obj := range listed {
			if err := add(obj); err != nil {
				return nil, err
			}
		}
		return out, nil
	}
	for len(listed) > 0 {
		var uris []string
		var batchBytes int64
		for len(listed) > 0 && len(uris) < exportLoadObjects && (len(uris) == 0 || batchBytes+listed[0].Size <= exportLoadBytes) {
			uris = append(uris, listed[0].URI)
			batchBytes += listed[0].Size
			listed = listed[1:]
		}
		loaded, err := calNode.objectsByURI(ctx, uris)
		if err != nil {
			return nil, err
		}
		for _, uri := range uris {
			// An object deleted since the listing is simply not exported.
			if obj := loaded[uri]; obj != nil {
				if err := add(obj.obj); err != nil {
					return nil, err
				}
			}
		}
	}
	return out, nil
}

// mergeCalendars builds one VCALENDAR from many objects: calendar-level
// X-WR-CALNAME/X-APPLE-CALENDAR-COLOR, VTIMEZONEs deduplicated by TZID, then
// every VEVENT/VTODO/VJOURNAL.
func mergeCalendars(info CalendarInfo, blobs [][]byte) (*goical.Calendar, error) {
	merged := goical.NewCalendar()
	setPlain(merged.Props, goical.PropVersion, "2.0")
	setPlain(merged.Props, goical.PropProductID, "-//calendsd//calendsd//EN")
	setPlain(merged.Props, "CALSCALE", "GREGORIAN")
	if v, ok := info.Props[xmlNameDav("displayname")].(string); ok {
		setPlain(merged.Props, "X-WR-CALNAME", v)
	}
	if v, ok := info.Props[xmlNameApple("calendar-color")].(string); ok {
		setPlain(merged.Props, "X-APPLE-CALENDAR-COLOR", v)
	}

	// The VTIMEZONEs exported under each TZID, by content. Outlook writes
	// "Customized Time Zone" with different rules into different objects, so a
	// TZID names one zone only within its object: a later object's different
	// zone under a TZID already taken is renamed, with its TZID parameters,
	// rather than dropped for the first one's rules (review-2026-12 C6).
	type variant struct{ key, name string }
	zones := map[string][]variant{}
	taken := map[string]bool{}
	var timezones, objects []*goical.Component
	for _, blob := range blobs {
		cal, err := ical.DecodeStored(blob)
		if err != nil {
			return nil, dav.ErrBadRequest("could not parse calendar object: %s", err)
		}
		rename := map[string]string{}
		var own []*goical.Component
		for _, child := range cal.Children {
			switch child.Name {
			case goical.CompEvent, goical.CompToDo, "VJOURNAL":
				own = append(own, child)
			case goical.CompTimezone:
				tzid := ""
				if p := child.Props.Get("TZID"); p != nil {
					tzid = p.Value
				}
				// An IANA name means one zone whatever rules the writer put
				// under it (each client, and the server's own generated
				// VTIMEZONEs, differ in start year and names), and importers
				// resolve it by name; so does a zone without a TZID, which
				// no property can point at. Those keep their name, the first
				// copy exported as before.
				if tzid == "" || isIANAZone(tzid) {
					if len(zones[tzid]) == 0 {
						zones[tzid] = []variant{{"", tzid}}
						taken[tzid] = true
						timezones = append(timezones, child)
					}
					continue
				}
				key := zoneKey(child)
				name := ""
				for _, v := range zones[tzid] {
					if v.key == key {
						name = v.name
						break
					}
				}
				if name == "" {
					name = tzid
					for n := 2; taken[name]; n++ {
						name = fmt.Sprintf("%s (%d)", tzid, n)
					}
					taken[name] = true
					zones[tzid] = append(zones[tzid], variant{key, name})
					if name != tzid {
						child.Props.Get("TZID").Value = name
					}
					timezones = append(timezones, child)
				}
				if name != tzid {
					rename[tzid] = name
				}
			}
		}
		for _, c := range own {
			renameTZIDs(c, rename)
		}
		objects = append(objects, own...)
	}
	merged.Children = append(merged.Children, timezones...)
	merged.Children = append(merged.Children, objects...)
	return merged, nil
}

// isIANAZone reports whether tzid names a zone in the time zone database.
func isIANAZone(tzid string) bool {
	if tzid == "" || tzid == "Local" { // LoadLocation's UTC and local zone
		return false
	}
	_, err := time.LoadLocation(tzid)
	return err == nil
}

// zoneKey identifies a VTIMEZONE by its rules: every property but the
// TZID and the stamps, of it and its STANDARD/DAYLIGHT children, in order.
func zoneKey(c *goical.Component) string {
	var b strings.Builder
	b.WriteString(c.Name)
	names := make([]string, 0, len(c.Props))
	for name := range c.Props {
		switch name {
		case "TZID", "LAST-MODIFIED", "DTSTAMP", "TZURL":
			continue
		}
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		for _, p := range c.Props[name] {
			b.WriteString("\n" + name)
			params := make([]string, 0, len(p.Params))
			for k, v := range p.Params {
				params = append(params, k+"="+strings.Join(v, ","))
			}
			slices.Sort(params)
			for _, kv := range params {
				b.WriteString(";" + kv)
			}
			b.WriteString(":" + p.Value)
		}
	}
	for _, child := range c.Children {
		b.WriteString("\n{" + zoneKey(child) + "}")
	}
	return b.String()
}

// renameTZIDs points the TZID parameters of c and its children at the names
// in rename.
func renameTZIDs(c *goical.Component, rename map[string]string) {
	if len(rename) == 0 {
		return
	}
	for _, props := range c.Props {
		for i := range props {
			if v := props[i].Params.Get("TZID"); v != "" {
				if name, ok := rename[v]; ok {
					props[i].Params.Set("TZID", name)
				}
			}
		}
	}
	for _, child := range c.Children {
		renameTZIDs(child, rename)
	}
}

// setPlain writes a property without forcing a VALUE parameter (SetText
// would tag X- properties with VALUE=TEXT, which clients do not expect).
func setPlain(props goical.Props, name, value string) {
	prop := goical.NewProp(name)
	prop.Value = value
	props.Set(prop)
}

func xmlNameDav(local string) xml.Name {
	return xml.Name{Space: "DAV:", Local: local}
}

func xmlNameApple(local string) xml.Name {
	return xml.Name{Space: "http://apple.com/ns/ical/", Local: local}
}
