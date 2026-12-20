package ical

import (
	"errors"
	"fmt"
	"slices"
	"time"

	goical "github.com/emersion/go-ical"
)

// MaxExpandedBytes bounds the instances one Expand call may produce, as the
// approximate size of their encoded form. Every instance is a full copy of
// its master, so the output is the master's size times the instance count:
// maxRecurrences caps the count, not the bytes, and a large event (they may
// be megabytes) recurring daily expands to gigabytes within one year.
const MaxExpandedBytes = 64 << 20

// ErrExpansionTooLarge is returned by Expand when the instances would exceed
// MaxExpandedBytes. Nothing past the limit is built.
var ErrExpansionTooLarge = errors.New("the expanded calendar data is too large")

// componentSize approximates the encoded size of a component: the bytes of
// its names, parameters and values, recursively.
func componentSize(comp *goical.Component) int {
	n := 2 * len(comp.Name)
	for name, props := range comp.Props {
		for _, p := range props {
			n += len(name) + len(p.Value) + 3
			for param, values := range p.Params {
				n += len(param) + 2
				for _, v := range values {
					n += len(v) + 1
				}
			}
		}
	}
	for _, child := range comp.Children {
		n += componentSize(child)
	}
	return n
}

// Expand rewrites a calendar so every VEVENT occurrence within [start, end)
// becomes a standalone instance: recurrence rules stripped, overridden
// instances merged in, all touched date-times converted to UTC, VTIMEZONEs
// dropped. It backs calendar-data <C:expand> (RFC 4791 §9.6.5). loc resolves
// floating times (the calendar's timezone). The result is bounded by
// MaxExpandedBytes; past it the error is ErrExpansionTooLarge.
func Expand(cal *goical.Calendar, start, end time.Time, loc *time.Location) (*goical.Calendar, error) {
	return ExpandWithin(cal, start, end, loc, MaxExpandedBytes, nil)
}

// ExpandWithin is Expand with the caller's own bound on the instances
// produced, in bytes. charge, when not nil, is told the size of each
// instance before it is built and can stop the expansion by returning an
// error, which ExpandWithin returns.
func ExpandWithin(cal *goical.Calendar, start, end time.Time, loc *time.Location, budget int, charge func(size int) error) (*goical.Calendar, error) {
	// Resolve Outlook-style non-IANA TZIDs from any embedded VTIMEZONE before
	// expanding, since go-ical cannot load them by name.
	ResolveNonIANATZIDs(cal)
	out := goical.NewCalendar()
	out.Props.SetText(goical.PropVersion, "2.0")
	out.Props.SetText(goical.PropProductID, "-//calendsd//calendsd//EN")
	out.Props.SetText("CALSCALE", "GREGORIAN")
	// Other calendar-level properties (X-WR-CALNAME, ...) survive
	// expansion.
	for name, props := range cal.Props {
		switch name {
		case goical.PropVersion, goical.PropProductID, "CALSCALE":
			continue
		}
		for _, p := range props {
			cp := p
			out.Props.Add(&cp)
		}
	}

	// Group VEVENTs by UID: master + overridden instances (RECURRENCE-ID).
	type eventGroup struct {
		master    *goical.Component
		overrides map[int64]*goical.Component // keyed by recurrence-id unix
	}
	groups := map[string]*eventGroup{}
	var uidOrder []string
	var others []*goical.Component

	for _, child := range cal.Children {
		switch child.Name {
		case goical.CompTimezone:
			continue // expanded output is pure UTC
		case goical.CompEvent:
			uid := ""
			if p := child.Props.Get(goical.PropUID); p != nil {
				uid = p.Value
			}
			g, exists := groups[uid]
			if !exists {
				g = &eventGroup{overrides: map[int64]*goical.Component{}}
				groups[uid] = g
				uidOrder = append(uidOrder, uid)
			}
			if rid := child.Props.Get(goical.PropRecurrenceID); rid != nil {
				t, err := rid.DateTime(loc)
				if err != nil {
					return nil, fmt.Errorf("parsing RECURRENCE-ID: %w", err)
				}
				g.overrides[t.Unix()] = child
			} else {
				g.master = child
			}
		default:
			others = append(others, child)
		}
	}

	for _, uid := range uidOrder {
		g := groups[uid]
		instances, err := expandGroup(g.master, g.overrides, start, end, loc, &budget, charge)
		if errors.Is(err, ErrExpansionTooLarge) {
			return nil, err
		}
		if err != nil {
			return nil, fmt.Errorf("expanding uid %q: %w", uid, err)
		}
		for _, inst := range instances {
			out.Children = append(out.Children, inst)
		}
	}
	out.Children = append(out.Children, others...)
	return out, nil
}

