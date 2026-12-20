// Package config loads calendsd settings from a TOML file. It parses the
// small subset of TOML the config uses (comments, [section] and [a.b] tables,
// and string/bool/integer/string-array values) without a third-party
// dependency. Command-line flags override any value set here.
package config

import (
	"encoding/base64"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/migadu/calendsd/internal/quota"
)

// DecodeIMipCredentialKey decodes the base64 iMIP durable-queue credential key
// and validates it is exactly 32 bytes (AES-256). Empty input returns (nil, nil):
// the per-user durable path is simply off (D12). A present-but-malformed key is
// an error so the server fails closed at startup rather than silently dropping
// metered durability.
func DecodeIMipCredentialKey(b64 string) ([]byte, error) {
	b64 = strings.TrimSpace(b64)
	if b64 == "" {
		return nil, nil
	}
	k, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, fmt.Errorf("scheduling.imip.credential_key: not valid base64: %w", err)
	}
	if len(k) != 32 {
		return nil, fmt.Errorf("scheduling.imip.credential_key: must decode to 32 bytes, got %d", len(k))
	}
	return k, nil
}

// Config is the full calendsd configuration, matching config.toml.example.
// Zero values mean "unset" so callers can tell a real value from a default.
type Config struct {
	Server struct {
		Addr string
		// RequestTimeout bounds one DAV request (duration string, e.g.
		// "10m"); empty means 300 s. QuotaCacheAccounts is how many
		// accounts' usage the quota check remembers; 0 means 20,000.
		RequestTimeout     string
		QuotaCacheAccounts int
		// MetricsAddr, when set, serves Prometheus /metrics on a second
		// plain-HTTP listener. Bind loopback or a firewalled interface; it
		// has no TLS and no auth.
		MetricsAddr string
		// PprofAddr, when set, serves Go's /debug/pprof on a listener of
		// its own; it must be a loopback address.
		PprofAddr string
		// APIAddr, when set, serves the webmail contacts JSON API
		// (docs/webmail-contacts.md) on a third plain-HTTP
		// listener, authenticated with the user's own mailbox credentials via
		// the same backend as DAV. Loopback only: it is never meant to be
		// reachable through the public DAV hostname.
		APIAddr string
		BaseURI string
		Realm   string
		TLS     struct {
			Cert string
			Key  string
		}
		// Rcptd, when URL is set, authenticates via an rcptd daemon's /auth
		// endpoint instead of the users table (see [server.rcptd]).
		Rcptd struct {
			URL   string
			Token string
		}
		// PasswdFile authenticates against a local Dovecot passwd-file
		// instead of the users table (see [server] passwd_file).
		PasswdFile string
		// AdminAPI, when Addr is set, serves the account API
		// (docs/design/ACCOUNT-API-PLAN.md §3) on its own plain-HTTP
		// listener: account soft-delete, restore and purge for the mailbox
		// control panel. See [server.admin_api].
		AdminAPI struct {
			Addr string
			// APIKey is the bearer token; $CALSERVER_ADMIN_API_KEY when
			// empty. The API never starts without one.
			APIKey string
			// AllowedHosts are the client addresses (IPs or CIDR prefixes)
			// that may connect. Empty means loopback only.
			AllowedHosts []string
		}
		// TempFileFilter intercepts OS junk files (._*, .DS_Store, ...) into a
		// scratch directory instead of the backend. TempFileDir is that
		// directory (defaults to a subdir of the system temp dir when empty).
		// Off by default.
		TempFileFilter bool
		TempFileDir    string
		// WebURL is the calclient origin (e.g. https://calendar.example.org)
		// that emails link to. Empty disables share-invite emails
		// (docs/share-invite-email.md).
		WebURL string
	}
	Database struct {
		DSN string
		// Connection-pool bounds. All optional; zero/empty means the
		// storage.DefaultPool value. Tune these when calendsd shares a
		// Postgres server with other services and load could otherwise open
		// too many connections.
		MaxOpenConns int
		MaxIdleConns int
		// ConnMaxLifetime is a Go duration string ("5m", "30s"); empty means
		// the default. Retires connections so the pool recovers across
		// Postgres failovers and poolers.
		ConnMaxLifetime string
	}
	// Logging holds log-verbosity and request-debugging options.
	Logging struct {
		// Level is the log verbosity: debug, info, warn, or error. Empty
		// means the built-in default (info).
		Level      string
		RequestDir string
		// AccessLog emits one slog line per request into the main log (so it
		// shares its rotation). Cheap enough to leave on; off by default.
		AccessLog bool
	}
	Scheduling struct {
		// MaxAttendees caps the distinct ATTENDEEs one calendar object may
		// schedule (default 250): each is an iTIP message and possibly an
		// email. The one deployment-specific scheduling knob.
		MaxAttendees int
		IMip         struct {
			SMTP            string
			Sender          string
			SendAsOrganizer bool
			// Submission, when set, is the SMTP submission host:port used to
			// send invitations AS the logged-in user (authenticated with their
			// own credentials), so mail is DKIM/allowed_from-checked and metered
			// against their sending limits. Empty uses the shared relay (SMTP).
			Submission string
			// SubmissionImplicitTLS selects implicit TLS (SMTPS, :465) for the
			// submission connection; false uses STARTTLS (:587).
			SubmissionImplicitTLS bool
			// CredentialKey is the base64-encoded 32-byte AEAD key that encrypts
			// stored submission passwords for the durable, metered per-user retry
			// (docs/design/JOB-QUEUE-PLAN.md D12). Empty disables the per-user durable path —
			// per-user sends then fall back to a synchronous send. A secret:
			// keep it out of DB backups. $CALSERVER_IMIP_CREDENTIAL_KEY overrides
			// this value.
			CredentialKey string
			// Queue tunes the durable job queue's background sweeps. Every field is
			// optional; empty/zero means the internal/jobs default.
			Queue struct {
				// ReclaimAfter is how long an 'executing' job may go silent (a
				// worker that died mid-send) before the reclaim sweep retries it;
				// it must exceed the mailer timeout. Duration string, e.g. "5m".
				ReclaimAfter string
				// CredentialTTL is how long a stored credential is retained before
				// the purge sweep clears it (≈ the retry window). Duration string.
				CredentialTTL string
				// Retention is how long settled (completed/discarded) job rows are
				// kept before pruning. Duration string.
				Retention string
				// Workers is the number of concurrent claim loops (default 4).
				Workers int
				// MaxPendingPerUser caps one user's sends waiting in the queue;
				// zero means the default (1000).
				MaxPendingPerUser int
			}
		}
	}
	// CalendarServer holds the Calendar-Server compatibility extensions.
	// Every one defaults to false/empty when omitted.
	CalendarServer struct {
		Browser              bool
		AutoProvision        bool
		PerUserProps         bool
		ExpandGroups         bool
		PrincipalsReadable   bool
		AutoSchedulePrefixes []string
		AdminPrincipals      []string
	}
	// Admin holds admin panel (`calctl panel`) settings. Only the panel reads them;
	// calendsd ignores the section. Command-line flags override these.
	Admin struct {
		// AuthFile is the htpasswd file (bcrypt entries, htpasswd -B) of admin
		// logins. Required for the panel to start; -admin-auth overrides it.
		AuthFile string
		// Addr is the panel's listen address. Empty uses the -addr default.
		// Basic auth resends the password: loopback/LAN or behind TLS only.
		Addr string
	}
	// Retention holds account soft-delete settings.
	Retention struct {
		// DeletedDays is how long a soft-deleted account is kept before the
		// purge job removes it. 0 means the built-in default (see
		// RetentionDays). Only consulted when scheduling a deletion.
		DeletedDays int
		// ChangeLogDays is how long sync change rows are kept before the
		// server prunes them; a client whose sync token is older resyncs in
		// full. 0 means the built-in default, negative keeps them all (see
		// ChangeLogRetention).
		ChangeLogDays int
	}
	// Limits holds the storage limits ([limits]): how much a user may
	// store and how many collections and objects. Unlike the rest of this
	// struct a zero is not "unset" here but a real setting, "no limit", so
	// each field is a pointer and nil is the absent key, for which the
	// built-in default applies (quota.DefaultLimits). Negative values are
	// refused at startup.
	Limits struct {
		MaxUserBytes          *int
		MaxEventBytes         *int
		MaxContactBytes       *int
		MaxCalendars          *int
		MaxAddressBooks       *int
		MaxCollectionObjects  *int
		MaxInboxItems         *int
		MaxContactSuggestions *int
		MaxDeadProperties     *int
		MaxDeadPropertyBytes  *int
		MaxExportObjects      *int
		MaxExportBytes        *int
	}
	// Push holds WebDAV-Push settings (docs/design/PUSH-PLAN.md). Off by default; when
	// Enabled, the VAPID keys and TopicSecret must be set or the server fails
	// closed at startup.
	Push struct {
		// Enabled turns on WebDAV-Push advertisement, registration, and
		// notification delivery.
		Enabled bool
		// VAPIDSubject is the RFC 8292 'sub' claim (a mailto: or https: URL
		// identifying this server to the push service).
		VAPIDSubject string
		// VAPIDPublicKey / VAPIDPrivateKey are the base64url-encoded P-256
		// VAPID keypair (generate once; the private key is a secret).
		VAPIDPublicKey  string
		VAPIDPrivateKey string
		// TopicSecret is the HMAC key deriving the opaque per-collection push
		// topic. A secret; changing it re-topics every collection (clients
		// re-register on their next discovery).
		TopicSecret string
		// MaxSubscriptions caps live push subscriptions per principal
		// (default 50). The one deployment-specific knob in the push
		// hardening: a site with many devices per user may raise it.
		MaxSubscriptions int
		// SendConcurrency, SendsPerUser, DropAfterFailures and
		// DropFailingAfter tune delivery (internal/push); zero or empty
		// means the built-in default.
		SendConcurrency   int
		SendsPerUser      int
		DropAfterFailures int
		DropFailingAfter  string
	}
}

