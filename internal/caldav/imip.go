package caldav

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/migadu/calendsd/internal/caldav/ical"
	"github.com/migadu/calendsd/internal/dav"
	"github.com/migadu/calendsd/internal/jobs"
	"github.com/migadu/calendsd/internal/metrics"
	"github.com/migadu/calendsd/internal/quota"
)

// Mailer sends an email. Implementations wrap SMTP or a test spy.
type Mailer interface {
	Send(from string, to []string, msg []byte) error
}

// SMTPMailer sends mail through an SMTP relay: opportunistic STARTTLS when
// the server advertises it (like net/smtp.SendMail, verifying against the
// system roots), optional Auth. The whole exchange shares one deadline so a
// hung relay cannot stall the triggering CalDAV request — the send is
// synchronous inside the PUT/DELETE.
type SMTPMailer struct {
	Addr string    // host:port
	Auth smtp.Auth // optional
	// Timeout bounds dial + the whole SMTP exchange. Zero means the same
	// default as SubmissionMailer.
	Timeout time.Duration
}

func (m *SMTPMailer) Send(from string, to []string, msg []byte) error {
	host, _, err := net.SplitHostPort(m.Addr)
	if err != nil {
		return fmt.Errorf("relay: bad address %q: %w", m.Addr, err)
	}
	timeout := m.Timeout
	if timeout <= 0 {
		timeout = defaultSubmissionTimeout
	}
	deadline := time.Now().Add(timeout)
	conn, err := (&net.Dialer{Deadline: deadline}).Dial("tcp", m.Addr)
	if err != nil {
		return fmt.Errorf("relay dial: %w", err)
	}
	conn.SetDeadline(deadline)
	client, err := smtp.NewClient(conn, host)
	if err != nil {
		conn.Close()
		return fmt.Errorf("relay client: %w", err)
	}
	defer client.Close()
	if ok, _ := client.Extension("STARTTLS"); ok {
		if err := client.StartTLS(&tls.Config{ServerName: host}); err != nil {
			return fmt.Errorf("relay STARTTLS: %w", err)
		}
	}
	if m.Auth != nil {
		// smtp.PlainAuth's own guard still applies here: it refuses to send
		// credentials on a non-TLS connection to a non-localhost server.
		if err := client.Auth(m.Auth); err != nil {
			return fmt.Errorf("relay auth: %w", err)
		}
	}
	return transact(client, from, to, msg)
}

// IMipPlugin delivers scheduling messages to external (mailto:) recipients
// by email. It runs as an ExternalDeliverer consulted by the SchedulePlugin
// when local delivery doesn't apply.
type IMipPlugin struct {
	// MaxPendingJobs caps one principal's sends waiting in the durable queue
	// ([scheduling.imip.queue] max_pending_per_user); zero means
	// defaultMaxPendingIMipJobs.
	MaxPendingJobs int
	// SenderEmail is the server's own address. It is always the SMTP envelope
	// sender (MAIL FROM), so bounces return to the server and SPF aligns on the
	// server's domain. Unless SendAsOrganizer is set it is also the From header.
	SenderEmail string
	// MaxMessageBytes is the largest message mailed; see messageLimit. Zero
	// means the default.
	MaxMessageBytes int
	// SendAsOrganizer puts the scheduling sender's own address in the From
	// header — the organizer for invitations (REQUEST/CANCEL), the replying
	// attendee for replies (REPLY); always a local principal — while SenderEmail
	// stays the SMTP envelope sender (a split sender). Only safe when the relay
	// can DKIM-sign for those local domain(s), or receivers will fail DMARC; off
	// by default. A malformed sender address falls back to SenderEmail. When
	// off, From is SenderEmail and the sender's address goes in Reply-To.
	SendAsOrganizer bool
	// Mailer performs the actual send on the shared-relay path (server-
	// originated mail and resource replies, and every send when Submission is
	// nil).
	Mailer Mailer
	// Submission, when non-nil, enables send-as-logged-in-user: an invitation
	// or reply whose sender is the logged-in user is submitted to the mail
	// server authenticated as that user (the Core rule), so it is DKIM/
	// allowed_from-checked and metered against their sending limits. Nil keeps
	// the legacy shared-relay behavior for every message.
	Submission UserMailer
	// SenderAddresses returns the calendar-user addresses a principal may send
	// as, used to authorize that the logged-in user owns msg.Sender. Wired from
	// SchedulePlugin via UseScheduler; nil disables the per-user path.
	SenderAddresses func(ctx context.Context, principalURI string) []string
	// IsResourceSender reports whether a calendar-user address belongs to an
	// auto-schedule (resource/location) principal, whose replies have no
	// interactive login and are relayed through the server rather than sent as a
	// user. Wired via UseScheduler.
	IsResourceSender func(ctx context.Context, address string) bool
	// Metrics counts deliveries by outcome — the schedule-status branches
	// mapped directly, so only smtp_error reads as an incident — and times
	// the SMTP send. A nil Set records nothing.
	Metrics *metrics.Set
	// Logger records delivery outcomes: sends at Info, anything that means the
	// mail did NOT go out at Warn (the SCHEDULE-STATUS the client sees carries
	// the same diagnosis, but only the log survives in the journal). Nil uses
	// slog.Default(). Never receives credentials.
	Logger *slog.Logger
	// Durable, when non-nil, is the restart-surviving job queue (internal/jobs)
	// every background send goes on (docs/design/JOB-QUEUE-PLAN.md): relay-identity sends
	// credential-free; per-user sends with the submission password encrypted at
	// rest (D12), so the send is off the request path, metered, and survives a
	// restart. Nil (an in-memory server with no DB) makes external sends
	// synchronous. Enqueue happens on the request path; the send runs in a worker.
	Durable DurableQueue
	// WriteBack patches a stored object's SCHEDULE-STATUS once a background send
	// settles (or a synchronous deferred send resolves inline). Wired from
	// SchedulePlugin.patchScheduleStatus via UseScheduler; nil no-ops.
	WriteBack func(ctx context.Context, path, method, recipient, status string)
	// Now stamps the Date header; nil uses time.Now (tests pin it).
	Now func() time.Time

	server *dav.Server
}

