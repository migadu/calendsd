package caldav_test

// Limits and framing of outbound iMIP: the message size and pending-job caps,
// the recipient actually used, the relay's From name, header line lengths,
// and the log level of an ordinary enqueue.

import (
	"bytes"
	"context"
	"log/slog"
	"mime"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"strings"
	"testing"

	goical "github.com/emersion/go-ical"

	"github.com/migadu/calendsd/internal/caldav"
	"github.com/migadu/calendsd/internal/caldav/ical"
	"github.com/migadu/calendsd/internal/dav"
	"github.com/migadu/calendsd/internal/jobs"
)

// relayMsg is a significant REQUEST from organizer@example.org.
func relayMsg(recipient, summary string) *ical.Message {
	ev := &goical.Component{Name: "VEVENT", Props: goical.Props{}}
	ev.Props.SetText("UID", "u1")
	ev.Props.SetText("SUMMARY", summary)
	cal := goical.NewCalendar()
	cal.Children = append(cal.Children, ev)
	return &ical.Message{
		Method: "REQUEST", UID: "u1", Sender: "mailto:organizer@example.org", Recipient: recipient,
		SignificantChange: true, Calendar: cal,
	}
}

func asPrincipal(principal string) *http.Request {
	return httptest.NewRequest("PUT", "/", nil).WithContext(dav.ContextWithPrincipal(context.Background(), principal))
}

func headerLines(t *testing.T, email []byte) []string {
	t.Helper()
	head, _, ok := strings.Cut(string(email), "\r\n\r\n")
	if !ok {
		t.Fatalf("no header/body separator in:\n%.200s", email)
	}
	return strings.Split(head, "\r\n")
}

// TestIMipRefusesOversizedMessage: each external attendee's queue row holds
// the whole framed message, so an object over the cap is not mailed at all.
func TestIMipRefusesOversizedMessage(t *testing.T) {
	spy := &spyMailer{}
	durable := &fakeDurable{}
	p := &caldav.IMipPlugin{SenderEmail: "server@example.org", Mailer: spy, Durable: durable}
	msg := relayMsg("mailto:guest@ext.example", "Lunch")
	msg.Calendar.Children[0].Props.SetText("DESCRIPTION", strings.Repeat("x", 1<<20))

	if !p.DeliverExternalAsync(asPrincipal("principals/alice"), msg, "") {
		t.Fatal("DeliverExternalAsync returned false; want handled")
	}
	if !strings.HasPrefix(msg.ScheduleStatus, "5.3;Event is too large") {
		t.Errorf("status = %q, want the too-large refusal", msg.ScheduleStatus)
	}
	if durable.count() != 0 || spy.msg != nil {
		t.Errorf("an oversized message was queued (%d) or sent (%v)", durable.count(), spy.msg != nil)
	}
}

// TestIMipPendingCap: a principal over the pending-job cap gets a terminal
// status. The send is not queued, and not sent inline either, which would
// only move the cost onto the request.
func TestIMipPendingCap(t *testing.T) {
	spy := &spyMailer{}
	durable := &fakeDurable{err: jobs.ErrPendingLimit}
	wb := &writeBackRec{}
	p := &caldav.IMipPlugin{SenderEmail: "server@example.org", Mailer: spy, Durable: durable, WriteBack: wb.fn()}
	msg := relayMsg("mailto:guest@ext.example", "Lunch")

	if !p.DeliverExternalAsync(asPrincipal("principals/alice"), msg, "calendars/alice/default/u1.ics") {
		t.Fatal("DeliverExternalAsync returned false; want handled")
	}
	if !strings.HasPrefix(msg.ScheduleStatus, "5.3;Too many invitations") {
		t.Errorf("status = %q, want the queue-full refusal", msg.ScheduleStatus)
	}
	if spy.msg != nil {
		t.Error("the send fell back to a synchronous delivery")
	}
	if !wb.called || wb.status != msg.ScheduleStatus {
		t.Errorf("write-back = %+v, want the refusal stored on the object", wb)
	}
}