// FileLimits resolves [limits] as the file alone gives it: each key that
// is present, and the built-in default for each that is not. calctl, which
// has no limit flags, reads the limits this way; the servers lay their
// flags over it (SharedServerFlags).
func (c *Config) FileLimits() quota.Limits {
	l := quota.DefaultLimits()
	set := func(dst *int, v *int) {
		if v != nil {
			*dst = *v
		}
	}
	set64 := func(dst *int64, v *int) {
		if v != nil {
			*dst = int64(*v)
		}
	}
	set64(&l.MaxUserBytes, c.Limits.MaxUserBytes)
	set64(&l.MaxEventBytes, c.Limits.MaxEventBytes)
	set64(&l.MaxContactBytes, c.Limits.MaxContactBytes)
	set(&l.MaxCalendars, c.Limits.MaxCalendars)
	set(&l.MaxAddressBooks, c.Limits.MaxAddressBooks)
	set(&l.MaxCollectionObjects, c.Limits.MaxCollectionObjects)
	set(&l.MaxInboxItems, c.Limits.MaxInboxItems)
	set(&l.MaxContactSuggestions, c.Limits.MaxContactSuggestions)
	set(&l.MaxDeadProperties, c.Limits.MaxDeadProperties)
	set(&l.MaxDeadPropertyBytes, c.Limits.MaxDeadPropertyBytes)
	set(&l.MaxExportObjects, c.Limits.MaxExportObjects)
	set(&l.MaxExportBytes, c.Limits.MaxExportBytes)
	return l
}

