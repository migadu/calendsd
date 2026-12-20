package ical

import (
	"strings"
	"testing"

	goical "github.com/emersion/go-ical"
)

// A parameter without a value ("ATTENDEE;RSVP:…"), which sabre/vobject
// accepted and stored, is read as one with an empty value. go-ical refused
// the whole object: 1026 production objects did not parse.
func TestValuelessParametersAreRead(t *testing.T) {
	data := []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//t//EN\r\nBEGIN:VEVENT\r\nUID:p\r\n" +
		"DTSTAMP:20270101T000000Z\r\nDTSTART:20270111T100000Z\r\nDTEND:20270111T110000Z\r\n" +
		"ORGANIZER;CN=\"Smith; Ops: EMEA\";X-SENT:mailto:o@example.org\r\n" +
		"ATTENDEE;RSVP;CN=Bob;PARTSTAT=NEEDS-ACTION;X-FLAG:mailto:bob@exam\r\n ple.org\r\n" +
		"X-THING;LONE:a=b;c\r\n" +
		"SUMMARY:Ok\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")
	for name, decode := range map[string]func([]byte) (*goical.Calendar, error){
		"Decode": Decode, "DecodeStored": DecodeStored,
	} {
		cal, err := decode(data)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		ev := cal.Children[0]
		org := ev.Props.Get("ORGANIZER")
		if org.Params.Get("CN") != "Smith; Ops: EMEA" || org.Value != "mailto:o@example.org" {
			t.Errorf("%s: ORGANIZER = %+v", name, org)
		}
		att := ev.Props.Get("ATTENDEE")
		if att.Value != "mailto:bob@example.org" || att.Params.Get("CN") != "Bob" || att.Params.Get("PARTSTAT") != "NEEDS-ACTION" {
			t.Errorf("%s: ATTENDEE = %+v", name, att)
		}
		if _, ok := att.Params["RSVP"]; !ok {
			t.Errorf("%s: the valueless RSVP parameter was lost", name)
		}
		if v := ev.Props.Get("X-THING").Value; v != "a=b;c" {
			t.Errorf("%s: X-THING value = %q", name, v)
		}
	}
	if _, err := Denormalize(data); err != nil {
		t.Errorf("Denormalize: %v", err)
	}
	if got := string(repairValuelessParams([]byte("A;B=\"x;y\";C:v;w"))); got != "A;B=\"x;y\";C=:v;w" {
		t.Errorf("repairLine = %q", got)
	}
	if !strings.Contains(string(repairValuelessParams(data)), "ATTENDEE;RSVP=;CN=Bob") {
		t.Error("the repair did not give RSVP an empty value")
	}
}
