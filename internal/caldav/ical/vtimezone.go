package ical

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	goical "github.com/emersion/go-ical"
	"github.com/teambition/rrule-go"
)

// ResolveNonIANATZIDs rewrites, in place, every date-time property in cal whose
// TZID time.LoadLocation cannot resolve. go-ical's Prop.DateTime resolves TZIDs
// only through time.LoadLocation, so Outlook-style zone names (e.g. "W. Europe
// Standard Time") otherwise hard-error.
//
// A TZID that names an IANA zone, by the Windows zone table or by an embedded
// VTIMEZONE whose rules match one, is renamed to it. The value keeps its wall
// clock, so a recurring event keeps its local time across DST changes. Any
// other TZID with an embedded VTIMEZONE has its values converted to UTC with
// that VTIMEZONE's offsets: right for each single instant, but a rule then
// repeats in UTC.
//
// TZIDs that time.LoadLocation already understands, DATE-only values, and
// already-UTC values are left untouched, as are unknown TZIDs with no embedded
// VTIMEZONE (there is nothing to resolve from).
func ResolveNonIANATZIDs(cal *goical.Calendar) {
	budget := newTZBudget()
	embedded := map[string]*goical.Component{}
	for _, child := range cal.Children {
		if child.Name != goical.CompTimezone {
			continue
		}
		if p := child.Props.Get(goical.PropTimezoneID); p != nil && p.Value != "" {
			embedded[p.Value] = child
		}
	}
	type resolution struct {
		iana string     // rename to this zone
		vtz  *vtimezone // else flatten with this one (nil: leave as is)
	}
	resolved := map[string]resolution{}
	resolve := func(tzid string) resolution {
		if r, ok := resolved[tzid]; ok {
			return r
		}
		var r resolution
		if _, err := time.LoadLocation(tzid); err != nil {
			comp := embedded[tzid]
			var vtz *vtimezone
			if comp != nil {
				vtz = parseVTimezone(comp, budget)
			}
			if r.iana = ianaZoneFor(tzid, vtz); r.iana == "" {
				r.vtz = vtz
			}
			if r.iana == "" && r.vtz == nil {
				// No zone to go by: a TZID that is a UTC offset ("UTC+01:00",
				// "GMT-0500", a display name's "(UTC+01:00)") is that fixed
				// offset. Each instant is right; a rule repeats without DST.
				if off, ok := fixedOffsetTZID(tzid); ok {
					r.vtz = &vtimezone{firstOffset: off}
				}
			}
		}
		resolved[tzid] = r
		return r
	}
	dateProps := []string{
		goical.PropDateTimeStart, goical.PropDateTimeEnd, "DUE",
		goical.PropRecurrenceID, goical.PropExceptionDates,
		goical.PropRecurrenceDates,
	}
	for _, comp := range cal.Children {
		if comp.Name == goical.CompTimezone {
			continue
		}
		for _, name := range dateProps {
			props := comp.Props[name]
			for i := range props {
				tzid := props[i].Params.Get(goical.PropTimezoneID)
				if tzid == "" {
					continue
				}
				switch r := resolve(tzid); {
				case r.iana != "":
					props[i].Params.Set(goical.PropTimezoneID, r.iana)
				case r.vtz != nil:
					flattenTZIDProp(&props[i], r.vtz)
				}
			}
		}
	}
}

// ianaZoneFor names the IANA zone a TZID that time.LoadLocation cannot load
// stands for: the Windows zone table's entry, else the zone whose transitions
// match those of its embedded VTIMEZONE (vtz, nil when there is none). It
// returns "" when neither applies.
func ianaZoneFor(tzid string, vtz *vtimezone) string {
	if name, ok := windowsZones[tzid]; ok {
		if _, err := time.LoadLocation(name); err == nil {
			return name
		}
	}
	if name := pathSuffixZone(tzid); name != "" {
		return name
	}
	if name := displayNameZone(tzid); name != "" {
		return name
	}
	if vtz == nil {
		return ""
	}
	return matchIANAZone(vtz)
}