// DurableQueue is the narrow view of internal/jobs.Queue the plugin needs: it
// enqueues sends and reports whether it can encrypt a credential (so the per-
// user durable path is only taken when a key is configured — D12). The plugin
// stays ignorant of the backing store (D2).
type DurableQueue interface {
	Enqueue(ctx context.Context, worker string, args any, opts ...jobs.Opt) error
	// EncryptsCredentials reports whether a keyring is configured; when false the
	// per-user durable retry can't run (no key) and the caller falls back to the
	// synchronous send / D5b rather than persisting a plaintext or bypassing metering.
	EncryptsCredentials() bool
}

// imipWorker is the durable job's worker name (Oban-mappable — see the plan).
const imipWorker = "imip_send"

// imipJob is one durable send's args (JSONB). NO secret lives here (D8): the
// per-user submission password travels only through jobs.WithCredential into the
// encrypted columns. uid/recipient/method are the coalesce key; sequence/dtstamp
// order supersedes; object_path is empty when there is no status to write back.
type imipJob struct {
	EnvelopeFrom string `json:"envelope_from"`      // MAIL FROM: user address (per-user) or SenderEmail (relay)
	Username     string `json:"username,omitempty"` // SendAs login for per-user; empty for relay
	Recipient    string `json:"recipient"`          // bare address (SendAs/Mailer recipient + coalesce key)
	// Attendee is the recipient's calendar-user address exactly as the object
	// spells it (scheme case, spaces), which the status write-back matches on;
	// Recipient is the parsed address and may differ from it. Empty on rows
	// enqueued before the field existed, which carried "mailto:"+Recipient.
	Attendee   string `json:"attendee,omitempty"`
	Method     string `json:"method"`
	UID        string `json:"uid"`
	Sequence   string `json:"sequence"`
	DTStamp    string `json:"dtstamp"`
	Outcome    string `json:"outcome"`               // success metric label (sent / sent_as_user / resource_relay)
	ObjectPath string `json:"object_path,omitempty"` // stored object to write SCHEDULE-STATUS back onto; "" = none
	MessageB64 string `json:"message_b64"`           // fully-framed RFC822, base64 (D4)
	// Principal is the owner of the calendar the scheduling object is in (see
	// jobPrincipal). It is part of the queue's coalesce identity, so one
	// user's job never replaces or swallows another's for the same UID and
	// recipient (the relay's envelope_from is the same for everyone), and it
	// is what the pending-job cap counts. Empty on rows enqueued before the
	// field existed.
	Principal string `json:"principal,omitempty"`
	// Identity says which sender the job was enqueued for: identityUser (SendAs
	// with the stored credential, metered) or identityRelay (the server's own
	// mailer). The handler trusts this, not the presence of a credential: the
	// credential purge NULLs the secret on an overdue job, and a per-user send
	// must then be discarded, never silently rerouted through the unmetered
	// relay (audit 3.5, D4). Empty on rows enqueued before the field existed;
	// those are classified by Username, which only a per-user job carries.
	Identity string `json:"identity,omitempty"`
}

const (
	identityUser  = "user"
	identityRelay = "relay"
)

// identity resolves the job's sender identity, including legacy rows.
func (a imipJob) identity() string {
	switch {
	case a.Identity != "":
		return a.Identity
	case a.Username != "":
		return identityUser
	default:
		return identityRelay
	}
}

// Terminal SCHEDULE-STATUS values (RFC 6638 §3.2.9). statusQueued is the
// pending state a message carries while it waits in the retry queue; the
// PUT/DELETE write-back replaces it with statusSent or statusFailed once the
// background send settles.
const (
	statusQueued = "1.0;Scheduling message is queued for delivery"
	statusSent   = "1.1;Scheduling message is sent via iMip"
	statusFailed = "5.1;Could not deliver invite by email"
	// statusCredentialPurged: a per-user send sat in the queue past the
	// credential TTL (an outage or a stalled worker pool) and the secret was
	// purged before delivery. Terminal, so the user sees it on the object and
	// can re-save to retrigger; the alternative, relaying unmetered, defeats
	// the per-user path's attribution (audit 3.5, D4).
	statusCredentialPurged = "5.1;Credential expired before delivery; save the event again to resend"
	statusAuthFailed       = "5.3;Submission authentication failed"
	statusRateLimited      = "5.3;Temporarily rejected by the submission server (sending limit or transient policy); message not sent"
	statusTooLarge         = "5.3;Event is too large to send by email"
	statusTooLargeLocal    = "5.3;Event is too large to be delivered to its attendees"
	statusQueueFull        = "5.3;Too many invitations are waiting to be sent; try again later"
	statusBadRecipient     = "5.3;Recipient was not a valid email address"
)

