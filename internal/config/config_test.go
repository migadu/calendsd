package config

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestLoad(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	content := `
# calendsd config
[server]
addr = ":9090"            # inline comment
metrics_addr = "127.0.0.1:9464"
base_uri = "/dav/"
realm = "SabreDAV"

[server.tls]
cert = "/etc/calserver/tls.crt"
key = "/etc/calserver/tls.key"  # note the # is fine outside quotes

[database]
dsn = "postgres://localhost/calserver?sslmode=disable"

[scheduling.imip]
smtp = "mail.example.org:587"
sender = "calendar@example.org"
credential_key = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAEE="

[scheduling.imip.queue]
reclaim_after = "6m"
workers = 8

[calendarserver]
browser = true
auto_provision = false
per_user_props = true
auto_schedule_prefixes = ["resource", "location"]

[retention]
deleted_days = 14
change_log_days = 30
`
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if cfg.Server.Addr != ":9090" {
		t.Errorf("Addr = %q", cfg.Server.Addr)
	}
	if cfg.Server.MetricsAddr != "127.0.0.1:9464" {
		t.Errorf("MetricsAddr = %q", cfg.Server.MetricsAddr)
	}
	if cfg.Server.BaseURI != "/dav/" {
		t.Errorf("BaseURI = %q", cfg.Server.BaseURI)
	}
	if cfg.Server.TLS.Cert != "/etc/calserver/tls.crt" || cfg.Server.TLS.Key != "/etc/calserver/tls.key" {
		t.Errorf("TLS = %+v", cfg.Server.TLS)
	}
	if cfg.Database.DSN != "postgres://localhost/calserver?sslmode=disable" {
		t.Errorf("DSN = %q", cfg.Database.DSN)
	}
	if cfg.Scheduling.IMip.SMTP != "mail.example.org:587" {
		t.Errorf("IMip.SMTP = %q", cfg.Scheduling.IMip.SMTP)
	}
	if cfg.Scheduling.IMip.Queue.ReclaimAfter != "6m" || cfg.Scheduling.IMip.Queue.Workers != 8 {
		t.Errorf("IMip.Queue = %+v", cfg.Scheduling.IMip.Queue)
	}
	if k, err := DecodeIMipCredentialKey(cfg.Scheduling.IMip.CredentialKey); err != nil || len(k) != 32 {
		t.Errorf("DecodeIMipCredentialKey = %d bytes, %v; want 32, nil", len(k), err)
	}
	if !cfg.CalendarServer.Browser || cfg.CalendarServer.AutoProvision || !cfg.CalendarServer.PerUserProps {
		t.Errorf("CalendarServer bools = %+v", cfg.CalendarServer)
	}
	if want := []string{"resource", "location"}; !reflect.DeepEqual(cfg.CalendarServer.AutoSchedulePrefixes, want) {
		t.Errorf("AutoSchedulePrefixes = %v, want %v", cfg.CalendarServer.AutoSchedulePrefixes, want)
	}
	if cfg.Retention.DeletedDays != 14 {
		t.Errorf("Retention.DeletedDays = %d, want 14", cfg.Retention.DeletedDays)
	}
	if cfg.Retention.ChangeLogDays != 30 {
		t.Errorf("Retention.ChangeLogDays = %d, want 30", cfg.Retention.ChangeLogDays)
	}
}

func TestFindDefaultConfig(t *testing.T) {
	// Exercise the relative-path entry so the test never depends on (or
	// touches) the absolute /etc locations.
	dir := t.TempDir()
	t.Chdir(dir)

	if got := FindDefaultConfig(); got != "" {
		t.Fatalf("expected no config in empty dir, got %q", got)
	}

	// A config.toml in the working directory is deliberately NOT discovered
	// (audit 6.10): calctl runs privileged actions and must not be steered
	// by a file planted where it happens to be run.
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte("[database]\ndsn = \"x\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := FindDefaultConfig(); got != "" {
		t.Fatalf("config.toml in the working directory was discovered as %q; want it ignored", got)
	}
}

func TestDecodeIMipCredentialKey(t *testing.T) {
	// Empty is not an error — the feature is just off.
	if k, err := DecodeIMipCredentialKey(""); err != nil || k != nil {
		t.Errorf("empty: got %v, %v; want nil, nil", k, err)
	}
	// A valid 32-byte key decodes.
	valid := base64.StdEncoding.EncodeToString(make([]byte, 32))
	if k, err := DecodeIMipCredentialKey("  " + valid + "  "); err != nil || len(k) != 32 {
		t.Errorf("valid: got %d bytes, %v; want 32, nil", len(k), err)
	}
	// Present-but-malformed fails closed: bad base64, and wrong length.
	if _, err := DecodeIMipCredentialKey("not@base64"); err == nil {
		t.Error("bad base64: want error")
	}
	short := base64.StdEncoding.EncodeToString(make([]byte, 16))
	if _, err := DecodeIMipCredentialKey(short); err == nil {
		t.Error("16-byte key: want error (must be 32)")
	}
}