// matchWindow is the span over which an embedded VTIMEZONE must agree with an
// IANA zone to be renamed to it. Outlook's definitions carry only the rule
// current when they were written, so older history cannot be compared.
var matchWindow = [2]time.Time{
	time.Date(2010, 1, 1, 0, 0, 0, 0, time.UTC),
	time.Date(2038, 1, 1, 0, 0, 0, 0, time.UTC),
}

// candidateZones are the IANA zones an embedded VTIMEZONE is compared with:
// one per Windows zone, which covers every rule set in current use.
var candidateZones = sync.OnceValue(func() []*time.Location {
	names := map[string]bool{}
	for _, name := range windowsZones {
		names[name] = true
	}
	sorted := make([]string, 0, len(names))
	for name := range names {
		sorted = append(sorted, name)
	}
	slices.Sort(sorted)
	var out []*time.Location
	for _, name := range sorted {
		if loc, err := time.LoadLocation(name); err == nil {
			out = append(out, loc)
		}
	}
	return out
})

// matchIANAZone returns the first candidate zone with the same offset as vtz
// at the start of matchWindow and the same offset changes within it, or "".
// A VTIMEZONE without changes in the window is not matched: flattening a
// fixed offset to UTC is already exact, and a rename could pick up some
// zone's DST outside the window.
func matchIANAZone(vtz *vtimezone) string {
	from, to := matchWindow[0], matchWindow[1]
	type change struct {
		at  int64
		off int
	}
	var want []change
	off := vtz.offsetAtInstant(from)
	for _, tr := range vtz.transitions {
		if !tr.at.After(from) || !tr.at.Before(to) || tr.offset == off {
			continue
		}
		off = tr.offset
		want = append(want, change{tr.at.Unix(), off})
	}
	if len(want) == 0 {
		return ""
	}
	start := vtz.offsetAtInstant(from)
next:
	for _, loc := range candidateZones() {
		if _, o := from.In(loc).Zone(); o != start {
			continue
		}
		var got []change
		for _, tr := range zoneTransitions(loc, from, to) {
			if tr.from != tr.to {
				got = append(got, change{tr.at.Unix(), tr.to})
			}
		}
		if len(got) != len(want) {
			continue
		}
		for i := range got {
			if got[i] != want[i] {
				continue next
			}
		}
		return loc.String()
	}
	return ""
}

// flattenTZIDProp converts a single date-time property from its TZID to a UTC
// value, using the offsets of the zone's VTIMEZONE.
func flattenTZIDProp(prop *goical.Prop, z *vtimezone) {
	var converted []string
	for _, v := range strings.Split(prop.Value, ",") {
		wall, err := time.ParseInLocation("20060102T150405", v, time.UTC)
		if err != nil {
			return // not a floating date-time we can convert; leave as-is
		}
		off := z.offsetAt(wall)
		utc := wall.Add(-time.Duration(off) * time.Second)
		converted = append(converted, utc.Format("20060102T150405Z"))
	}
	prop.Params.Del(goical.PropTimezoneID)
	prop.Params.Del("VALUE")
	prop.Value = strings.Join(converted, ",")
}

// vtimezone holds a parsed VTIMEZONE as a set of offset transitions.
type vtimezone struct {
	transitions []tzTransition // sorted by ascending UTC instant
	// firstOffset applies before the earliest transition.
	firstOffset int
}

// tzTransition is the UTC instant at which offsetTo takes effect.
type tzTransition struct {
	at     time.Time
	offset int // seconds east of UTC
}

// offsetAt returns the offset (seconds east of UTC) in effect for a wall-clock
// time. The wall time is interpreted against the offset in effect, which is
// resolved from the transition table using the "from" offset of each rule (the
// transition instant is expressed in the pre-transition wall clock).
func (z *vtimezone) offsetAt(wall time.Time) int {
	off := z.firstOffset
	for _, tr := range z.transitions {
		// A transition at UTC instant tr.at happens at local wall clock
		// tr.at+prevOffset. Compare the target wall time against that.
		localAt := tr.at.Add(time.Duration(off) * time.Second)
		if !wall.Before(localAt) {
			off = tr.offset
		} else {
			break
		}
	}
	return off
}