// TestIMipJobCarriesPrincipal: the job names the authenticated principal, the
// queue's coalesce identity and what the pending cap counts, and the attendee
// address as the object spells it, for the status write-back.
func TestIMipJobCarriesPrincipal(t *testing.T) {
	durable := &fakeDurable{}
	p := &caldav.IMipPlugin{SenderEmail: "server@example.org", Mailer: &spyMailer{}, Durable: durable}
	msg := relayMsg("MAILTO:Guest@Ext.Example", "Lunch")
	p.DeliverExternalAsync(asPrincipal("principals/alice"), msg, "calendars/alice/default/u1.ics")

	args := durable.first(t).argMap(t)
	if args["principal"] != "principals/alice" || args["recipient"] != "Guest@Ext.Example" || args["attendee"] != "MAILTO:Guest@Ext.Example" {
		t.Fatalf("job args principal=%v recipient=%v attendee=%v", args["principal"], args["recipient"], args["attendee"])
	}

	wb := &writeBackRec{}
	p.WriteBack = wb.fn()
	if err := p.DurableHandler(t.Context(), durable.first(t).asJob(nil)); err != nil {
		t.Fatal(err)
	}
	if wb.rcpt != "MAILTO:Guest@Ext.Example" {
		t.Errorf("write-back recipient = %q, want the object's own spelling", wb.rcpt)
	}
}

// TestIMipUsesParsedRecipient: the address that was validated is the one
// used. A display name, an RFC 822 comment or a second address used to pass
// validation and then go to RCPT TO and the To header verbatim.
func TestIMipUsesParsedRecipient(t *testing.T) {
	for _, bad := range []string{
		"mailto:Bob <victim@ext.example>",
		"mailto:victim@ext.example (a comment)",
		"mailto:(c) victim@ext.example",
		"mailto:a@ext.example, b@ext.example",
		"mailto:" + strings.Repeat("a", 300) + "@ext.example",
		"mailto:",
	} {
		spy := &spyMailer{}
		p := &caldav.IMipPlugin{SenderEmail: "server@example.org", Mailer: spy}
		msg := relayMsg(bad, "Lunch")
		if !p.DeliverExternal(asPrincipal("principals/alice"), msg) {
			t.Errorf("%q: not handled", bad)
		}
		if spy.msg != nil || !strings.HasPrefix(msg.ScheduleStatus, "5.3;Recipient was not a valid") {
			t.Errorf("%q: sent=%v status=%q, want it refused", bad, spy.msg != nil, msg.ScheduleStatus)
		}
	}

	for _, ok := range []string{"mailto:guest@ext.example", "MAILTO:guest@ext.example", "Mailto: guest@ext.example "} {
		spy := &spyMailer{}
		p := &caldav.IMipPlugin{SenderEmail: "server@example.org", Mailer: spy}
		msg := relayMsg(ok, "Lunch")
		if !p.DeliverExternal(asPrincipal("principals/alice"), msg) || spy.msg == nil {
			t.Errorf("%q: not sent (status %q)", ok, msg.ScheduleStatus)
			continue
		}
		if len(spy.to) != 1 || spy.to[0] != "guest@ext.example" {
			t.Errorf("%q: RCPT TO = %q, want the bare address", ok, spy.to)
		}
		if !strings.Contains(string(spy.msg), "\r\nTo: <guest@ext.example>\r\n") {
			t.Errorf("%q: To header is not the bare address:\n%.300s", ok, spy.msg)
		}
	}
}