const (
	// maxSchedulingMessageBytes caps the iCalendar body of one scheduling
	// message, mailed or delivered locally. Every external attendee gets a
	// queue row holding the whole framed message, so a single PUT with the
	// largest allowed object and the largest allowed attendee list wrote
	// several hundred times its own size into the jobs table; every local
	// attendee gets a copy in their calendar and one in their inbox, which
	// their quota does not refuse. No invitation a person reads comes near
	// 1 MiB; over it the recipients get statusTooLarge (statusTooLargeLocal
	// for a local one) and nothing is queued, sent or delivered. It is the
	// default size limit of a calendar object on purpose: an event a
	// client can store today can always be sent, and only one stored
	// before the limit existed cannot.
	maxSchedulingMessageBytes = quota.DefaultMaxObjectBytes
	// defaultMaxPendingIMipJobs caps one principal's sends waiting in the queue, for
	// the same reason across requests: the size cap bounds a row, this bounds
	// the rows. A thousand is four full attendee lists in flight at once; over
	// it new sends get statusQueueFull until the queue drains.
	defaultMaxPendingIMipJobs = 1000
	// maxSubjectRunes and maxDisplayNameRunes cap the event summary and the
	// sender's name in the headers. Both are free text from calendar data;
	// uncapped they made header lines of any length.
	maxSubjectRunes     = 200
	maxDisplayNameRunes = 80
	// maxAddressBytes is the longest recipient accepted (RFC 5321 allows a
	// 256-octet path). An address cannot be folded, so a longer one would
	// make a To line over the 998-octet limit on its own.
	maxAddressBytes = 254
)

// classifySendError maps a terminal submission failure to the SCHEDULE-STATUS
// and metric label it should carry: an auth rejection, a 4xx (over-limit or
// other transient policy), or any other error. Shared by the synchronous path
// (mapSubmitError) and the queued path's write-back, so a send that fails
// inline and one that fails after retries resolve to the same status.
func classifySendError(err error) (status, outcome string) {
	var tperr *textproto.Error
	if errors.As(err, &tperr) {
		switch {
		case tperr.Code == 530 || tperr.Code == 534 || tperr.Code == 535:
			return statusAuthFailed, "auth_error"
		case tperr.Code >= 400 && tperr.Code < 500:
			return statusRateLimited, "rate_limited"
		}
	}
	return statusFailed, "smtp_error"
}

// retryableSend reports whether a send that failed with err is worth retrying;
// attempts counts the failures so far, including the one that produced err. A
// 4xx SMTP rejection (greylisting, sending limits, transient policy) and any
// network-level error (dial, timeout, reset) are transient. A 5xx SMTP code is
// a permanent rejection — an auth failure in particular never gets better by
// repeating the same credential. An error we can't classify (a refused plaintext
// connection, a malformed address, a broken config) gets one retry in case it
// was a blip, not the whole schedule.
func retryableSend(err error, attempts int) bool {
	var tperr *textproto.Error
	if errors.As(err, &tperr) {
		return tperr.Code >= 400 && tperr.Code < 500
	}
	var nerr net.Error
	if errors.As(err, &nerr) {
		return true
	}
	return attempts <= 1
}

func (p *IMipPlugin) logger() *slog.Logger {
	if p.Logger != nil {
		return p.Logger
	}
	return slog.Default()
}

// QueuesExternalSends reports whether async delivery will actually offload the
// send to the durable background queue. When false, a caller must not defer a
// send (the status would never leave pending): it delivers synchronously.
func (p *IMipPlugin) QueuesExternalSends() bool { return p.Durable != nil }

// writeStatus patches the terminal SCHEDULE-STATUS back onto the stored object,
// the one write-back both the durable worker and the synchronous fallback use. objectPath is empty for
// sends whose status isn't stored (a DELETE's cancels, a resource REPLY), where
// it no-ops. recipient is the mailto: form patchScheduleStatus matches against.
func (p *IMipPlugin) writeStatus(ctx context.Context, objectPath string, msg *ical.Message, status string) {
	if objectPath == "" || p.WriteBack == nil {
		return
	}
	p.WriteBack(ctx, objectPath, msg.Method, msg.Recipient, status)
}

// logDelivery mirrors a delivery outcome (the same string the metric counts)
// into the journal — the SCHEDULE-STATUS diagnosis is only visible to the
// CalDAV client, so without this a failed send leaves no server-side trace
// beyond a counter. Sends log at Info, the routine insignificant-change skip
// at Debug, and every outcome where no mail went out at Warn. err is the
// SMTP-layer error when there is one; credentials are never logged.
func (p *IMipPlugin) logDelivery(outcome string, msg *ical.Message, err error) {
	attrs := []any{
		"outcome", outcome, "method", msg.Method,
		"sender", msg.Sender, "recipient", msg.Recipient,
	}
	if msg.ScheduleStatus != "" {
		attrs = append(attrs, "status", msg.ScheduleStatus)
	}
	if err != nil {
		attrs = append(attrs, "err", err)
	}
	switch outcome {
	case "sent", "sent_as_user", "resource_relay":
		p.logger().Info("imip delivered", attrs...)
	case "queued":
		// The ordinary first enqueue of every background send, not a problem:
		// a real retry is logged at Warn by the worker when it reschedules.
		p.logger().Info("imip queued", attrs...)
	case "skipped":
		p.logger().Debug("imip skipped", attrs...)
	default:
		p.logger().Warn("imip not delivered", attrs...)
	}
}

func (p *IMipPlugin) PluginName() string { return "imip" }

func (p *IMipPlugin) Init(s *dav.Server) { p.server = s }

