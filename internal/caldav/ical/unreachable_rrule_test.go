package ical

import (
	"strings"
	"testing"
	"time"
)

func eventWithRule(dtstart, rule string) []byte {
	return []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//t//EN\r\n" +
		"BEGIN:VEVENT\r\nUID:spin\r\nDTSTAMP:20260101T000000Z\r\n" +
		"DTSTART:" + dtstart + "\r\nDURATION:PT1H\r\nRRULE:" + rule + "\r\n" +
		"END:VEVENT\r\nEND:VCALENDAR\r\n")
}

// within fails the test when fn is still running after a few seconds. The
// rules below made rrule-go loop forever; a regression must fail here
// instead of hanging the suite until its global timeout.
func within(t *testing.T, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("%s did not return", what)
	}
}

// unreachableRules can never produce an occurrence from DTSTART
// 2026-09-01T00:00:00Z: the INTERVAL steps stay on the start's own time of
// day, which the BY* part excludes.
var unreachableRules = []string{
	"FREQ=HOURLY;INTERVAL=24;BYHOUR=5;COUNT=2",
	"FREQ=HOURLY;INTERVAL=24;BYHOUR=5",
	"FREQ=HOURLY;INTERVAL=48;BYHOUR=5",
	"FREQ=HOURLY;INTERVAL=2;BYHOUR=5,7",
	"FREQ=MINUTELY;INTERVAL=60;BYMINUTE=30",
	"FREQ=MINUTELY;INTERVAL=1440;BYHOUR=5",
	"FREQ=SECONDLY;INTERVAL=60;BYSECOND=30",
	"FREQ=SECONDLY;INTERVAL=3600;BYMINUTE=30",
	"FREQ=SECONDLY;INTERVAL=86400;BYHOUR=5;UNTIL=20270101T000000Z",
}

// TestDenormalizeRejectsUnreachableRule: a PUT of such a rule is refused,
// promptly, instead of spinning in the recurrence iterator.
func TestDenormalizeRejectsUnreachableRule(t *testing.T) {
	for _, rule := range unreachableRules {
		within(t, "Denormalize of "+rule, func() {
			_, err := Denormalize(eventWithRule("20260901T000000Z", rule))
			if err == nil || !strings.Contains(err.Error(), "can never occur") {
				t.Errorf("%s: err = %v, want the rule refused as unreachable", rule, err)
			}
		})
	}
}

// TestStoredUnreachableRuleIsNotIterated covers an object stored before the
// check existed: every read path that builds a recurrence set reports an
// error for it rather than iterating.
func TestStoredUnreachableRuleIsNotIterated(t *testing.T) {
	start := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 1, 0)
	for _, rule := range unreachableRules {
		data := eventWithRule("20260901T000000Z", rule)
		within(t, "reading "+rule, func() {
			cal, err := Decode(data)
			if err != nil {
				t.Fatal(err)
			}
			event := cal.Children[0]
			if _, err := EventInTimeRange(event, start, end, time.UTC); err == nil {
				t.Errorf("%s: EventInTimeRange accepted the rule", rule)
			}
			if _, err := Expand(cal, start, end, time.UTC); err == nil {
				t.Errorf("%s: Expand accepted the rule", rule)
			}
			if _, err := AlarmsInTimeRangeRecurring(cal, event, start, end, time.UTC); err == nil {
				t.Errorf("%s: AlarmsInTimeRangeRecurring accepted the rule", rule)
			}
			// Free-busy skips an object it cannot expand; it must return.
			if _, err := GenerateFreeBusy([][]byte{data}, start, end, time.UTC, start); err != nil {
				t.Logf("%s: GenerateFreeBusy: %v", rule, err)
			}
		})
	}
}

// TestReachableSubDailyRulesStillWork: the check only refuses rules that can
// never fire. A rule whose steps do reach its BY* values keeps its
// occurrences, including when DTSTART itself is not one of them.
func TestReachableSubDailyRulesStillWork(t *testing.T) {
	for _, tc := range []struct {
		dtstart, rule string
		first         time.Time
	}{
		{"20260901T000000Z", "FREQ=HOURLY;INTERVAL=5;BYHOUR=5;COUNT=2", time.Date(2026, 9, 1, 5, 0, 0, 0, time.UTC)},
		{"20260901T050000Z", "FREQ=HOURLY;INTERVAL=24;BYHOUR=5;COUNT=2", time.Date(2026, 9, 1, 5, 0, 0, 0, time.UTC)},
		{"20260901T000000Z", "FREQ=MINUTELY;INTERVAL=90;BYMINUTE=30;COUNT=2", time.Date(2026, 9, 1, 1, 30, 0, 0, time.UTC)},
		{"20260901T000030Z", "FREQ=SECONDLY;INTERVAL=60;BYSECOND=30;COUNT=2", time.Date(2026, 9, 1, 0, 0, 30, 0, time.UTC)},
		{"20260901T000000Z", "FREQ=HOURLY;BYHOUR=9,17;COUNT=4", time.Date(2026, 9, 1, 9, 0, 0, 0, time.UTC)},
	} {
		within(t, "Denormalize of "+tc.rule, func() {
			d, err := Denormalize(eventWithRule(tc.dtstart, tc.rule))
			if err != nil {
				t.Errorf("%s from %s: %v", tc.rule, tc.dtstart, err)
				return
			}
			cal, err := Decode(eventWithRule(tc.dtstart, tc.rule))
			if err != nil {
				t.Fatal(err)
			}
			set, err := recurrenceSet(cal.Children[0], time.UTC)
			if err != nil {
				t.Errorf("%s: %v", tc.rule, err)
				return
			}
			if got, ok := set.Iterator()(); !ok || !got.Equal(tc.first) {
				t.Errorf("%s from %s: first occurrence %v (%v), want %v", tc.rule, tc.dtstart, got, ok, tc.first)
			}
			if d.LastOccurrence == nil {
				t.Errorf("%s: no last occurrence", tc.rule)
			}
		})
	}
}

// TestUnreachableRuleWithoutDTSTART: rrule-go starts a rule that has no
// DTSTART at the current time, so the rule must be reachable from any start.
func TestUnreachableRuleWithoutDTSTART(t *testing.T) {
	todo := func(rule string) []byte {
		return []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//t//EN\r\n" +
			"BEGIN:VTODO\r\nUID:spin\r\nDTSTAMP:20260101T000000Z\r\nRRULE:" + rule + "\r\n" +
			"END:VTODO\r\nEND:VCALENDAR\r\n")
	}
	within(t, "Denormalize", func() {
		if _, err := Denormalize(todo("FREQ=HOURLY;INTERVAL=24;BYHOUR=5")); err == nil {
			t.Error("a rule unreachable from most starts was accepted without DTSTART")
		}
		if _, err := Denormalize(todo("FREQ=HOURLY;INTERVAL=5;BYHOUR=5")); err != nil {
			t.Errorf("a rule reachable from every start was refused: %v", err)
		}
	})
}