func TestRetentionDays(t *testing.T) {
	// Non-positive falls back to the default; a positive value passes through.
	for _, tc := range []struct{ in, want int }{
		{0, DefaultRetentionDays}, {-5, DefaultRetentionDays}, {7, 7},
	} {
		if got := RetentionDays(tc.in); got != tc.want {
			t.Errorf("RetentionDays(%d) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

func TestLoadUnknownKey(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(path, []byte("[server]\nbogus = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil {
		t.Fatal("expected error for unknown key, got nil")
	}
}

func TestLoadWrongType(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		name, body string
	}{
		// The classic: a quoted boolean silently read as false before.
		{"quoted bool", "[logging]\naccess_log = \"True\"\n"},
		{"bool for string", "[server]\naddr = true\n"},
		{"string for int", "[retention]\ndeleted_days = \"30\"\n"},
		{"string for array", "[calendarserver]\nauto_schedule_prefixes = \"resource\"\n"},
	} {
		path := filepath.Join(dir, "config.toml")
		if err := os.WriteFile(path, []byte(tc.body), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(path); err == nil {
			t.Errorf("%s: expected a type error, got nil", tc.name)
		}
	}
}

func TestParseValues(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want any
	}{
		{`"hi"`, "hi"},
		{`true`, true},
		{`false`, false},
		{`42`, 42},
		{`[]`, []string{}},
		{`["a", "b"]`, []string{"a", "b"}},
		{`"has # hash"`, "has # hash"},
		// Escapes are decoded, not kept verbatim.
		{`"pa\"ss\\word"`, `pa"ss\word`},
		{`"a\tb\nc"`, "a\tb\nc"},
		{`"café \U0001F600"`, "café 😀"},
		{`["a,b", "c\"d"]`, []string{"a,b", `c"d`}},
	} {
		got, err := parseValue(tc.in)
		if err != nil {
			t.Errorf("parseValue(%q): %v", tc.in, err)
			continue
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("parseValue(%q) = %#v, want %#v", tc.in, got, tc.want)
		}
	}
	for _, bad := range []string{`"a\q"`, `"\u12"`, `"\uD800"`, `"open\"`, `"a" "b"`, `["a" "b"]`} {
		if v, err := parseValue(bad); err == nil {
			t.Errorf("parseValue(%q) = %#v, want an error", bad, v)
		}
	}
}

// An escaped quote must not end the string for comment stripping, or the
// rest of the value would be read as a comment.
func TestParseEscapedQuoteBeforeHash(t *testing.T) {
	flat, err := parse("[server.rcptd]\ntoken = \"a\\\"#b\" # comment\n")
	if err != nil {
		t.Fatal(err)
	}
	if got := flat["server.rcptd.token"]; got != `a"#b` {
		t.Fatalf("token = %#v, want %q", got, `a"#b`)
	}
}

func TestChangeLogRetention(t *testing.T) {
	const day = 24 * time.Hour
	for days, want := range map[int]time.Duration{0: DefaultChangeLogDays * day, 30: 30 * day, -1: 0} {
		if got := ChangeLogRetention(days); got != want {
			t.Errorf("ChangeLogRetention(%d) = %v, want %v", days, got, want)
		}
	}
}

// A section or key given twice is an error, as in TOML; the later one used
// to win silently (review-2026-12).
func TestDuplicateSectionsAndKeysAreRefused(t *testing.T) {
	for name, text := range map[string]string{
		"key":     "[server]\naddr = \":8080\"\naddr = \":9090\"\n",
		"section": "[server]\naddr = \":8080\"\n[database]\ndsn = \"x\"\n[server]\nrealm = \"r\"\n",
	} {
		if _, err := parse(text); err == nil || !strings.Contains(err.Error(), "already") {
			t.Errorf("%s given twice: %v, want an error", name, err)
		}
	}
	if _, err := parse("[server]\naddr = \":8080\"\n[server.tls]\ncert = \"c\"\n"); err != nil {
		t.Errorf("a section and its subsection: %v", err)
	}
}

// [push] delivery settings parse, durations included; a bad duration is
// refused naming the key.
func TestPushDeliverySettings(t *testing.T) {
	m, err := resolveArgs(t, "[push]\nsend_concurrency = 16\nsends_per_user = 3\ndrop_after_failures = 5\ndrop_failing_after = \"12h\"\n")
	if err != nil {
		t.Fatal(err)
	}
	p := m.Server.Push
	if p.SendConcurrency != 16 || p.SendsPerUser != 3 || p.DropAfterFailures != 5 || p.DropFailingAfter != 12*time.Hour {
		t.Errorf("push settings = %+v", p)
	}
	if _, err := resolveArgs(t, "[push]\ndrop_failing_after = \"a day\"\n"); err == nil || !strings.Contains(err.Error(), "drop_failing_after") {
		t.Errorf("a bad duration: %v", err)
	}
}

// [scheduling.imip.queue] max_pending_per_user reaches the server config.
func TestIMipMaxPendingPerUser(t *testing.T) {
	m, err := resolveArgs(t, "[scheduling.imip.queue]\nmax_pending_per_user = 250\n")
	if err != nil {
		t.Fatal(err)
	}
	if got := m.Server.IMipQueue.MaxPendingPerUser; got != 250 {
		t.Errorf("MaxPendingPerUser = %d, want 250", got)
	}
}

// [server] request_timeout and quota_cache_accounts reach the server config;
// unset, the defaults apply.
func TestRequestTimeoutAndQuotaCache(t *testing.T) {
	m, err := resolveArgs(t, "[server]\nrequest_timeout = \"10m\"\nquota_cache_accounts = 50000\n")
	if err != nil {
		t.Fatal(err)
	}
	if got := m.Server.RequestTimeoutOrDefault(); got != 10*time.Minute {
		t.Errorf("request timeout = %v, want 10m", got)
	}
	if m.Server.QuotaCacheAccounts != 50000 {
		t.Errorf("QuotaCacheAccounts = %d", m.Server.QuotaCacheAccounts)
	}
	m, err = resolveArgs(t, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := m.Server.RequestTimeoutOrDefault(); got != 300*time.Second {
		t.Errorf("default request timeout = %v, want 300s", got)
	}
}