// UseScheduler wires the address/resource resolvers from the SchedulePlugin, so
// the per-user submission path can authorize senders (does the logged-in user
// own msg.Sender?) and detect resource-originated replies. Called from server
// wiring after both plugins are constructed.
func (p *IMipPlugin) UseScheduler(s *SchedulePlugin) {
	p.SenderAddresses = s.addressesForPrincipal
	p.IsResourceSender = func(ctx context.Context, address string) bool {
		uri := principalForAddress(ctx, s.server, address)
		return uri != "" && s.AutoSchedule != nil && s.AutoSchedule(uri)
	}
	// Both the durable worker and the synchronous fallback write terminal
	// statuses back through here, so they share one read-modify-write path
	// (serialized per object by the scheduler's in-process write-back lock — see
	// patchScheduleStatus for the single-instance caveat).
	p.WriteBack = s.patchScheduleStatus
}

// DeliverExternal implements ExternalDeliverer: it emails significant messages
// to mailto: recipients, sending synchronously and setting the schedule status.
// r carries the authenticated principal and the submission credential; when
// Submission is configured, the message is sent as the logged-in user (see
// deliverAsUser).
func (p *IMipPlugin) DeliverExternal(r *http.Request, msg *ical.Message) bool {
	return p.deliverExternal(r, msg, false, "")
}

// DeliverExternalAsync implements AsyncExternalDeliverer: same delivery, but the
// send is handed to a background queue so the triggering request (a DELETE
// fanning out CANCELs, or a PUT inviting many attendees) does not block on SMTP.
// objectPath is the stored object whose SCHEDULE-STATUS the terminal outcome is
// written back onto ("" when nothing is stored — a DELETE's cancels, a resource
// REPLY). The send settles in the background (RAM or durable tier) and patches
// the status then; a message that instead reached a terminal status *inline*
// (auth failure, invalid recipient, a queue-full fallback send) is written back
// here, so a deferred send is never left stuck pending.
func (p *IMipPlugin) DeliverExternalAsync(r *http.Request, msg *ical.Message, objectPath string) bool {
	handled := p.deliverExternal(r, msg, true, objectPath)
	if msg.ScheduleStatus != statusQueued {
		status := msg.ScheduleStatus
		if status == "" {
			status = statusFailed
		}
		p.writeStatus(r.Context(), objectPath, msg, status)
	}
	return handled
}

func (p *IMipPlugin) deliverExternal(r *http.Request, msg *ical.Message, background bool, objectPath string) bool {
	if !msg.SignificantChange {
		if msg.ScheduleStatus == "" {
			msg.ScheduleStatus = "1.0;We got the message, but it's not significant enough to warrant an email"
		}
		p.Metrics.IMipDelivery("skipped")
		p.logDelivery("skipped", msg, nil)
		return false
	}
	sender, senderOK := trimMailto(msg.Sender)
	rawRecipient, recipientOK := trimMailto(msg.Recipient)
	if !senderOK || !recipientOK {
		// Undeliverable by email (urn:uuid: or other non-mailto calendar-user
		// address). Still counted: an invitation that silently isn't sent is
		// exactly what this metric exists to surface.
		p.Metrics.IMipDelivery("unsupported")
		p.logDelivery("unsupported", msg, nil)
		return false
	}
	// Reject a recipient that is not exactly one bare address, so malformed
	// attendee data can't reach the SMTP layer. The parsed address is what is
	// used from here on (RCPT TO, the To header, the queue's coalesce key);
	// validating one string and sending another let "Bob <victim@ext.example>"
	// or an address with an RFC 822 comment through verbatim.
	recipient, ok := bareAddress(rawRecipient)
	if !ok {
		msg.ScheduleStatus = statusBadRecipient
		p.Metrics.IMipDelivery("invalid_recipient")
		p.logDelivery("invalid_recipient", msg, nil)
		return true
	}

	subject := "iTIP message"
	if summary := eventSummaryText(msg); summary != "" {
		switch strings.ToUpper(msg.Method) {
		case "REPLY":
			subject = "Re: " + summary
		case "REQUEST":
			subject = "Invitation: " + summary
		case "CANCEL":
			subject = "Cancelled: " + summary
		}
	}

	// Every value woven into the message below is derived from attacker-
	// controlled calendar data (SUMMARY, ORGANIZER/ATTENDEE CN and address,
	// METHOD). framedEmail strips CR/LF so a crafted event cannot inject extra
	// headers (Bcc, a forged body) into the outgoing message.
	body := ical.EncodeLenient(msg.Calendar)
	if len(body) > p.messageLimit() {
		msg.ScheduleStatus = statusTooLarge
		p.Metrics.IMipDelivery("too_large")
		p.logDelivery("too_large", msg, nil)
		return true
	}

	// With Submission configured, apply the Core rule: the logged-in user is
	// always the sender. Otherwise fall back to the legacy shared relay for
	// every message (non-mizu deployments).
	if p.Submission != nil {
		return p.deliverAsUser(r, msg, sender, recipient, subject, body, background, objectPath)
	}
	return p.deliverViaRelay(msg, sender, recipient, subject, body, "sent", background, objectPath, jobPrincipal(r, objectPath))
}

// trimMailto strips the mailto: scheme, matched case-insensitively as local
// address resolution does, and reports whether it was there.
func trimMailto(address string) (string, bool) {
	const scheme = "mailto:"
	if len(address) < len(scheme) || !strings.EqualFold(address[:len(scheme)], scheme) {
		return "", false
	}
	return address[len(scheme):], true
}

// bareAddress accepts exactly one addr-spec, surrounding spaces aside: no
// display name, no comment, no list. It returns the address as net/mail
// parsed it.
func bareAddress(s string) (string, bool) {
	s = strings.TrimSpace(s)
	if s == "" || len(s) > maxAddressBytes {
		return "", false
	}
	addr, err := mail.ParseAddress(s)
	if err != nil || addr.Name != "" || addr.Address != s {
		return "", false
	}
	return addr.Address, true
}