// DefaultRetentionDays is the fallback grace period for soft-deleted accounts
// when [retention].deleted_days is unset or non-positive.
const DefaultRetentionDays = 30

// RetentionDays applies the DefaultRetentionDays fallback so the admin panel
// and the calctl commands default identically.
func RetentionDays(days int) int {
	if days <= 0 {
		return DefaultRetentionDays
	}
	return days
}

// DefaultChangeLogDays is the change-log retention when
// [retention].change_log_days is unset or 0.
const DefaultChangeLogDays = 90

// ChangeLogRetention turns [retention].change_log_days into a duration,
// applying DefaultChangeLogDays; 0 means keep every change row.
func ChangeLogRetention(days int) time.Duration {
	switch {
	case days < 0:
		return 0
	case days == 0:
		days = DefaultChangeLogDays
	}
	return time.Duration(days) * 24 * time.Hour
}

// Load reads and parses a TOML config file.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	flat, err := parse(string(data))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}

	cfg := &Config{}
	// A present key of the wrong type must fail like an unknown key does —
	// silently reading `access_log = "True"` (a string) as false hides the
	// intended setting behind a healthy-looking startup.
	var typeErrs []string
	badType := func(key, want string, got any) {
		typeErrs = append(typeErrs, fmt.Sprintf("config key %q must be %s, not %s", key, want, describeValue(got)))
	}
	// Every accessor records the key it reads, so the keys it reads are the
	// recognised ones: anything else in the file is a typo worth reporting
	// rather than silently ignoring, with no separate list to keep in step.
	consumed := map[string]bool{}
	str := func(key string) string {
		consumed[key] = true
		v, present := flat[key]
		if !present {
			return ""
		}
		s, ok := v.(string)
		if !ok {
			badType(key, "a quoted string", v)
		}
		return s
	}
	boolean := func(key string) bool {
		consumed[key] = true
		v, present := flat[key]
		if !present {
			return false
		}
		b, ok := v.(bool)
		if !ok {
			badType(key, "true or false (unquoted)", v)
		}
		return b
	}
	integer := func(key string) int {
		consumed[key] = true
		v, present := flat[key]
		if !present {
			return 0
		}
		i, ok := v.(int)
		if !ok {
			badType(key, "an integer (unquoted)", v)
		}
		return i
	}
	// optInteger is integer for a setting whose zero means something: nil
	// when the key is absent.
	optInteger := func(key string) *int {
		if _, present := flat[key]; !present {
			consumed[key] = true
			return nil
		}
		i := integer(key)
		return &i
	}
	list := func(key string) []string {
		consumed[key] = true
		v, present := flat[key]
		if !present {
			return nil
		}
		l, ok := v.([]string)
		if !ok {
			badType(key, "an array of quoted strings", v)
		}
		return l
	}

	cfg.Server.Addr = str("server.addr")
	cfg.Server.RequestTimeout = str("server.request_timeout")
	cfg.Server.QuotaCacheAccounts = integer("server.quota_cache_accounts")
	cfg.Server.MetricsAddr = str("server.metrics_addr")
	cfg.Server.PprofAddr = str("server.pprof_addr")
	cfg.Server.APIAddr = str("server.api_addr")
	cfg.Server.BaseURI = str("server.base_uri")
	cfg.Server.Realm = str("server.realm")
	cfg.Server.TLS.Cert = str("server.tls.cert")
	cfg.Server.TLS.Key = str("server.tls.key")
	cfg.Server.Rcptd.URL = str("server.rcptd.url")
	cfg.Server.Rcptd.Token = str("server.rcptd.token")
	cfg.Server.PasswdFile = str("server.passwd_file")
	cfg.Server.AdminAPI.Addr = str("server.admin_api.addr")
	cfg.Server.AdminAPI.APIKey = str("server.admin_api.api_key")
	cfg.Server.AdminAPI.AllowedHosts = list("server.admin_api.allowed_hosts")
	cfg.Server.TempFileFilter = boolean("server.temp_file_filter")
	cfg.Server.TempFileDir = str("server.temp_file_dir")
	cfg.Server.WebURL = str("server.web_url")
	cfg.Database.DSN = str("database.dsn")
	cfg.Database.MaxOpenConns = integer("database.max_open_conns")
	cfg.Database.MaxIdleConns = integer("database.max_idle_conns")
	cfg.Database.ConnMaxLifetime = str("database.conn_max_lifetime")
	cfg.Logging.Level = str("logging.level")
	cfg.Logging.RequestDir = str("logging.request_dir")
	cfg.Logging.AccessLog = boolean("logging.access_log")
	cfg.Scheduling.MaxAttendees = integer("scheduling.max_attendees")
	cfg.Scheduling.IMip.SMTP = str("scheduling.imip.smtp")
	cfg.Scheduling.IMip.Sender = str("scheduling.imip.sender")
	cfg.Scheduling.IMip.SendAsOrganizer = boolean("scheduling.imip.send_as_organizer")
	cfg.Scheduling.IMip.Submission = str("scheduling.imip.submission")
	cfg.Scheduling.IMip.SubmissionImplicitTLS = boolean("scheduling.imip.submission_implicit_tls")
	cfg.Scheduling.IMip.CredentialKey = str("scheduling.imip.credential_key")
	cfg.Scheduling.IMip.Queue.ReclaimAfter = str("scheduling.imip.queue.reclaim_after")
	cfg.Scheduling.IMip.Queue.CredentialTTL = str("scheduling.imip.queue.credential_ttl")
	cfg.Scheduling.IMip.Queue.Retention = str("scheduling.imip.queue.retention")
	cfg.Scheduling.IMip.Queue.Workers = integer("scheduling.imip.queue.workers")
	cfg.Scheduling.IMip.Queue.MaxPendingPerUser = integer("scheduling.imip.queue.max_pending_per_user")
	cfg.CalendarServer.Browser = boolean("calendarserver.browser")
	cfg.CalendarServer.AutoProvision = boolean("calendarserver.auto_provision")
	cfg.CalendarServer.PerUserProps = boolean("calendarserver.per_user_props")
	cfg.CalendarServer.ExpandGroups = boolean("calendarserver.expand_groups")
	cfg.CalendarServer.PrincipalsReadable = boolean("calendarserver.principals_readable")
	cfg.CalendarServer.AutoSchedulePrefixes = list("calendarserver.auto_schedule_prefixes")
	cfg.CalendarServer.AdminPrincipals = list("calendarserver.admin_principals")
	cfg.Admin.AuthFile = str("admin.auth_file")
	cfg.Admin.Addr = str("admin.addr")
	cfg.Retention.DeletedDays = integer("retention.deleted_days")
	cfg.Retention.ChangeLogDays = integer("retention.change_log_days")
	cfg.Limits.MaxUserBytes = optInteger("limits.max_user_bytes")
	cfg.Limits.MaxEventBytes = optInteger("limits.max_event_bytes")
	cfg.Limits.MaxContactBytes = optInteger("limits.max_contact_bytes")
	cfg.Limits.MaxCalendars = optInteger("limits.max_calendars")
	cfg.Limits.MaxAddressBooks = optInteger("limits.max_address_books")
	cfg.Limits.MaxCollectionObjects = optInteger("limits.max_collection_objects")
	cfg.Limits.MaxInboxItems = optInteger("limits.max_inbox_items")
	cfg.Limits.MaxContactSuggestions = optInteger("limits.max_contact_suggestions")
	cfg.Limits.MaxDeadProperties = optInteger("limits.max_dead_properties")
	cfg.Limits.MaxDeadPropertyBytes = optInteger("limits.max_dead_property_bytes")
	cfg.Limits.MaxExportObjects = optInteger("limits.max_export_objects")
	cfg.Limits.MaxExportBytes = optInteger("limits.max_export_bytes")
	cfg.Push.Enabled = boolean("push.enabled")
	cfg.Push.VAPIDSubject = str("push.vapid_subject")
	cfg.Push.VAPIDPublicKey = str("push.vapid_public_key")
	cfg.Push.VAPIDPrivateKey = str("push.vapid_private_key")
	cfg.Push.TopicSecret = str("push.topic_secret")
	cfg.Push.MaxSubscriptions = integer("push.max_subscriptions")
	cfg.Push.SendConcurrency = integer("push.send_concurrency")
	cfg.Push.SendsPerUser = integer("push.sends_per_user")
	cfg.Push.DropAfterFailures = integer("push.drop_after_failures")
	cfg.Push.DropFailingAfter = str("push.drop_failing_after")

	for key := range flat {
		if !consumed[key] {
			return nil, fmt.Errorf("%s: unknown config key %q", path, key)
		}
	}
	if len(typeErrs) > 0 {
		return nil, fmt.Errorf("%s: %s", path, strings.Join(typeErrs, "; "))
	}
	return cfg, nil
}

