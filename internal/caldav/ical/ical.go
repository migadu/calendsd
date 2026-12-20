// Package ical wraps go-ical and rrule-go with the calendar-object semantics
// the server needs: parsing, serialization, and the denormalized metadata
// computed on every PUT.
package ical

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	goical "github.com/emersion/go-ical"
	"github.com/teambition/rrule-go"
)

// Decode parses raw iCalendar bytes into a calendar object.
//
// go-ical's line decoder indexes past the end of some malformed lines (a
// parameter with an empty value at the end of the line, "X;P=") instead of
// returning an error. Every PUT body goes through here, so that panic is
// turned into the parse error it should have been.
//
// go-ical also builds each parameter value one byte at a time with string
// concatenation, so a value of n bytes costs O(n²): one 1 MiB value took
// about 100 s (review-2026-12 C2). Decode refuses data whose parameter
// values would cost more than maxParamValueCost before go-ical sees it;
// data the server already stores is read with DecodeStored.
func Decode(data []byte) (cal *goical.Calendar, err error) {
	if paramValueCost(data) > maxParamValueCost {
		return nil, errParamValuesTooLong
	}
	defer func() {
		if r := recover(); r != nil {
			cal, err = nil, fmt.Errorf("malformed iCalendar: %v", r)
		}
	}()
	return decodeLenient(data)
}

// DecodeStored is Decode for data the server already holds, without the
// cap on parameter values: an object stored before the cap must still be
// listed, exported, scheduled and redacted, not drop out as unparseable.
// The cap keeps such objects from being written, so only those remain.
func DecodeStored(data []byte) (cal *goical.Calendar, err error) {
	defer func() {
		if r := recover(); r != nil {
			cal, err = nil, fmt.Errorf("malformed iCalendar: %v", r)
		}
	}()
	return decodeLenient(data)
}

// decodeLenient decodes data, and when go-ical refuses it only for a
// parameter without a value, decodes it again with such parameters given an
// empty value (repairValuelessParams), as sabre/vobject reads them: 1026
// production objects stored through sabre did not parse otherwise, and
// clients that sent them to sabre would be refused now.
//
// A line that ends inside its parameters makes go-ical panic rather than
// fail; that is retried the same way. 8 production objects from one client,
// which wrote several attendees into one ATTENDEE line ("…;CN=Andrea
// Sasse;ATTENDEE;CUTYPE=…"), did not parse for it.
func decodeLenient(data []byte) (*goical.Calendar, error) {
	cal, err := decodeRecovering(data)
	if err != nil && (strings.Contains(err.Error(), errMissingEqualSign) || errors.Is(err, errDecodePanic)) {
		if repaired, err2 := decodeRecovering(repairValuelessParams(data)); err2 == nil {
			return repaired, nil
		}
	}
	return cal, err
}

// errDecodePanic marks a decode that go-ical gave up on with a panic.
var errDecodePanic = errors.New("malformed iCalendar")

// decodeRecovering is go-ical's Decode with a panic turned into an error
// wrapping errDecodePanic.
func decodeRecovering(data []byte) (cal *goical.Calendar, err error) {
	defer func() {
		if r := recover(); r != nil {
			cal, err = nil, fmt.Errorf("%w: %v", errDecodePanic, r)
		}
	}()
	return goical.NewDecoder(bytes.NewReader(data)).Decode()
}

// maxParamValueCost bounds the sum of the squared lengths of the parameter
// values in one iCalendar object: go-ical's decoding time is proportional
// to it, 30 to 60 ms at this bound. Real data uses a small fraction (500
// attendees with names, or a 1 KB Apple map handle, are about 10⁶), and a
// single value may still be nearly 16 KiB long.
const maxParamValueCost = 1 << 28

var errParamValuesTooLong = errors.New("malformed iCalendar: parameter values too long")