// offsetAtInstant returns the offset in effect at a UTC instant.
func (z *vtimezone) offsetAtInstant(t time.Time) int {
	off := z.firstOffset
	for _, tr := range z.transitions {
		if t.Before(tr.at) {
			break
		}
		off = tr.offset
	}
	return off
}

// maxTZTransitions bounds the work of parsing the VTIMEZONEs of one
// calendar object: observances, RDATEs and rule onsets together. A real zone
// has a few hundred (two yearly rules up to 2100 are 260); without a bound
// for the whole object, one PUT of thousands of observances with frequent
// rules allocated gigabytes (review-2026-12 C1).
const maxTZTransitions = 5000

// maxTZRules bounds the onset rules of one calendar object's VTIMEZONEs. A
// rule costs time to expand even when it yields few transitions, which the
// transition budget doesn't see; a real zone with its full history has a
// few dozen, and an object rarely carries more than a handful of zones.
const maxTZRules = 100

// tzBudget is what is left of maxTZTransitions and maxTZRules for one
// calendar object.
type tzBudget struct{ left, rules int }

func newTZBudget() *tzBudget { return &tzBudget{left: maxTZTransitions, rules: maxTZRules} }

// takeRule charges one onset rule, and reports false once they are spent.
func (b *tzBudget) takeRule() bool {
	b.rules--
	return b.rules >= 0
}

// ruleEverMatches reports whether a yearly onset rule has any instance at
// all. rrule-go looks for the next instance of one that has none (February
// 30th) year by year up to 9999, some 12 ms a rule, without producing a
// transition the budget could count: a thousand of them in one PUT cost
// twelve seconds. The Gregorian calendar, weekdays included, repeats every
// 400 years, so a rule that matches at all matches in any 400 of them: it
// is asked from an anchor in the last 400 years before 9999, moved there by
// whole cycles so the day of the year and of the week are kept.
func ruleEverMatches(opt rrule.ROption, onset time.Time) bool {
	opt.Until, opt.Count = time.Time{}, 0
	opt.Dtstart = onset
	if cycles := (rrule.MAXYEAR - 400 - onset.Year()) / 400; cycles > 0 {
		opt.Dtstart = onset.AddDate(cycles*400, 0, 0)
	}
	r, err := rrule.NewRRule(opt)
	if err != nil {
		return false
	}
	_, ok := r.Iterator()()
	return ok
}

// take charges one transition, and reports false once the budget is spent.
func (b *tzBudget) take() bool {
	b.left--
	return b.left >= 0
}

