package ical

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	goical "github.com/emersion/go-ical"
)

// decodedParamCost is what paramValueCost estimates: the sum of the squared
// lengths of the parameter values go-ical actually decoded.
func decodedParamCost(cal *goical.Calendar) int64 {
	var total int64
	var walk func(c *goical.Component)
	walk = func(c *goical.Component) {
		for _, props := range c.Props {
			for _, p := range props {
				for _, values := range p.Params {
					for _, v := range values {
						total += int64(len(v)) * int64(len(v))
					}
				}
			}
		}
		for _, child := range c.Children {
			walk(child)
		}
	}
	walk(cal.Component)
	return total
}

// iCalendarSamples are the iCalendar objects in the test data and the
// recorded corpus, plus hand-written cases for folding and quoting.
func iCalendarSamples(t *testing.T) map[string][]byte {
	samples := map[string][]byte{
		"folded quoted": []byte("BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nATTENDEE;CN=\"Smith: Ops;\r\n  EMEA\";ROLE=REQ-PARTICIPANT,X:mailto:a@x\r\nX-APPLE-STRUCTURED-LOCATION;VALUE=URI;X-ADDRESS=\"1 Main St\";X-TITLE=Home:geo:1,2\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"),
		"lf only":       []byte("BEGIN:VCALENDAR\nBEGIN:VEVENT\nDTSTART;TZID=Europe/Zurich;VALUE=DATE-TIME:20270101T100000\nEND:VEVENT\nEND:VCALENDAR\n"),
	}
	files, _ := filepath.Glob("testdata/*.ics")
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		samples[f] = data
	}
	// The corpus records hold iCalendar bodies as JSON strings.
	records, _ := filepath.Glob("../../../testdata/corpus/*.json")
	for _, f := range records {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var walk func(v any)
		walk = func(v any) {
			switch v := v.(type) {
			case string:
				if strings.HasPrefix(v, "BEGIN:VCALENDAR") {
					samples[f+"#"+v[:min(len(v), 40)]] = []byte(v)
				}
			case []any:
				for _, e := range v {
					walk(e)
				}
			case map[string]any:
				for _, e := range v {
					walk(e)
				}
			}
		}
		var doc any
		if json.Unmarshal(raw, &doc) == nil {
			walk(doc)
		}
	}
	return samples
}

// paramValueCost counts exactly the parameter values go-ical decodes.
func TestParamValueCostMatchesGoICal(t *testing.T) {
	checked := 0
	for name, data := range iCalendarSamples(t) {
		cal, err := goical.NewDecoder(bytes.NewReader(data)).Decode()
		if err != nil {
			continue
		}
		checked++
		if got, want := paramValueCost(data), decodedParamCost(cal); got != want {
			t.Errorf("%s: paramValueCost = %d, go-ical decoded %d", name, got, want)
		}
	}
	if checked < 20 {
		t.Errorf("only %d samples decoded", checked)
	}
	t.Logf("%d samples", checked)
}

// Long parameter values are refused before go-ical's quadratic decoding;
// a single value of 15 KiB still decodes (review-2026-12 C2).
func TestDecodeRefusesCostlyParamValues(t *testing.T) {
	event := func(param string) []byte {
		return []byte("BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID;" + param + ":x\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")
	}
	for name, data := range map[string][]byte{
		"one 1 MiB value":    event("X=" + strings.Repeat("a", 1<<20)),
		"one 1 MiB quoted":   event(`X="` + strings.Repeat("a", 1<<20) + `"`),
		"many 20 KiB values": event(strings.TrimSuffix(strings.Repeat("X="+strings.Repeat("a", 20<<10)+";", 50), ";")),
		"folded 1 MiB value": event("X=" + strings.Repeat(strings.Repeat("a", 74)+"\r\n ", 14000)),
		"1 MiB unterminated": event(`X="` + strings.Repeat("a", 1<<20)),
	} {
		start := time.Now()
		_, err := Decode(data)
		if took := time.Since(start); err == nil || took > time.Second {
			t.Errorf("%s: err %v after %v, want a quick refusal", name, err, took)
		}
	}

	ok := event(`X-APPLE-MAPKIT-HANDLE="` + strings.Repeat("Q", 15<<10) + `";CN="` + strings.Repeat("n", 100) + `"`)
	cal, err := Decode(ok)
	if err != nil {
		t.Fatalf("a 15 KiB value: %v", err)
	}
	if v := cal.Children[0].Props.Get("UID").Params.Get("X-APPLE-MAPKIT-HANDLE"); len(v) != 15<<10 {
		t.Errorf("value decoded to %d bytes", len(v))
	}
}

// An object stored before the cap, over it, is refused as a write but still
// read: Denormalize (a refresh, a server-side update) and DecodeStored (lists,
// export, scheduling, redaction) parse it. Behind the cap in Decode itself it
// dropped out of all of them as unparseable.
func TestStoredObjectOverTheCapIsStillRead(t *testing.T) {
	data := []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//t//EN\r\nBEGIN:VEVENT\r\nUID:old\r\n" +
		"DTSTAMP:20270101T000000Z\r\nDTSTART:20270111T100000Z\r\nDTEND:20270111T110000Z\r\n" +
		"LOCATION;X-APPLE-MAPKIT-HANDLE=\"" + strings.Repeat("Q", 20<<10) + "\":Office\r\n" +
		"END:VEVENT\r\nEND:VCALENDAR\r\n")
	if _, err := Decode(data); err == nil {
		t.Fatal("a 20 KiB value was accepted for writing")
	}
	if _, err := DecodeStored(data); err != nil {
		t.Errorf("DecodeStored: %v", err)
	}
	if d, err := Denormalize(data); err != nil || d.UID != "old" {
		t.Errorf("Denormalize = %+v, %v", d, err)
	}
}