// paramValueCost returns the sum of the squared lengths of the parameter
// values in data, as go-ical's decoder would read them: lines unfolded
// (a line starting with a space or tab continues the previous one, without
// that character), each content line's name ending at ';' or ':', and each
// parameter value either quoted (up to the next '"') or ending at ';', ','
// or ':'. It stops counting a line where go-ical would refuse it, and stops
// early once the cost passes maxParamValueCost.
func paramValueCost(data []byte) int64 {
	const (
		inName = iota
		inParamName
		atValueStart
		inQuoted
		inUnquoted
		afterQuoted
		inValue
	)
	var total, n int64
	state := inName
	endValue := func() {
		total += n * n
		n = 0
	}
	for len(data) > 0 && total <= maxParamValueCost {
		line := data
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			line, data = data[:i], data[i+1:]
		} else {
			data = nil
		}
		line = bytes.TrimSuffix(line, []byte("\r"))
		if len(line) > 0 && (line[0] == ' ' || line[0] == '\t') {
			line = line[1:] // continues the logical line, in the same state
		} else {
			if state == inQuoted || state == inUnquoted {
				endValue()
			}
			state = inName
		}
		for _, c := range line {
			switch state {
			case inName:
				switch c {
				case ';':
					state = inParamName
				case ':':
					state = inValue
				}
			case inParamName:
				if c == '=' {
					state = atValueStart
				}
			case atValueStart:
				if c == '"' {
					state = inQuoted
					continue
				}
				state = inUnquoted
				fallthrough
			case inUnquoted:
				switch c {
				case ';':
					endValue()
					state = inParamName
				case ',':
					endValue()
					state = atValueStart
				case ':':
					endValue()
					state = inValue
				case '"':
					endValue()
					state = inValue
				default:
					n++
				}
			case inQuoted:
				if c == '"' {
					endValue()
					state = afterQuoted
				} else {
					n++
				}
			case afterQuoted:
				switch c {
				case ';':
					state = inParamName
				case ',':
					state = atValueStart
				default:
					state = inValue
				}
			}
		}
	}
	if state == inQuoted || state == inUnquoted {
		endValue()
	}
	return total
}

// recurrenceSet builds a component's recurrence set, first splitting any
// multi-value (comma-separated) EXDATE/RDATE property into repeated
// single-value properties. go-ical's RecurrenceSet calls Prop.DateTime on each
// EXDATE/RDATE property directly, which errors on the comma list form that
// RFC 5545 permits (EXDATE:...Z,...Z). The original component is left
// untouched: only a shallow copy with rewritten date-list props is passed on.
func recurrenceSet(comp *goical.Component, loc *time.Location) (*rrule.Set, error) {
	needsSplit := false
	for _, name := range []string{goical.PropExceptionDates, goical.PropRecurrenceDates} {
		for _, p := range comp.Props[name] {
			if strings.Contains(p.Value, ",") {
				needsSplit = true
			}
		}
	}
	if !needsSplit {
		return componentSet(comp, loc)
	}
	shallow := &goical.Component{Name: comp.Name, Props: goical.Props{}, Children: comp.Children}
	for name, props := range comp.Props {
		if name != goical.PropExceptionDates && name != goical.PropRecurrenceDates {
			shallow.Props[name] = props
			continue
		}
		var split []goical.Prop
		for _, p := range props {
			for _, v := range strings.Split(p.Value, ",") {
				cp := cloneProp(p)
				cp.Value = v
				split = append(split, cp)
			}
		}
		shallow.Props[name] = split
	}
	return componentSet(shallow, loc)
}