// describeValue names a parsed value's type and content for type-mismatch
// errors, e.g. `the string "True"`.
func describeValue(v any) string {
	switch t := v.(type) {
	case string:
		return fmt.Sprintf("the string %q", t)
	case bool:
		return fmt.Sprintf("the boolean %v", t)
	case int:
		return fmt.Sprintf("the integer %d", t)
	case []string:
		return "an array"
	default:
		return fmt.Sprintf("%v", v)
	}
}

// parse reads the TOML subset into a flat map keyed by "section.key". A
// section or key given twice is an error, as in TOML: the later one used to
// win without a word, so an edit near the top of a long file could be
// silently undone by an old line further down (review-2026-12).
func parse(text string) (map[string]any, error) {
	out := map[string]any{}
	section := ""
	sections := map[string]int{}
	keyLines := map[string]int{}
	for n, raw := range strings.Split(text, "\n") {
		line := stripComment(raw)
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "[") {
			if !strings.HasSuffix(line, "]") {
				return nil, fmt.Errorf("line %d: malformed section header %q", n+1, line)
			}
			section = strings.TrimSpace(line[1 : len(line)-1])
			if first, seen := sections[section]; seen {
				return nil, fmt.Errorf("line %d: section [%s] already defined on line %d", n+1, section, first)
			}
			sections[section] = n + 1
			continue
		}
		eq := strings.IndexByte(line, '=')
		if eq < 0 {
			return nil, fmt.Errorf("line %d: expected key = value, got %q", n+1, line)
		}
		key := strings.TrimSpace(line[:eq])
		if section != "" {
			key = section + "." + key
		}
		value, err := parseValue(strings.TrimSpace(line[eq+1:]))
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", n+1, err)
		}
		if first, seen := keyLines[key]; seen {
			return nil, fmt.Errorf("line %d: %s already set on line %d", n+1, key, first)
		}
		keyLines[key] = n + 1
		out[key] = value
	}
	return out, nil
}