// deliverAsUser routes one message under the Core rule (send-as-logged-in-user):
//   - msg.Sender is one of the logged-in user's addresses → submit as them;
//   - msg is a resource's automatic REPLY (msg.AutoReply) → relay through
//     the server;
//   - otherwise (a delegated human organizer) → refuse, so we never send as
//     someone who is not the logged-in user.
func (p *IMipPlugin) deliverAsUser(r *http.Request, msg *ical.Message, sender, recipient, subject string, body []byte, background bool, objectPath string) bool {
	switch {
	case p.senderOwnedByPrincipal(r.Context(), msg.Sender, dav.Principal(r.Context())):
		// fall through to the per-user submission below.
	case msg.AutoReply && strings.EqualFold(msg.Method, "REPLY") && p.IsResourceSender != nil && p.IsResourceSender(r.Context(), msg.Sender):
		// A resource (room) answering a remote organizer: no interactive login,
		// so relay through the shared server sender. The one sanctioned relay,
		// and only for the REPLY auto-scheduling generated. A resource does not
		// organize, so a REQUEST or CANCEL in its name comes from whoever can
		// write to its calendar; so does a REPLY that follows from such a write
		// (a delegate putting an event with an outside ORGANIZER and the room
		// as ACCEPTED attendee), and either would reach outside addresses
		// through the unmetered relay, as often as they liked (review-2026-12
		// S1). Those fall to the default case below.
		return p.deliverViaRelay(msg, sender, recipient, subject, body, "resource_relay", background, objectPath, jobPrincipal(r, objectPath))
	default:
		// The sender is not the logged-in user and not a resource — a delegated
		// human organizer. We hold only the logged-in user's credential and must
		// not send as another person, nor relay (that would bypass their limits).
		msg.ScheduleStatus = "5.3;Not authorized to send scheduling mail as this sender"
		p.Metrics.IMipDelivery("not_authorized_sender")
		p.logDelivery("not_authorized_sender", msg, nil)
		return true
	}

	// The AUTH identity is the login the user presented over CalDAV Basic (the
	// public username); the secret is the password stashed request-scoped by the
	// auth plugin. A login carrying no reusable plaintext (Digest) has no
	// credential, so we fail closed rather than fall back to the relay.
	username, _, hasBasic := r.BasicAuth()
	password := dav.SubmissionSecret(r.Context())
	if !hasBasic || password == "" {
		msg.ScheduleStatus = "5.3;No submission credential for the logged-in user"
		p.Metrics.IMipDelivery("no_credential")
		p.logDelivery("no_credential", msg, nil)
		return true
	}

	// From is the user's own identity (== the envelope sender), so From and the
	// in-body ORGANIZER stay one identity and no Reply-To split is needed.
	email := p.framedEmail([]string{"From: " + formatAddress(msg.SenderName, sender)},
		msg, recipient, subject, body)

	// Off the request path: enqueue the send durably with the password encrypted
	// at rest (D12), so it is metered, survives a restart, and doesn't block the
	// PUT/DELETE on SMTP. Needs a credential key (EncryptsCredentials). Without a
	// durable queue or a key, fall through to a synchronous attempt — the send
	// still goes out, it just blocks the request (the pre-queue behavior).
	if background && p.Durable != nil && p.Durable.EncryptsCredentials() {
		if p.enqueueDurable(msg, jobPrincipal(r, objectPath), sender, username, recipient, "sent_as_user", objectPath, email, []byte(password)) {
			return true
		}
	}
	start := time.Now()
	err := p.Submission.SendAs(username, password, sender, []string{recipient}, email)
	p.Metrics.ObserveIMipSend(time.Since(start).Seconds())
	if err != nil {
		return p.mapSubmitError(msg, err)
	}
	msg.ScheduleStatus = statusSent
	p.Metrics.IMipDelivery("sent_as_user")
	p.logDelivery("sent_as_user", msg, nil)
	return true
}

// deliverViaRelay sends through the shared server relay (Mailer): the legacy
// path when Submission is nil, and the resource-reply path. successOutcome is
// the metric recorded on success ("sent" or "resource_relay"). principal is
// the authenticated principal the send is queued for.
func (p *IMipPlugin) deliverViaRelay(msg *ical.Message, sender, recipient, subject string, body []byte, successOutcome string, background bool, objectPath, principal string) bool {
	// The envelope sender (MAIL FROM) is always the server's own address. In
	// SendAsOrganizer mode the visible From is the scheduling sender instead — a
	// split sender — so Reply-To would only duplicate it. Fall back to the
	// default framing when that address is malformed (a mis-provisioned
	// principal): an invalid From is rejected by strict relays, and the server
	// address keeps the invite deliverable.
	sendAsOrganizer := p.SendAsOrganizer
	if sendAsOrganizer {
		if _, err := mail.ParseAddress(sender); err != nil {
			sendAsOrganizer = false
		}
	}
	var leading []string
	if sendAsOrganizer {
		leading = []string{"From: " + formatAddress(msg.SenderName, sender)}
	} else {
		// The address is the server's, so the name beside it must not read as
		// the server speaking: the CN is free text from the event, and a bare
		// "Migadu Billing" <server address> is a ready-made phish. "via
		// Calendar" marks it as a calendar user's name, as the share notice
		// does.
		leading = []string{
			"Reply-To: " + formatAddress(msg.SenderName, sender),
			"From: " + renderAddress(viaCalendar(msg.SenderName), p.SenderEmail),
		}
	}
	email := p.framedEmail(leading, msg, recipient, subject, body)

	if p.Mailer == nil {
		msg.ScheduleStatus = "5.2;No mailer configured"
		p.Metrics.IMipDelivery("no_mailer")
		p.logDelivery("no_mailer", msg, nil)
		return true
	}
	// Relay identity carries no credential, so the whole lifecycle lives on the
	// durable queue — restart-surviving for free. Without a durable queue (an
	// in-memory server), send synchronously.
	if background {
		if p.enqueueDurable(msg, principal, p.SenderEmail, "", recipient, successOutcome, objectPath, email, nil) {
			return true
		}
	}
	start := time.Now()
	err := p.Mailer.Send(p.SenderEmail, []string{recipient}, email)
	// Observed on failure too — a hanging SMTP server is the interesting case.
	p.Metrics.ObserveIMipSend(time.Since(start).Seconds())
	if err != nil {
		msg.ScheduleStatus = statusFailed
		p.Metrics.IMipDelivery("smtp_error")
		p.logDelivery("smtp_error", msg, err)
		return true
	}
	msg.ScheduleStatus = statusSent
	p.Metrics.IMipDelivery(successOutcome)
	p.logDelivery(successOutcome, msg, nil)
	return true
}