// componentSet is go-ical's RecurrenceSet, plus the set of an RDATE-only
// component, which go-ical treats as not recurring: DTSTART and the RDATEs,
// minus the EXDATEs (RFC 5545 §3.8.5.2). It is nil for a component that does
// not recur.
func componentSet(comp *goical.Component, loc *time.Location) (*rrule.Set, error) {
	if comp.Props.Get(goical.PropRecurrenceRule) != nil || comp.Props.Get(goical.PropRecurrenceDates) == nil {
		if err := checkRecurrence(comp, loc); err != nil {
			return nil, err
		}
		return comp.RecurrenceSet(loc)
	}
	dtstart, err := comp.Props.DateTime(goical.PropDateTimeStart, loc)
	if err != nil {
		return nil, fmt.Errorf("parsing DTSTART: %w", err)
	}
	set := &rrule.Set{}
	set.RDate(dtstart)
	for _, p := range comp.Props[goical.PropRecurrenceDates] {
		t, err := p.DateTime(loc)
		if err != nil {
			return nil, fmt.Errorf("parsing RDATE: %w", err)
		}
		set.RDate(t)
	}
	for _, p := range comp.Props[goical.PropExceptionDates] {
		t, err := p.DateTime(loc)
		if err != nil {
			return nil, fmt.Errorf("parsing EXDATE: %w", err)
		}
		set.ExDate(t)
	}
	return set, nil
}

// checkRecurrence rejects an RRULE that rrule-go would panic on (see
// checkRRule), and one starting before year 1: rrule-go builds its day masks
// when the year changes from the one it last saw, which starts as 0, so a
// rule starting in year 0 never gets them and indexes empty slices.
// Denormalize runs it on every PUT, so such a rule is refused up front
// rather than stored to fail every later expansion. componentSet runs it
// again whenever a set is built, which is what keeps an object stored before
// a check existed from being iterated on a read.
func checkRecurrence(comp *goical.Component, loc *time.Location) error {
	opt, err := comp.Props.RecurrenceRule()
	if err != nil || opt == nil {
		return nil // no rule, or one RecurrenceSet reports itself
	}
	// rrule-go starts a rule without DTSTART at the current time, so there is
	// no start to check against; one that does not parse is treated the same
	// way, although RecurrenceSet fails on it before anything is iterated.
	var start *time.Time
	if prop := comp.Props.Get(goical.PropDateTimeStart); prop != nil {
		if t, err := prop.DateTime(loc); err == nil {
			if t.Year() < 1 {
				return fmt.Errorf("recurring DTSTART %v is before year 1", t)
			}
			start = &t
		}
	}
	return checkRRule(opt, start)
}

// checkRRule rejects the rules rrule-go cannot iterate.
//
// BYDAY ordinals: it indexes its day masks with the nth weekday before
// checking the result is in range, so an ordinal past the period
// (FREQ=MONTHLY;BYDAY=8FR) panics instead of matching nothing. RFC 5545
// §3.3.10 allows at most ±53; a month holds at most five of a weekday.
//
// Sub-daily rules that can never fire: see checkSubDailyReachable.
//
// start is the rule's DTSTART, nil when the component has none.
func checkRRule(opt *rrule.ROption, start *time.Time) error {
	limit := 53
	if opt.Freq == rrule.MONTHLY || (opt.Freq == rrule.YEARLY && len(opt.Bymonth) > 0) {
		limit = 5
	}
	for _, wd := range opt.Byweekday {
		if n := wd.N(); n > limit || n < -limit {
			return fmt.Errorf("RRULE BYDAY ordinal %d is outside ±%d", n, limit)
		}
	}
	return checkSubDailyReachable(opt, start)
}