// stripComment removes a trailing "# comment", honouring quoted strings so a
// '#' inside a value is left alone, including after an escaped quote.
func stripComment(line string) string {
	inQuote := false
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case '\\':
			if inQuote {
				i++ // skip the escaped character
			}
		case '"':
			inQuote = !inQuote
		case '#':
			if !inQuote {
				return line[:i]
			}
		}
	}
	return line
}

func parseValue(s string) (any, error) {
	switch {
	case s == "true":
		return true, nil
	case s == "false":
		return false, nil
	case strings.HasPrefix(s, `"`):
		return unquote(s)
	case strings.HasPrefix(s, "["):
		return parseArray(s)
	default:
		if i, err := strconv.Atoi(s); err == nil {
			return i, nil
		}
		return nil, fmt.Errorf("unrecognised value %q", s)
	}
}

// unquote reads s as exactly one TOML basic string.
func unquote(s string) (string, error) {
	v, rest, err := scanString(s)
	if err != nil {
		return "", err
	}
	if rest != "" {
		return "", fmt.Errorf("unexpected %q after string", rest)
	}
	return v, nil
}

// scanString reads the TOML basic string ("...") at the start of s, decoding
// its escapes, and returns the rest of s after the closing quote. A secret
// or path containing a quote or backslash must be written escaped, so the
// escapes have to be decoded rather than kept verbatim.
func scanString(s string) (value, rest string, err error) {
	if !strings.HasPrefix(s, `"`) {
		return "", "", fmt.Errorf("expected a quoted string, got %q", s)
	}
	var b strings.Builder
	for i := 1; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '"':
			return b.String(), strings.TrimSpace(s[i+1:]), nil
		case c != '\\':
			b.WriteByte(c)
			continue
		}
		i++
		if i == len(s) {
			break
		}
		switch e := s[i]; e {
		case '"', '\\':
			b.WriteByte(e)
		case 'b':
			b.WriteByte('\b')
		case 't':
			b.WriteByte('\t')
		case 'n':
			b.WriteByte('\n')
		case 'f':
			b.WriteByte('\f')
		case 'r':
			b.WriteByte('\r')
		case 'u', 'U':
			n := 4
			if e == 'U' {
				n = 8
			}
			if i+n >= len(s) {
				return "", "", fmt.Errorf("short \\%c escape in %q", e, s)
			}
			code, err := strconv.ParseUint(s[i+1:i+1+n], 16, 32)
			if err != nil || !utf8.ValidRune(rune(code)) {
				return "", "", fmt.Errorf("invalid \\%c escape %q in %q", e, s[i+1:i+1+n], s)
			}
			b.WriteRune(rune(code))
			i += n
		default:
			return "", "", fmt.Errorf("invalid escape \\%c in %q", e, s)
		}
	}
	return "", "", fmt.Errorf("unterminated string %q", s)
}

// parseArray reads a single-line array of quoted strings, e.g.
// ["resource", "location"].
func parseArray(s string) ([]string, error) {
	if !strings.HasSuffix(s, "]") {
		return nil, fmt.Errorf("unterminated array %q (arrays must be single-line)", s)
	}
	// Scan element by element rather than splitting on commas: a quoted
	// element may itself contain a comma.
	rest := strings.TrimSpace(s[1 : len(s)-1])
	out := []string{}
	for rest != "" {
		v, after, err := scanString(rest)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
		switch {
		case after == "":
			rest = ""
		case strings.HasPrefix(after, ","):
			rest = strings.TrimSpace(after[1:])
		default:
			return nil, fmt.Errorf("expected , between array elements, got %q", after)
		}
	}
	return out, nil
}
