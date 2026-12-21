package ical

import (
	"time"

	goical "github.com/emersion/go-ical"
	"github.com/teambition/rrule-go"
)

// reanchorMinSteps is how many steps of its rule a scan must be spared before
// the rule is re-anchored: below it the walk from DTSTART is cheap and the
// series is iterated exactly as it always was.
const reanchorMinSteps = 1024

// reanchorSlack is how far before the wanted time the new anchor is kept. It
// covers the largest shift a time zone transition makes between wall-clock
// and elapsed time, and the anchor's own period, of which rrule-go only
// yields the part at or after the anchor.
const reanchorSlack = 4 * time.Hour

// recurrenceSetNear is recurrenceSet for a scan that wants only the
// occurrences starting at or after from: occurrences before from may be
// missing from the set, the ones from it on are the same.
//
// A scan gives up after maxPreWindowScan occurrences before its window, which
// an hourly series reaches in 11 years, a minutely one in 10 weeks and one
// every second in a day; past that it expanded to nothing while the
// time-range filter still reported it (review-2026-12 C9). rrule-go can only
// iterate from DTSTART, so the rule is given a later one instead.
//
// That is sound for FREQ=HOURLY, MINUTELY and SECONDLY: rrule-go steps such a
// rule through wall-clock times DTSTART + k·INTERVAL, carrying into the next
// day without regard to the zone, and applies every BY* part as a filter on
// those. Starting at one of them further on yields the same times from there.
// A COUNT is reduced by the steps skipped, which is exact only when nothing
// filters them, so a rule with both a COUNT and BY* parts is left alone, as
// is any rule that is not sub-daily (a daily series takes 270 years to
// exhaust the budget).
func recurrenceSetNear(comp *goical.Component, loc *time.Location, from time.Time) (*rrule.Set, error) {
	set, err := recurrenceSet(comp, loc)
	if err != nil || set == nil {
		return set, err
	}
	reanchor(set, from)
	return set, nil
}

// scanFrom is the time a scan of the window starting at start needs a
// series' occurrences from: an occurrence that began one length of the
// event before the window still reaches into it.
func scanFrom(start, dtstart time.Time, endOf func(time.Time) time.Time) time.Time {
	if length := endOf(dtstart).Sub(dtstart); length > 0 {
		return start.Add(-length)
	}
	return start
}

// reanchor moves set's rule to start shortly before from, when the rule is
// one recurrenceSetNear describes and far enough from it.
func reanchor(set *rrule.Set, from time.Time) {
	rule := set.GetRRule()
	if rule == nil {
		return
	}
	opts := rule.OrigOptions
	var unit int64
	switch opts.Freq {
	case rrule.HOURLY:
		unit = 3600
	case rrule.MINUTELY:
		unit = 60
	case rrule.SECONDLY:
		unit = 1
	default:
		return
	}
	filtered := len(opts.Bysetpos)+len(opts.Bymonth)+len(opts.Bymonthday)+len(opts.Byyearday)+
		len(opts.Byweekno)+len(opts.Byweekday)+len(opts.Byhour)+len(opts.Byminute)+
		len(opts.Bysecond)+len(opts.Byeaster) > 0
	if opts.Count > 0 && filtered {
		return
	}
	step := unit * int64(max(opts.Interval, 1))

	dtstart := set.GetDTStart()
	if dtstart.IsZero() {
		return
	}
	zone := dtstart.Location()
	// The rule's steps are wall-clock arithmetic, so the distance is taken
	// between wall-clock readings, as seconds on a clock without a zone.
	wall := func(t time.Time) int64 {
		y, m, d := t.Date()
		h, mi, s := t.Clock()
		return time.Date(y, m, d, h, mi, s, 0, time.UTC).Unix()
	}
	origin := wall(dtstart)
	steps := (wall(from.Add(-reanchorSlack).In(zone)) - origin) / step
	if opts.Count > 0 && steps > int64(opts.Count)-1 {
		steps = int64(opts.Count) - 1 // the last occurrence stays in the set
	}
	back := max(int64(reanchorSlack/time.Second)/step, 1)
	for range 3 {
		if steps < reanchorMinSteps {
			return
		}
		w := time.Unix(origin+steps*step, 0).UTC()
		anchor := time.Date(w.Year(), w.Month(), w.Day(), w.Hour(), w.Minute(), w.Second(), 0, zone)
		// A wall-clock time the zone skips reads back as another one, and
		// starting there would shift every later step: take an earlier one.
		if wall(anchor) != w.Unix() || !anchor.Before(from) {
			steps -= back
			continue
		}
		opts.Dtstart = anchor
		if opts.Count > 0 {
			opts.Count -= int(steps)
		}
		moved, err := rrule.NewRRule(opts)
		if err != nil {
			return
		}
		set.RRule(moved)
		return
	}
}