// checkSubDailyReachable rejects a FREQ=HOURLY, MINUTELY or SECONDLY rule
// whose INTERVAL steps can never land on its BYHOUR/BYMINUTE/BYSECOND values.
// rrule-go advances such a rule in a loop that only ends on a time of day the
// BY* parts accept, with no other exit: DTSTART at 00:00 with
// FREQ=HOURLY;INTERVAL=24;BYHOUR=5 visits hour 0 forever, pinning a core for
// as long as the process lives (python-dateutil, which rrule-go is a port
// of, makes the same check for the same reason).
//
// The loop steps the time of day by INTERVAL modulo the day (24 hours, 1440
// minutes, 86400 seconds; a carry into the next day does not change it), so
// from DTSTART it reaches exactly the times of day congruent to DTSTART's
// modulo gcd(INTERVAL, day). The rule is accepted when one of those passes
// the BY* parts the loop tests: BYHOUR for HOURLY, BYHOUR and BYMINUTE for
// MINUTELY, all three for SECONDLY. Without a DTSTART the start is unknown,
// and every residue has to reach one.
func checkSubDailyReachable(opt *rrule.ROption, start *time.Time) error {
	var day int
	var byHour, byMinute, bySecond []int
	switch opt.Freq {
	case rrule.HOURLY:
		day, byHour = 24, opt.Byhour
	case rrule.MINUTELY:
		day, byHour, byMinute = 24*60, opt.Byhour, opt.Byminute
	case rrule.SECONDLY:
		day, byHour, byMinute, bySecond = 24*60*60, opt.Byhour, opt.Byminute, opt.Bysecond
	default:
		return nil
	}
	if len(byHour) == 0 && len(byMinute) == 0 && len(bySecond) == 0 {
		return nil
	}
	hourOK, minuteOK, secondOK := allowedValues(byHour, 24), allowedValues(byMinute, 60), allowedValues(bySecond, 60)
	// accepted reads t, a time of day in the rule's unit, the way the loop
	// does.
	accepted := func(t int) bool {
		switch opt.Freq {
		case rrule.HOURLY:
			return hourOK[t]
		case rrule.MINUTELY:
			return hourOK[t/60] && minuteOK[t%60]
		default:
			return hourOK[t/3600] && minuteOK[t/60%60] && secondOK[t%60]
		}
	}
	step := gcd(max(opt.Interval, 1)%day, day)
	reaches := func(residue int) bool {
		for t := residue; t < day; t += step {
			if accepted(t) {
				return true
			}
		}
		return false
	}
	unreachable := fmt.Errorf("RRULE can never occur: stepping by INTERVAL=%d never reaches its BYHOUR/BYMINUTE/BYSECOND values", max(opt.Interval, 1))
	if start != nil {
		h, m, s := start.Clock()
		var first int
		switch opt.Freq {
		case rrule.HOURLY:
			first = h
		case rrule.MINUTELY:
			first = h*60 + m
		default:
			first = h*3600 + m*60 + s
		}
		if !reaches(first % step) {
			return unreachable
		}
		return nil
	}
	for residue := range step {
		if !reaches(residue) {
			return unreachable
		}
	}
	return nil
}

// allowedValues turns a BY* list into a lookup over [0, n): everything when
// the list is empty, which is how rrule-go reads an absent part. Values out
// of range are dropped; they match no time of day.
func allowedValues(list []int, n int) []bool {
	ok := make([]bool, n)
	for i := range ok {
		ok[i] = len(list) == 0
	}
	for _, v := range list {
		if v >= 0 && v < n {
			ok[v] = true
		}
	}
	return ok
}

func gcd(a, b int) int {
	for b != 0 {
		a, b = b, a%b
	}
	return a
}

// IsRecurring reports whether a component has a recurrence set: an RRULE or
// an RDATE.
func IsRecurring(comp *goical.Component) bool {
	return comp.Props.Get(goical.PropRecurrenceRule) != nil || comp.Props.Get(goical.PropRecurrenceDates) != nil
}

// overridesOf maps the RECURRENCE-ID instants (read in loc) of master's
// overrides, the other components in cal of its type and UID, to them.
// Overrides whose RECURRENCE-ID doesn't parse are left out.
func overridesOf(cal *goical.Calendar, master *goical.Component, loc *time.Location) map[int64]*goical.Component {
	uid := ""
	if p := master.Props.Get(goical.PropUID); p != nil {
		uid = p.Value
	}
	out := map[int64]*goical.Component{}
	for _, child := range cal.Children {
		if child == master || child.Name != master.Name {
			continue
		}
		if p := child.Props.Get(goical.PropUID); p == nil || p.Value != uid {
			continue
		}
		if rid := child.Props.Get(goical.PropRecurrenceID); rid != nil {
			if t, err := rid.DateTime(loc); err == nil {
				out[t.Unix()] = child
			}
		}
	}
	return out
}

