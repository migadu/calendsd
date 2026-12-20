package ical

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"
)

// objectWithZone is a VEVENT in the zone "Foo" whose VTIMEZONE has the given
// observances, each one STANDARD block with the given RRULE ("" for none).
func objectWithZone(observances int, rule string) []byte {
	var b strings.Builder
	b.WriteString("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//t//EN\r\nBEGIN:VTIMEZONE\r\nTZID:Foo\r\n")
	for i := 0; i < observances; i++ {
		b.WriteString("BEGIN:STANDARD\r\nDTSTART:19700101T000000\r\nTZOFFSETFROM:+0100\r\nTZOFFSETTO:+0100\r\n")
		if rule != "" {
			b.WriteString("RRULE:" + rule + "\r\n")
		}
		b.WriteString("END:STANDARD\r\n")
	}
	b.WriteString("END:VTIMEZONE\r\nBEGIN:VEVENT\r\nUID:u\r\nDTSTAMP:20270101T000000Z\r\n" +
		"DTSTART;TZID=Foo:20270111T100000\r\nDTEND;TZID=Foo:20270111T110000\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")
	return []byte(b.String())
}

// One object's VTIMEZONEs are parsed within one budget. Before it, 9000
// observances of FREQ=SECONDLY (about 1 MiB, under the PUT limit) took 14 s
// and 6.6 GB in one Denormalize (review-2026-12 C1).
func TestVTimezoneParsingIsBounded(t *testing.T) {
	for name, data := range map[string][]byte{
		"secondly observances": objectWithZone(9000, "FREQ=SECONDLY"),
		"yearly observances":   objectWithZone(9000, "FREQ=YEARLY;BYMONTH=10;BYDAY=-1SU"),
		"plain observances":    objectWithZone(20000, ""),
		// No instance ever: rrule-go looked for one up to 9999, 12 s for
		// these thousand, none of it charged to the budget.
		"never-matching observances": objectWithZone(1000, "FREQ=YEARLY;BYMONTH=2;BYMONTHDAY=30"),
	} {
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		start := time.Now()
		_, err := Denormalize(data)
		took := time.Since(start)
		runtime.ReadMemStats(&after)
		allocated := after.TotalAlloc - before.TotalAlloc
		t.Logf("%s: %d bytes, %v, %d MB allocated, err %v", name, len(data), took, allocated>>20, err)
		if took > 5*time.Second || allocated > 1<<30 {
			t.Errorf("%s: %v and %d MB for one Denormalize", name, took, allocated>>20)
		}
	}
}

// A real zone fits the budget many times over, and a rule that is not
// yearly makes the zone unusable rather than wrong.
func TestVTimezoneBudgetAndFrequency(t *testing.T) {
	zone := func(rule string) string {
		return fmt.Sprintf("BEGIN:VCALENDAR\r\nBEGIN:VTIMEZONE\r\nTZID:Foo\r\n"+
			"BEGIN:STANDARD\r\nDTSTART:16011028T030000\r\nTZOFFSETFROM:+0200\r\nTZOFFSETTO:+0100\r\nRRULE:%s\r\nEND:STANDARD\r\n"+
			"BEGIN:DAYLIGHT\r\nDTSTART:16010325T020000\r\nTZOFFSETFROM:+0100\r\nTZOFFSETTO:+0200\r\nRRULE:FREQ=YEARLY;BYMONTH=3;BYDAY=-1SU\r\nEND:DAYLIGHT\r\n"+
			"END:VTIMEZONE\r\nEND:VCALENDAR\r\n", rule)
	}
	cal, err := Decode([]byte(zone("FREQ=YEARLY;BYMONTH=10;BYDAY=-1SU")))
	if err != nil {
		t.Fatal(err)
	}
	budget := newTZBudget()
	z := parseVTimezone(cal.Children[0], budget)
	if z == nil || len(z.transitions) < 250 {
		t.Fatalf("a European zone parsed to %v", z)
	}
	if used := maxTZTransitions - budget.left; used > maxTZTransitions/10 {
		t.Errorf("a European zone used %d of %d", used, maxTZTransitions)
	}
	if got := z.offsetAtInstant(time.Date(2027, 7, 1, 0, 0, 0, 0, time.UTC)); got != 7200 {
		t.Errorf("summer offset = %d, want 7200", got)
	}

	cal, err = Decode([]byte(zone("FREQ=HOURLY;BYSETPOS=2")))
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if z := parseVTimezone(cal.Children[0], newTZBudget()); z != nil {
		t.Errorf("an hourly observance parsed to %d transitions", len(z.transitions))
	}
	if took := time.Since(start); took > time.Second {
		t.Errorf("refusing an hourly observance took %v", took)
	}

	// A rule with no instance leaves its observance's onset; one with an
	// instance every few years (29 February) keeps them.
	for rule, want := range map[string]bool{
		"FREQ=YEARLY;BYMONTH=2;BYMONTHDAY=30":          false,
		"FREQ=YEARLY;BYMONTH=2;BYMONTHDAY=29;BYDAY=SU": true,
	} {
		cal, _ = Decode([]byte(zone(rule)))
		start := time.Now()
		z := parseVTimezone(cal.Children[0], newTZBudget())
		if took := time.Since(start); took > 100*time.Millisecond {
			t.Errorf("%s took %v", rule, took)
		}
		if z == nil {
			t.Fatalf("%s: the zone did not parse", rule)
		}
		found := false
		for _, tr := range z.transitions {
			found = found || (tr.offset == 3600 && tr.at.Year() > 2000)
		}
		if found != want {
			t.Errorf("%s: onsets after 2000 = %v, want %v", rule, found, want)
		}
	}

	spent := &tzBudget{}
	cal, _ = Decode([]byte(zone("FREQ=YEARLY;BYMONTH=10;BYDAY=-1SU")))
	if z := parseVTimezone(cal.Children[0], spent); z != nil {
		t.Error("a zone parsed with no budget left")
	}
}