// parseVTimezone builds a transition table from a VTIMEZONE component by
// expanding each STANDARD/DAYLIGHT sub-component's onset rule over a wide year
// range. Returns nil if the component carries no usable offsets, if an onset
// rule is not yearly, or if it would exceed what is left of budget: a zone
// cut short would give wrong offsets without saying so.
func parseVTimezone(comp *goical.Component, budget *tzBudget) *vtimezone {
	var raw []tzTransition
	firstOffset := 0
	haveFirst := false

	for _, sub := range comp.Children {
		if sub.Name != goical.CompTimezoneStandard && sub.Name != goical.CompTimezoneDaylight {
			continue
		}
		if !budget.take() {
			return nil
		}
		fromProp := sub.Props.Get(goical.PropTimezoneOffsetFrom)
		toProp := sub.Props.Get(goical.PropTimezoneOffsetTo)
		dsProp := sub.Props.Get(goical.PropDateTimeStart)
		if fromProp == nil || toProp == nil || dsProp == nil {
			continue
		}
		offFrom, err := parseUTCOffset(fromProp.Value)
		if err != nil {
			continue
		}
		offTo, err := parseUTCOffset(toProp.Value)
		if err != nil {
			continue
		}
		onset, err := time.ParseInLocation("20060102T150405", dsProp.Value, time.UTC)
		if err != nil {
			continue
		}
		if !haveFirst {
			firstOffset = offFrom
			haveFirst = true
		}

		// The onset DTSTART is in wall-clock time using offsetFrom; the UTC
		// instant of the transition is onset - offsetFrom.
		toUTC := func(local time.Time) time.Time {
			return local.Add(-time.Duration(offFrom) * time.Second)
		}

		// RDATE lists further onsets of the same observance (local time,
		// like DTSTART).
		for _, rd := range sub.Props[goical.PropRecurrenceDates] {
			for _, v := range strings.Split(rd.Value, ",") {
				if local, err := time.ParseInLocation("20060102T150405", v, time.UTC); err == nil {
					if !budget.take() {
						return nil
					}
					raw = append(raw, tzTransition{at: toUTC(local), offset: offTo})
				}
			}
		}
		roption, _ := sub.Props.RecurrenceRule()
		if roption == nil {
			raw = append(raw, tzTransition{at: toUTC(onset), offset: offTo})
			continue
		}
		// Observances change once a year. A more frequent rule is no real
		// zone, and rrule-go can walk one that never matches to the year
		// 9999 before it returns (docs/improvements.md §6).
		if roption.Freq != rrule.YEARLY || roption.Interval > 1 || !budget.takeRule() {
			return nil
		}
		if !ruleEverMatches(*roption, onset) {
			raw = append(raw, tzTransition{at: toUTC(onset), offset: offTo})
			continue
		}
		// Expand the yearly onset rule across a wide window. rrule-go stops a
		// series about 292 years (the range of a time.Duration) after its
		// DTSTART, and Outlook anchors its rules in 1601, which would end the
		// transitions in 1893 and leave every later date on the last offset
		// seen. An anchor before 1970 is moved to 1970: the rule, not the
		// anchor, decides each year's onset, and the extra instance the moved
		// DTSTART itself adds lies decades in the past.
		ruleSub := sub
		if onset.Year() < 1970 {
			ruleSub = &goical.Component{Name: sub.Name, Props: goical.Props{}, Children: sub.Children}
			for name, props := range sub.Props {
				ruleSub.Props[name] = props
			}
			moved := cloneProp(*dsProp)
			moved.Value = onset.AddDate(1970-onset.Year(), 0, 0).Format("20060102T150405")
			ruleSub.Props[goical.PropDateTimeStart] = []goical.Prop{moved}
		}
		set, err := recurrenceSet(ruleSub, time.UTC)
		if err != nil || set == nil {
			raw = append(raw, tzTransition{at: toUTC(onset), offset: offTo})
			continue
		}
		next := set.Iterator()
		limit := time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)
		for {
			local, ok := next()
			if !ok || local.After(limit) {
				break
			}
			if !budget.take() {
				return nil
			}
			raw = append(raw, tzTransition{at: toUTC(local), offset: offTo})
		}
	}
	if !haveFirst {
		return nil
	}
	slices.SortFunc(raw, func(a, b tzTransition) int { return a.at.Compare(b.at) })
	return &vtimezone{transitions: raw, firstOffset: firstOffset}
}

// parseUTCOffset parses an iCalendar UTC offset ("+0200", "-0530", "+020000").
func parseUTCOffset(s string) (int, error) {
	s = strings.TrimSpace(s)
	if len(s) < 5 {
		return 0, fmt.Errorf("bad UTC offset %q", s)
	}
	sign := 1
	switch s[0] {
	case '+':
	case '-':
		sign = -1
	default:
		return 0, fmt.Errorf("bad UTC offset sign %q", s)
	}
	h, err := strconv.Atoi(s[1:3])
	if err != nil {
		return 0, err
	}
	m, err := strconv.Atoi(s[3:5])
	if err != nil {
		return 0, err
	}
	sec := 0
	if len(s) >= 7 {
		if sec, err = strconv.Atoi(s[5:7]); err != nil {
			return 0, err
		}
	}
	return sign * (h*3600 + m*60 + sec), nil
}