// ComponentType returns the first non-VTIMEZONE component name (VEVENT, VTODO,
// VJOURNAL, …), or "" if the calendar has none. This is the type CalDAV
// filters and validates against supported-calendar-component-set.
func ComponentType(cal *goical.Calendar) string {
	for _, child := range cal.Children {
		if child.Name != goical.CompTimezone {
			return child.Name
		}
	}
	return ""
}

// NormalizeCRLF restores CRLF line endings, undoing the \r-stripping the
// PROPFIND calendar-data handler applies before XML output. go-ical's parser
// requires CRLF.
func NormalizeCRLF(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\n", "\r\n")
}

// Encode serializes a calendar object to iCalendar bytes, enforcing go-ical's
// component validation (DTSTAMP required on VEVENT, etc.).
func Encode(cal *goical.Calendar) ([]byte, error) {
	var buf bytes.Buffer
	if err := goical.NewEncoder(&buf).Encode(cal); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// EncodeLenient serializes without validation: real-world objects (and the
// corpus fixtures) omit required properties such as DTSTAMP, and the server
// must round-trip them anyway. Property order is name-sorted (go-ical's prop
// map loses source order).
func EncodeLenient(cal *goical.Calendar) []byte {
	var buf bytes.Buffer
	encodeComponent(&buf, cal.Component)
	return buf.Bytes()
}

func encodeComponent(buf *bytes.Buffer, comp *goical.Component) {
	writeContentLine(buf, "BEGIN:"+comp.Name)
	names := make([]string, 0, len(comp.Props))
	for name := range comp.Props {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		for _, prop := range comp.Props[name] {
			writeContentLine(buf, formatProp(&prop))
		}
	}
	for _, child := range comp.Children {
		encodeComponent(buf, child)
	}
	writeContentLine(buf, "END:"+comp.Name)
}

func formatProp(prop *goical.Prop) string {
	var b strings.Builder
	b.WriteString(prop.Name)
	paramNames := make([]string, 0, len(prop.Params))
	for name := range prop.Params {
		paramNames = append(paramNames, name)
	}
	slices.Sort(paramNames)
	for _, name := range paramNames {
		b.WriteString(";" + name + "=")
		for i, v := range prop.Params[name] {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(paramValue(v))
		}
	}
	b.WriteString(":" + prop.Value)
	return b.String()
}

// paramEscaper applies RFC 6868 to the characters a parameter value cannot
// hold as they are.
var paramEscaper = strings.NewReplacer("\r\n", "^n", "\n", "^n", "\r", "^n", `"`, "^'")

// paramValue renders one parameter value: a double quote or line break is
// RFC 6868-encoded, and a value containing ; : or , is quoted. A ^ is left
// alone: go-ical keeps values as written, without decoding RFC 6868, so one
// is already part of an encoding.
func paramValue(v string) string {
	v = paramEscaper.Replace(v)
	if strings.ContainsAny(v, ";:,") {
		return `"` + v + `"`
	}
	return v
}

// writeContentLine folds at 75 octets per RFC 5545 §3.1, counting the
// leading space of a continuation line, and never inside a UTF-8 sequence.
func writeContentLine(buf *bytes.Buffer, line string) {
	const limit = 75
	for n := limit; len(line) > n; n = limit - 1 {
		cut := n
		for !utf8.RuneStart(line[cut]) {
			cut--
		}
		buf.WriteString(line[:cut] + "\r\n ")
		line = line[cut:]
	}
	buf.WriteString(line + "\r\n")
}