// expandGroup expands one event (a master and its overrides). Each instance
// it builds is charged to budget before it is copied.
func expandGroup(master *goical.Component, overrides map[int64]*goical.Component, start, end time.Time, loc *time.Location, budget *int, onCharge func(size int) error) ([]*goical.Component, error) {
	// charge takes an instance's size out of the budget.
	charge := func(size int) error {
		if *budget -= size; *budget < 0 {
			return ErrExpansionTooLarge
		}
		if onCharge != nil {
			return onCharge(size)
		}
		return nil
	}
	// instance is utcInstance, charged: only an instance inside the window
	// costs anything.
	instance := func(comp *goical.Component, isOverride bool) (*goical.Component, bool, error) {
		in, err := EventInTimeRange(comp, start, end, loc)
		if err != nil || !in {
			return nil, false, err
		}
		if err := charge(componentSize(comp)); err != nil {
			return nil, false, err
		}
		return utcInstance(comp, start, end, loc, isOverride)
	}
	if master == nil {
		// Only overrides: keep the ones in range, converted to UTC.
		var out []*goical.Component
		var keys []int64
		for k := range overrides {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			inst, ok, err := instance(overrides[k], true)
			if err != nil {
				return nil, err
			}
			if ok {
				out = append(out, inst)
			}
		}
		return out, nil
	}

	if _, err := master.Props.RecurrenceRule(); err != nil {
		return nil, err
	}
	if !IsRecurring(master) {
		inst, ok, err := instance(master, false)
		if err != nil || !ok {
			return nil, err
		}
		return []*goical.Component{inst}, nil
	}

	dtstartProp := master.Props.Get(goical.PropDateTimeStart)
	if dtstartProp == nil {
		// A recurring event without DTSTART has no expandable
		// occurrences; drop it rather than panic.
		return nil, nil
	}
	dtstart, err := dtstartProp.DateTime(loc)
	if err != nil {
		return nil, err
	}
	endOf, err := occurrenceEnd(master, dtstartProp, dtstart)
	if err != nil {
		return nil, err
	}
	set, err := recurrenceSet(master, loc)
	if err != nil {
		return nil, err
	}

	var out []*goical.Component
	// Track override slots the iterator visits, so overrides whose original
	// recurrence slot falls outside the window (moved elsewhere) can still be
	// emitted afterward when their new DTSTART lands in [start, end).
	consumed := make(map[int64]bool, len(overrides))
	masterSize := componentSize(master)
	next := set.Iterator()
	// maxRecurrences caps the instances returned, not the ones stepped over
	// to reach the window, which would leave a long-running series (a daily
	// event from 2010) with no instances at all; the walk itself is bounded
	// by end, with maxTimeRangeScan as the backstop (see EventInTimeRange).
	walked := false // the walk reached the window's end or the series' end
	for i := 0; i < maxTimeRangeScan && len(out) < maxRecurrences; i++ {
		occStart, more := next()
		if !more || !occStart.Before(end) {
			walked = true
			break
		}
		occEnd := endOf(occStart)
		if !occEnd.After(start) {
			continue
		}
		if override, exists := overrides[occStart.Unix()]; exists {
			consumed[occStart.Unix()] = true
			inst, ok, err := instance(override, true)
			if err != nil {
				return nil, err
			}
			if ok {
				out = append(out, inst)
			}
			continue
		}
		if err := charge(masterSize); err != nil {
			return nil, err
		}
		inst := cloneComponent(master)
		inst.Props.Del(goical.PropRecurrenceRule)
		inst.Props.Del(goical.PropRecurrenceDates)
		inst.Props.Del(goical.PropExceptionDates)
		// All-day (VALUE=DATE) starts stay DATE-valued rather than being
		// shifted to a timezone-adjusted UTC date-time, matching the override
		// path (utcInstance).
		if dtstartProp.ValueType() == goical.ValueDate {
			setDateValue(inst, goical.PropDateTimeStart, occStart)
			if master.Props.Get(goical.PropDateTimeEnd) != nil {
				setDateValue(inst, goical.PropDateTimeEnd, occEnd)
			}
			setDateValue(inst, goical.PropRecurrenceID, occStart)
		} else {
			setUTCDateTime(inst, goical.PropDateTimeStart, occStart)
			if master.Props.Get(goical.PropDateTimeEnd) != nil {
				setUTCDateTime(inst, goical.PropDateTimeEnd, occEnd)
			}
			setUTCDateTime(inst, goical.PropRecurrenceID, occStart)
		}
		out = append(out, inst)
	}
	if !walked && len(out) < maxRecurrences {
		// The scan budget ran out before the window did: an hourly series
		// over about eleven years old. It expanded to nothing, while
		// EventInTimeRange calls it a match (review-2026-12 C9). Like that
		// answer, this one errs towards showing the event: the series as
		// stored, unexpanded.
		return storedSeries(master, overrides, charge)
	}
	// Emit overrides whose recurrence slot lay outside the iterated window but
	// whose (moved) DTSTART falls inside [start, end).
	var movedKeys []int64
	for k := range overrides {
		if !consumed[k] {
			movedKeys = append(movedKeys, k)
		}
	}
	slices.Sort(movedKeys)
	for _, k := range movedKeys {
		inst, ok, err := instance(overrides[k], true)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, inst)
		}
	}
	return out, nil
}