// enqueueDurable persists a send on the durable queue and marks the message
// pending (1.0), off the request path. cred is nil for a relay job or the
// plaintext submission password for a per-user job (the queue encrypts it — D12;
// it never enters args). envelopeFrom is the MAIL FROM the worker will use;
// username is the SendAs login (empty for relay); principal is the authenticated
// principal, which the queue's coalesce identity and the pending cap key on.
// Returns false when there is no durable queue or the enqueue failed, so the
// caller can fall back to a synchronous send. Returns true with a terminal
// statusQueueFull, and nothing queued, when the principal is over
// MaxPendingJobs: falling back to a synchronous send there would turn the
// cap into a way to hold the request open instead. Runs on the request
// goroutine, so it owns msg.
func (p *IMipPlugin) enqueueDurable(msg *ical.Message, principal, envelopeFrom, username, recipient, outcome, objectPath string, email, cred []byte) bool {
	if p.Durable == nil {
		return false
	}
	identity := identityRelay
	if cred != nil {
		identity = identityUser
	}
	args := imipJob{
		Identity:     identity,
		Principal:    principal,
		EnvelopeFrom: envelopeFrom,
		Username:     username,
		Recipient:    recipient,
		Attendee:     msg.Recipient,
		Method:       msg.Method,
		UID:          msg.UID,
		Sequence:     eventSequence(msg),
		DTStamp:      eventDTStamp(msg),
		Outcome:      outcome,
		ObjectPath:   objectPath,
		MessageB64:   base64.StdEncoding.EncodeToString(email),
	}
	// A fresh, short context so the enqueue (a quick local INSERT) is bounded
	// independent of the request's own deadline.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var opts []jobs.Opt
	if cred != nil {
		opts = append(opts, jobs.WithCredential(cred))
	}
	if principal != "" {
		limit := p.MaxPendingJobs
		if limit <= 0 {
			limit = defaultMaxPendingIMipJobs
		}
		opts = append(opts, jobs.WithPendingLimit(principal, limit))
	}
	err := p.Durable.Enqueue(ctx, imipWorker, args, opts...)
	if errors.Is(err, jobs.ErrPendingLimit) {
		msg.ScheduleStatus = statusQueueFull
		p.Metrics.IMipDelivery("queue_full")
		p.logDelivery("queue_full", msg, nil)
		return true
	}
	if err != nil {
		p.logger().Warn("imip: durable enqueue failed; leaving send unqueued",
			"err", err, "method", msg.Method, "recipient", msg.Recipient)
		return false
	}
	msg.ScheduleStatus = statusQueued
	p.Metrics.IMipDelivery("queued")
	p.logDelivery("queued", msg, nil)
	return true
}