// pathSuffixZone resolves a TZID that carries an IANA name behind a path
// prefix, as Evolution ("/freeassociation.sourceforge.net/Tzfile/Europe/Berlin")
// and old Mozilla ("/mozilla.org/20050126_1/Europe/Berlin") write them:
// time.LoadLocation refuses the whole ("invalid location name"), so the
// trailing two or three components are tried. "" when none loads.
func pathSuffixZone(tzid string) string {
	if !strings.Contains(tzid, "/") {
		return ""
	}
	parts := strings.Split(strings.Trim(tzid, "/"), "/")
	for n := min(3, len(parts)); n >= 2; n-- {
		name := strings.Join(parts[len(parts)-n:], "/")
		if strings.Contains(name, "..") {
			continue
		}
		if _, err := time.LoadLocation(name); err == nil {
			return name
		}
	}
	return ""
}

// ianaRegions are the IANA areas a bare city name is looked up under.
var ianaRegions = []string{"Europe", "America", "Asia", "Africa", "Australia", "Pacific", "Atlantic", "Indian"}

// displayNameZone resolves an Outlook display name, "(UTC+01:00) Amsterdam,
// Berlin, Bern, Rom, Stockholm, Wien" or "Dublin, Edinburgh, Lisbon,
// London": the first listed city that names an IANA zone, under one of the
// usual areas, and whose standard offset is the declared one when there is
// a declared one. Display names are localized, so their city lists are
// matched rather than tabulated: "Rom" and "Wien" match nothing, but
// "Amsterdam" in the same list does. "" when no city matches.
func displayNameZone(tzid string) string {
	declared, hasOffset := fixedOffsetTZID(tzid)
	cities := tzid
	if i := strings.Index(tzid, ")"); strings.HasPrefix(tzid, "(") && i > 0 {
		cities = tzid[i+1:]
	} else if hasOffset {
		return "" // a bare offset, no cities
	}
	for _, city := range strings.Split(cities, ",") {
		city = strings.ReplaceAll(strings.TrimSpace(city), " ", "_")
		if city == "" || strings.ContainsAny(city, "./\\") {
			continue
		}
		for _, region := range ianaRegions {
			loc, err := time.LoadLocation(region + "/" + city)
			if err != nil {
				continue
			}
			if hasOffset && standardOffset(loc) != declared {
				continue
			}
			return region + "/" + city
		}
	}
	return ""
}

// standardOffset is loc's offset outside summer time: the smaller of its
// January and July offsets.
func standardOffset(loc *time.Location) int {
	_, jan := time.Date(2026, 1, 15, 12, 0, 0, 0, loc).Zone()
	_, jul := time.Date(2026, 7, 15, 12, 0, 0, 0, loc).Zone()
	return min(jan, jul)
}

// fixedOffsetTZID reads a UTC offset from a TZID that is one or starts with
// one: "UTC+01:00", "GMT-0500", "UTC+2", "(UTC+05:30) Chennai, …". It
// returns the offset in seconds east of UTC.
func fixedOffsetTZID(tzid string) (int, bool) {
	s := strings.TrimPrefix(strings.TrimSpace(tzid), "(")
	switch {
	case strings.HasPrefix(s, "UTC"), strings.HasPrefix(s, "GMT"):
		s = s[3:]
	default:
		return 0, false
	}
	if s == "" || s[0] == ')' {
		return 0, true
	}
	sign := 1
	switch s[0] {
	case '+':
	case '-':
		sign = -1
	default:
		return 0, false
	}
	s = s[1:]
	end := strings.IndexAny(s, ") ")
	if end < 0 {
		end = len(s)
	}
	digits := strings.ReplaceAll(s[:end], ":", "")
	var h, m int
	var err error
	switch len(digits) {
	case 1, 2:
		h, err = strconv.Atoi(digits)
	case 3, 4:
		if h, err = strconv.Atoi(digits[:len(digits)-2]); err == nil {
			m, err = strconv.Atoi(digits[len(digits)-2:])
		}
	default:
		return 0, false
	}
	if err != nil || h > 14 || m > 59 {
		return 0, false
	}
	return sign * (h*3600 + m*60), true
}