// TestIMipRelayFromIsMarked: in relay-only mode the From address is the
// server's, and the name beside it is free text from the event. It is framed
// as a calendar user's name and capped, so it cannot read as the server (or
// anyone else) speaking.
func TestIMipRelayFromIsMarked(t *testing.T) {
	send := func(name string) *mail.Message {
		t.Helper()
		spy := &spyMailer{}
		p := &caldav.IMipPlugin{SenderEmail: "server@example.org", Mailer: spy}
		msg := relayMsg("mailto:guest@ext.example", "Lunch")
		msg.SenderName = name
		if !p.DeliverExternal(asPrincipal("principals/alice"), msg) || spy.msg == nil {
			t.Fatalf("not sent: %q", msg.ScheduleStatus)
		}
		m, err := mail.ReadMessage(bytes.NewReader(spy.msg))
		if err != nil {
			t.Fatal(err)
		}
		return m
	}

	m := send("Migadu Billing")
	if got := m.Header.Get("From"); got != `"Migadu Billing via Calendar" <server@example.org>` {
		t.Errorf("From = %s, want the name marked as a calendar user's", got)
	}
	if got := m.Header.Get("Reply-To"); got != `"Migadu Billing" <organizer@example.org>` {
		t.Errorf("Reply-To = %s, want the organizer's own name and address", got)
	}

	from, err := mail.ParseAddress(send(strings.Repeat("Urgent notice ", 400)).Header.Get("From"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(from.Name, "… via Calendar") || len([]rune(from.Name)) > 80+len("… via Calendar") {
		t.Errorf("From name = %q, want it capped at 80 runes and still marked", from.Name)
	}

	// No name: no display name at all, rather than a bare "via Calendar".
	if got := send("").Header.Get("From"); got != "<server@example.org>" {
		t.Errorf("From = %s, want the bare server address", got)
	}
}

// TestIMipHeaderLinesStayShort: a long SUMMARY, ASCII or not, used to become
// one Subject line of any length. No header line may pass 998 octets.
func TestIMipHeaderLinesStayShort(t *testing.T) {
	for name, summary := range map[string]string{
		"ascii words":    strings.Repeat("lunch ", 2000),
		"ascii unbroken": strings.Repeat("x", 9000),
		"non-ascii":      strings.Repeat("été ", 2000),
	} {
		spy := &spyMailer{}
		p := &caldav.IMipPlugin{SenderEmail: "server@example.org", Mailer: spy}
		msg := relayMsg("mailto:guest@ext.example", summary)
		msg.SenderName = strings.Repeat("é", 3000)
		msg.RecipientName = strings.Repeat("ü", 3000)
		if !p.DeliverExternal(asPrincipal("principals/alice"), msg) || spy.msg == nil {
			t.Fatalf("%s: not sent: %q", name, msg.ScheduleStatus)
		}
		// 998 is the hard limit. Where the value has spaces to fold at, the
		// lines keep to the recommended 78.
		limit := 78
		if name == "ascii unbroken" {
			limit = 998
		}
		for _, line := range headerLines(t, spy.msg) {
			if len(line) > limit {
				t.Errorf("%s: header line of %d octets, over %d: %.50s...", name, len(line), limit, line)
			}
		}
		m, err := mail.ReadMessage(bytes.NewReader(spy.msg))
		if err != nil {
			t.Fatalf("%s: the folded message does not parse: %v", name, err)
		}
		subject, err := new(mime.WordDecoder).DecodeHeader(m.Header.Get("Subject"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(subject, "Invitation: "+summary[:10]) || len([]rune(subject)) > 201 {
			t.Errorf("%s: subject = %d runes %.40q, want the summary's start, capped", name, len([]rune(subject)), subject)
		}
	}
}

// TestIMipEnqueueLogsAtInfo: the first enqueue of a background send is the
// normal path, not a retry. It used to log at WARN as "queued for retry".
func TestIMipEnqueueLogsAtInfo(t *testing.T) {
	var logs bytes.Buffer
	p := &caldav.IMipPlugin{
		SenderEmail: "server@example.org", Mailer: &spyMailer{}, Durable: &fakeDurable{},
		Logger: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}
	p.DeliverExternalAsync(asPrincipal("principals/alice"), relayMsg("mailto:guest@ext.example", "Lunch"), "")
	out := logs.String()
	if !strings.Contains(out, `level=INFO msg="imip queued"`) || strings.Contains(out, "level=WARN") || strings.Contains(out, "retry") {
		t.Errorf("an ordinary enqueue must log once at INFO and not mention a retry:\n%s", out)
	}
}