// DurableHandler is the internal/jobs handler for the "imip_send" worker: it
// re-sends the pre-framed RFC822 body (D4) and settles the SCHEDULE-STATUS.
// A per-user job (Credential present) submits as the user (metered); a relay
// job goes through the shared server sender. Result handling (D13): a success
// completes and writes statusSent; a transient failure reschedules until the
// attempts run out; a permanent failure (or exhaustion) writes the classified
// terminal status and discards. Registered by the server wiring.
func (p *IMipPlugin) DurableHandler(ctx context.Context, j jobs.Job) error {
	var a imipJob
	if err := json.Unmarshal(j.Args, &a); err != nil {
		return jobs.Discard(fmt.Errorf("imip: unparseable job args: %w", err))
	}
	body, err := base64.StdEncoding.DecodeString(a.MessageB64)
	if err != nil {
		return jobs.Discard(fmt.Errorf("imip: bad message_b64: %w", err))
	}

	recipient := "mailto:" + a.Recipient
	attrs := []any{"outcome", a.Outcome, "method", a.Method, "recipient", recipient, "attempt", j.Attempt}

	// The job's declared identity decides the path. A per-user job whose
	// credential is gone (purged after sitting past the TTL) is discarded with
	// a terminal status rather than relayed unmetered; a relay job carrying a
	// secret is equally wrong and also discarded (audit 3.5, D4).
	identity := a.identity()
	switch {
	case identity == identityUser && j.Credential == nil:
		p.Metrics.IMipDelivery("credential_purged")
		p.logger().Warn("imip durable discarded: per-user credential purged before delivery", attrs...)
		p.writeBackStatus(ctx, a, statusCredentialPurged)
		return jobs.Discard(errors.New("imip: per-user job's credential was purged before delivery"))
	case identity == identityRelay && j.Credential != nil:
		p.Metrics.IMipDelivery("identity_mismatch")
		p.logger().Warn("imip durable discarded: relay job carries a credential", attrs...)
		p.writeBackStatus(ctx, a, statusFailed)
		return jobs.Discard(errors.New("imip: relay job must not carry a credential"))
	}

	start := time.Now()
	var sendErr error
	if identity == identityUser {
		if p.Submission == nil {
			return jobs.Discard(errors.New("imip: per-user job but no submission mailer"))
		}
		sendErr = p.Submission.SendAs(a.Username, string(j.Credential), a.EnvelopeFrom, []string{a.Recipient}, body)
	} else {
		if p.Mailer == nil {
			return jobs.Discard(errors.New("imip: relay job but no mailer"))
		}
		// A relay always uses the server's own envelope (bounces + SPF align on the
		// server). For a genuine relay job that equals the stored envelope_from; for
		// a `calctl imip resend --relay` override of a per-user job (identity
		// rewritten to relay, credential dropped), it correctly overrides the
		// stored user address.
		sendErr = p.Mailer.Send(p.SenderEmail, []string{a.Recipient}, body)
	}
	p.Metrics.ObserveIMipSend(time.Since(start).Seconds())

	if sendErr == nil {
		p.Metrics.IMipDelivery(a.Outcome)
		p.logger().Info("imip delivered (durable)", attrs...)
		p.writeBackStatus(ctx, a, statusSent)
		return nil
	}
	// Transient and attempts remain → reschedule (the queue applies backoff).
	if retryableSend(sendErr, j.Attempt) && j.Attempt < j.MaxAttempts {
		p.logger().Warn("imip durable retry scheduled", append(attrs, "err", sendErr)...)
		return sendErr
	}
	// Terminal: a permanent rejection, or a transient one out of retries.
	status, oc := classifySendError(sendErr)
	if retryableSend(sendErr, j.Attempt) {
		oc = "retry_exhausted"
	}
	p.Metrics.IMipDelivery(oc)
	p.logger().Warn("imip durable giving up", append(attrs, "err", sendErr, "status", status)...)
	p.writeBackStatus(ctx, a, status)
	return jobs.Discard(sendErr)
}

// writeBackStatus patches a durable job's terminal status onto its stored object
// (no-op when the job carried no object_path — a cancel or resource reply).
func (p *IMipPlugin) writeBackStatus(ctx context.Context, a imipJob, status string) {
	if a.ObjectPath == "" || p.WriteBack == nil {
		return
	}
	attendee := a.Attendee
	if attendee == "" {
		attendee = "mailto:" + a.Recipient
	}
	p.WriteBack(ctx, a.ObjectPath, a.Method, attendee, status)
}

func (p *IMipPlugin) messageLimit() int { return messageLimit(p.MaxMessageBytes) }

// jobPrincipal is the principal a queued send is keyed and counted under:
// the owner of the calendar the scheduling object lives in. Not the logged-in
// user: an owner and their delegate saving the same event must supersede
// each other's pending invitation, as they did before the sender became
// part of the key, or the attendee gets both revisions and may get the
// older one last. Two unrelated users never write to the same calendar, so
// their jobs for one UID still stay apart. A send with no stored object
// falls back to the requester.
func jobPrincipal(r *http.Request, objectPath string) string {
	parts := strings.Split(strings.Trim(objectPath, "/"), "/")
	if len(parts) >= 3 && parts[0] == "calendars" && parts[1] != "" {
		return "principals/" + parts[1]
	}
	return dav.Principal(r.Context())
}

// senderOwnedByPrincipal reports whether the full msg.Sender (a "mailto:" URI)
// is one of the addresses the principal may send as.
func (p *IMipPlugin) senderOwnedByPrincipal(ctx context.Context, sender, principal string) bool {
	if principal == "" || p.SenderAddresses == nil {
		return false
	}
	for _, addr := range p.SenderAddresses(ctx, principal) {
		if strings.EqualFold(addr, sender) {
			return true
		}
	}
	return false
}

// mapSubmitError translates a synchronous submission failure into a schedule-
// status and metric via the shared classifier: an auth rejection (5.3), an
// over-limit/temporary 4xx (5.3, the expected client-side rate_limited series,
// not alert-worthy smtp_error), or any other error (5.1).
func (p *IMipPlugin) mapSubmitError(msg *ical.Message, err error) bool {
	status, outcome := classifySendError(err)
	msg.ScheduleStatus = status
	p.Metrics.IMipDelivery(outcome)
	p.logDelivery(outcome, msg, err)
	return true
}

// framedEmail assembles the RFC 5322 message: leading holds the From/Reply-To
// framing, then the To/Subject/Date/Message-ID/MIME tail and body. Addresses
// and the subject go through net/mail and mime (RFC 2047) encoding, after
// stripHeaderChars removes CR/LF from the untrusted values.
func (p *IMipPlugin) framedEmail(leading []string, msg *ical.Message, recipient, subject string, body []byte) []byte {
	now := time.Now
	if p.Now != nil {
		now = p.Now
	}
	headers := append(leading,
		"To: "+formatAddress(msg.RecipientName, recipient),
		"Subject: "+mime.QEncoding.Encode("utf-8", truncateRunes(stripHeaderChars(subject), maxSubjectRunes)),
		"Date: "+now().Format(time.RFC1123Z),
		"Message-ID: "+newMessageID(p.SenderEmail),
		"MIME-Version: 1.0",
		"Content-Type: text/calendar; charset=UTF-8; method="+stripHeaderChars(msg.Method),
	)
	return []byte(joinHeaders(headers) + "\r\n\r\n" + string(body))
}

