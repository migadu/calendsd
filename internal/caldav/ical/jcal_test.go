package ical

import (
	"encoding/json"
	"reflect"
	"testing"
)

// jcalProps returns the jCal properties of the first component under the
// root, by name.
func jcalProps(t *testing.T, data []byte) map[string][]any {
	t.Helper()
	var root []any
	if err := json.Unmarshal(data, &root); err != nil {
		t.Fatal(err)
	}
	out := map[string][]any{}
	for _, comp := range root[2].([]any) {
		c := comp.([]any)
		if c[0] != "vevent" && c[0] != "vtimezone" {
			continue
		}
		for _, p := range c[1].([]any) {
			prop := p.([]any)
			out[prop[0].(string)] = prop
		}
		for _, sub := range c[2].([]any) {
			for _, p := range sub.([]any)[1].([]any) {
				prop := p.([]any)
				out[prop[0].(string)] = prop
			}
		}
	}
	return out
}

// jCal used to pass several value types through in their iCalendar form: a
// list as one comma-joined string, ATTENDEE as "unknown", a UTC offset
// without its colon, a PERIOD as "start/end", and every RRULE part (UNTIL
// included) as a string. Decoding didn't undo the jCal forms either.
func TestJCalRFC7265(t *testing.T) {
	data := ics(
		"BEGIN:VTIMEZONE", "TZID:Custom",
		"BEGIN:STANDARD", "DTSTART:19701101T020000",
		"TZOFFSETFROM:-0400", "TZOFFSETTO:-0500", "END:STANDARD",
		"END:VTIMEZONE",
		"BEGIN:VEVENT", "UID:j", "DTSTAMP:20260101T000000Z",
		"DTSTART:20260302T090000Z",
		"RRULE:FREQ=WEEKLY;INTERVAL=2;BYDAY=MO,WE;UNTIL=20261231T000000Z",
		"EXDATE:20260304T090000Z,20260316T090000Z",
		"RDATE;VALUE=PERIOD:20260401T090000Z/20260401T100000Z",
		`CATEGORIES:a,b\,c`,
		"GEO:37.386013;-122.082932",
		"ATTENDEE:mailto:a@example.org",
		"END:VEVENT",
	)
	cal, err := Decode(data)
	if err != nil {
		t.Fatal(err)
	}
	out, err := JCal(cal)
	if err != nil {
		t.Fatal(err)
	}
	got := jcalProps(t, out)
	for name, want := range map[string]any{
		"exdate":       []any{"exdate", map[string]any{}, "date-time", "2026-03-04T09:00:00Z", "2026-03-16T09:00:00Z"},
		"rdate":        []any{"rdate", map[string]any{}, "period", []any{"2026-04-01T09:00:00Z", "2026-04-01T10:00:00Z"}},
		"categories":   []any{"categories", map[string]any{}, "text", "a", "b,c"},
		"geo":          []any{"geo", map[string]any{}, "float", []any{37.386013, -122.082932}},
		"attendee":     []any{"attendee", map[string]any{}, "cal-address", "mailto:a@example.org"},
		"tzoffsetfrom": []any{"tzoffsetfrom", map[string]any{}, "utc-offset", "-04:00"},
		"rrule": []any{"rrule", map[string]any{}, "recur", map[string]any{
			"freq": "WEEKLY", "interval": 2.0, "byday": []any{"MO", "WE"}, "until": "2026-12-31T00:00:00Z",
		}},
	} {
		if !reflect.DeepEqual(got[name], want) {
			t.Errorf("%s:\n got %#v\nwant %#v", name, got[name], want)
		}
	}

	back, err := DecodeJCal(out)
	if err != nil {
		t.Fatal(err)
	}
	orig, decoded := cal.Children, back.Children
	for i, comp := range orig {
		for name, props := range comp.Props {
			for _, p := range props {
				if name == "RRULE" {
					continue // part order differs; checked below
				}
				dp := decoded[i].Props.Get(name)
				if dp == nil || dp.Value != p.Value || dp.Params.Get("VALUE") != p.Params.Get("VALUE") {
					t.Errorf("%s round-trip = %+v, want %+v", name, dp, p)
				}
			}
		}
	}
	for _, sub := range back.Children[0].Children {
		if v := sub.Props.Get("TZOFFSETFROM").Value; v != "-0400" {
			t.Errorf("TZOFFSETFROM round-trip = %q, want -0400", v)
		}
	}
	if rr := back.Children[1].Props.Get("RRULE").Value; rr != "FREQ=WEEKLY;BYDAY=MO,WE;INTERVAL=2;UNTIL=20261231T000000Z" {
		t.Errorf("RRULE round-trip = %q", rr)
	}
}