// storedSeries is a series as stored: its master and overrides, cloned, in
// RECURRENCE-ID order.
func storedSeries(master *goical.Component, overrides map[int64]*goical.Component, charge func(size int) error) ([]*goical.Component, error) {
	if err := charge(componentSize(master)); err != nil {
		return nil, err
	}
	out := []*goical.Component{cloneComponent(master)}
	keys := make([]int64, 0, len(overrides))
	for k := range overrides {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		if err := charge(componentSize(overrides[k])); err != nil {
			return nil, err
		}
		out = append(out, cloneComponent(overrides[k]))
	}
	return out, nil
}

// utcInstance clones a single event instance with DTSTART/DTEND (and
// RECURRENCE-ID, for overrides) converted to UTC, when it overlaps
// [start, end).
func utcInstance(comp *goical.Component, start, end time.Time, loc *time.Location, isOverride bool) (*goical.Component, bool, error) {
	in, err := EventInTimeRange(comp, start, end, loc)
	if err != nil {
		return nil, false, err
	}
	if !in {
		return nil, false, nil
	}
	inst := cloneComponent(comp)
	for _, name := range []string{goical.PropDateTimeStart, goical.PropDateTimeEnd, goical.PropRecurrenceID} {
		prop := inst.Props.Get(name)
		if prop == nil || prop.ValueType() == goical.ValueDate {
			continue
		}
		t, err := prop.DateTime(loc)
		if err != nil {
			return nil, false, err
		}
		setUTCDateTime(inst, name, t)
	}
	return inst, true, nil
}

// setUTCDateTime writes t as a UTC date-time into comp's first name property,
// dropping its TZID and VALUE and keeping its other params.
func setUTCDateTime(comp *goical.Component, name string, t time.Time) {
	setDateProp(comp, name, t.UTC().Format("20060102T150405Z"), "")
}

// setDateValue writes a DATE-valued property (all-day), keeping VALUE=DATE and
// the calendar date in loc, dropping any TZID. t is the occurrence start in the
// calendar's location, whose date is the wanted calendar day.
func setDateValue(comp *goical.Component, name string, t time.Time) {
	setDateProp(comp, name, t.Format("20060102"), "DATE")
}

// setDateProp sets the value of comp's first name property (adding one if
// there is none) and its VALUE parameter (none for ""), dropping any TZID.
func setDateProp(comp *goical.Component, name, value, valueType string) {
	props := comp.Props[name]
	if len(props) == 0 {
		props = []goical.Prop{*goical.NewProp(name)}
		comp.Props[name] = props
	}
	props[0].Params.Del(goical.PropTimezoneID)
	if valueType == "" {
		props[0].Params.Del("VALUE")
	} else {
		props[0].Params.Set("VALUE", valueType)
	}
	props[0].Value = value
}

// cloneComponent deep-copies a component.
func cloneComponent(src *goical.Component) *goical.Component {
	dst := goical.NewComponent(src.Name)
	for name, props := range src.Props {
		copied := make([]goical.Prop, len(props))
		for i, p := range props {
			copied[i] = cloneProp(p)
		}
		dst.Props[name] = copied
	}
	for _, child := range src.Children {
		dst.Children = append(dst.Children, cloneComponent(child))
	}
	return dst
}