// joinHeaders folds each header line and joins them with CRLF.
func joinHeaders(headers []string) string {
	folded := make([]string, len(headers))
	for i, h := range headers {
		folded[i] = foldHeader(h)
	}
	return strings.Join(folded, "\r\n")
}

// foldHeader folds one "Name: value" line at its spaces (RFC 5322 §2.2.3) so
// that no physical line passes 78 octets where a space allows it. The hard
// limit is 998: mime's Q encoding writes a long non-ASCII value as many
// encoded-words on one line, which a long name or subject took far past it.
// Each encoded-word is at most 75 octets and the callers cap the unbroken
// runs they pass (names, subjects, addresses), so a line that cannot be
// folded at 78 still stays well inside 998.
func foldHeader(line string) string {
	const limit = 78
	if len(line) <= limit {
		return line
	}
	var b strings.Builder
	n := 0
	for i, word := range strings.Split(line, " ") {
		switch {
		case i == 0:
		case n+1+len(word) > limit:
			b.WriteString("\r\n ")
			n = 1
		default:
			b.WriteByte(' ')
			n++
		}
		b.WriteString(word)
		n += len(word)
	}
	return b.String()
}

// truncateRunes cuts s to at most n runes, marking a cut with an ellipsis.
func truncateRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n]) + "…"
}

// viaCalendar frames a calendar user's free-text name for a From header whose
// address is the server's: collapsed to one line, capped, and marked as sent
// through the calendar. An empty name stays empty.
func viaCalendar(name string) string {
	name = truncateRunes(oneLine(stripHeaderChars(name)), maxDisplayNameRunes)
	if name == "" {
		return ""
	}
	return name + " via Calendar"
}

// formatAddress renders a mailbox header value with the display name capped.
// A malformed address (a mis-provisioned principal) is written bare: net/mail
// would turn it into a meaningless "<local@>".
func formatAddress(name, addr string) string {
	return renderAddress(truncateRunes(stripHeaderChars(name), maxDisplayNameRunes), addr)
}

// renderAddress is formatAddress for a name the caller has already capped.
func renderAddress(name, addr string) string {
	name, addr = stripHeaderChars(name), stripHeaderChars(addr)
	if _, err := mail.ParseAddress(addr); err != nil {
		return addr
	}
	if name == addr {
		name = ""
	}
	return (&mail.Address{Name: name, Address: addr}).String()
}

// newMessageID returns a unique Message-ID in the domain of the server's
// sender address. A durable job keeps the framed bytes, so retries of one
// send share an ID and receivers can drop the duplicates.
func newMessageID(senderEmail string) string {
	domain := "localhost"
	if at := strings.LastIndex(senderEmail, "@"); at >= 0 && at < len(senderEmail)-1 {
		domain = stripHeaderChars(senderEmail[at+1:])
	}
	var b [16]byte
	rand.Read(b[:])
	return "<" + hex.EncodeToString(b[:]) + "@" + domain + ">"
}

// stripHeaderChars removes CR and LF so untrusted values (event summaries,
// attendee names, addresses) cannot inject extra email headers or a body.
func stripHeaderChars(s string) string {
	return strings.NewReplacer("\r", "", "\n", "").Replace(s)
}

// eventSummaryText returns the SUMMARY of the message's first VEVENT.
func eventSummaryText(msg *ical.Message) string {
	return eventProp(msg, "SUMMARY")
}

// eventProp returns the named property of the message's first VEVENT ("" if
// absent). Used to lift the coalescing keys (SEQUENCE, DTSTAMP) into a durable
// job's args (D10).
func eventProp(msg *ical.Message, name string) string {
	if msg.Calendar == nil {
		return ""
	}
	for _, comp := range msg.Calendar.Children {
		if comp.Name == "VEVENT" {
			if pr := comp.Props.Get(name); pr != nil {
				return pr.Value
			}
		}
	}
	return ""
}

// eventSequence returns the event's SEQUENCE as canonical decimal digits.
// The queue casts it in SQL inside the coalesce predicate, so a client value
// that is not a non-negative integer (SEQUENCE:1.0, a negative, a 20-digit
// number) must never reach the row: it would error the enqueue, the caller
// would fall back to a synchronous send, and the stale job would deliver
// later (audit 5.6). Anything unusable reads as 0.
func eventSequence(msg *ical.Message) string {
	s := strings.TrimSpace(eventProp(msg, "SEQUENCE"))
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 0 {
		return "0"
	}
	return strconv.FormatInt(n, 10)
}

// eventDTStamp returns the event's DTSTAMP canonicalised to UTC
// (yyyymmddThhmmssZ), the form the coalesce predicate compares as text. A
// DTSTAMP written with a TZID or without seconds would otherwise never
// collate against a canonical one.
func eventDTStamp(msg *ical.Message) string {
	if msg.Calendar == nil {
		return ""
	}
	for _, comp := range msg.Calendar.Children {
		if comp.Name != "VEVENT" {
			continue
		}
		pr := comp.Props.Get("DTSTAMP")
		if pr == nil {
			return ""
		}
		t, err := pr.DateTime(time.UTC)
		if err != nil {
			return strings.TrimSpace(pr.Value)
		}
		return t.UTC().Format("20060102T150405Z")
	}
	return ""
}