// REQUEST-STATUS is a structure of ";"-separated parts. As one jCal text its
// separators came back escaped ("2.0\;Success"), so it is an array of the
// parts (RFC 7265 §3.4.1.3), each escaped on its own.
func TestJCalRequestStatus(t *testing.T) {
	data := ics(
		"BEGIN:VEVENT", "UID:rs", "DTSTAMP:20260101T000000Z",
		"DTSTART:20260302T090000Z",
		"REQUEST-STATUS:2.0;Success",
		`REQUEST-STATUS:3.1;Invalid value\; see data;DTSTART:96-Apr-01`,
		"END:VEVENT",
	)
	cal, err := Decode(data)
	if err != nil {
		t.Fatal(err)
	}
	out, err := JCal(cal)
	if err != nil {
		t.Fatal(err)
	}
	want := []any{"request-status", map[string]any{}, "text",
		[]any{"3.1", "Invalid value; see data", "DTSTART:96-Apr-01"}}
	if got := jcalProps(t, out)["request-status"]; !reflect.DeepEqual(got, want) {
		t.Errorf("jCal:\n got %#v\nwant %#v", got, want)
	}
	back, err := DecodeJCal(out)
	if err != nil {
		t.Fatal(err)
	}
	got := back.Children[0].Props["REQUEST-STATUS"]
	if len(got) != 2 || got[0].Value != "2.0;Success" ||
		got[1].Value != `3.1;Invalid value\; see data;DTSTART:96-Apr-01` {
		t.Errorf("round-trip = %+v", got)
	}
	if _, err := DecodeJCal([]byte(`["vcalendar",[],[["vevent",[["request-status",{},"text",["2.0",1]]],[]]]]`)); err == nil {
		t.Error("a structured text value holding a number was accepted")
	}
	if _, err := DecodeJCal([]byte(`["vcalendar",[],[["vevent",[["summary",{},"text",["a","b"]]],[]]]]`)); err == nil {
		t.Error("an array was accepted as the value of a plain text property")
	}
}

// Properties of one name used to come back sorted by their JSON form, which
// reordered a client's attendees and comments on every jCal round-trip.
func TestJCalKeepsOrderOfSameNameProperties(t *testing.T) {
	lines := []string{
		"ATTENDEE;CN=Zoe:mailto:zoe@example.org",
		"ATTENDEE;CN=Alpha:mailto:alpha@example.org",
		"ATTENDEE;CN=Mid:mailto:mid@example.org",
		"COMMENT:first", "COMMENT:second", "COMMENT:first",
	}
	data := ics(append(append([]string{"BEGIN:VEVENT", "UID:o", "DTSTAMP:20260101T000000Z",
		"DTSTART:20260302T090000Z"}, lines...), "END:VEVENT")...)
	cal, err := Decode(data)
	if err != nil {
		t.Fatal(err)
	}
	out, err := JCal(cal)
	if err != nil {
		t.Fatal(err)
	}
	again, err := JCal(cal)
	if err != nil || string(again) != string(out) {
		t.Errorf("jCal output is not deterministic:\n%s\n%s", out, again)
	}
	back, err := DecodeJCal(out)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, name := range []string{"ATTENDEE", "COMMENT"} {
		for _, p := range back.Children[0].Props[name] {
			if cn := p.Params.Get("CN"); cn != "" {
				got = append(got, name+";CN="+cn+":"+p.Value)
			} else {
				got = append(got, name+":"+p.Value)
			}
		}
	}
	if !reflect.DeepEqual(got, lines) {
		t.Errorf("order after a round-trip:\n got %q\nwant %q", got, lines)
	}
}
