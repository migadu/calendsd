package config

import (
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/migadu/calendsd/internal/quota"
)

// resolveArgs runs SharedServerFlags against a fresh default FlagSet with
// the given config file contents and further command-line arguments.
func resolveArgs(t *testing.T, content string, args ...string) (*Merged, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	saved := flag.CommandLine
	t.Cleanup(func() { flag.CommandLine = saved })
	flag.CommandLine = flag.NewFlagSet("test", flag.ContinueOnError)
	resolve := SharedServerFlags("dsn")
	if err := flag.CommandLine.Parse(append([]string{"-config", path}, args...)); err != nil {
		t.Fatal(err)
	}
	return resolve()
}

// [limits]: a key left out takes the built-in default, a key set to 0 means
// "no limit" (it is not mistaken for unset), a flag overrides the file, and
// a negative value is refused at startup.
func TestLimitsResolution(t *testing.T) {
	m, err := resolveArgs(t, "")
	if err != nil {
		t.Fatal(err)
	}
	if m.Server.Limits == nil || *m.Server.Limits != quota.DefaultLimits() {
		t.Errorf("limits with no [limits] section = %+v, want the defaults", m.Server.Limits)
	}
	if !strings.Contains(m.Server.Canonical(), "limits=user=104857600,event=1048576,contact=1048576,calendars=100,addressbooks=20,objects=25000,inbox=500") {
		t.Errorf("the config echo does not show the limits: %s", m.Server.Canonical())
	}

	m, err = resolveArgs(t, `
[limits]
max_user_bytes = 104857600
max_event_bytes = 0
max_calendars = 7
max_inbox_items = 0
`)
	if err != nil {
		t.Fatal(err)
	}
	want := quota.DefaultLimits()
	want.MaxUserBytes, want.MaxEventBytes, want.MaxCalendars, want.MaxInboxItems = 100<<20, 0, 7, 0
	if *m.Server.Limits != want {
		t.Errorf("limits from the file = %+v, want %+v", *m.Server.Limits, want)
	}
	// calctl reads the same file without the flags.
	if got := m.File.FileLimits(); got != want {
		t.Errorf("FileLimits = %+v, want %+v", got, want)
	}

	// Flags win over the file, a 0 included, and leave the rest alone.
	m, err = resolveArgs(t, "[limits]\nmax_user_bytes = 1000\nmax_calendars = 7\nmax_contact_bytes = 5000\n",
		"-max-user-bytes", "2000", "-max-calendars", "0", "-max-collection-objects", "9",
		"-max-event-bytes", "3", "-max-address-books", "4", "-max-inbox-items", "5",
		"-max-contact-suggestions", "6", "-max-dead-properties", "7", "-max-dead-property-bytes", "8",
		"-max-export-objects", "10", "-max-export-bytes", "11")
	if err != nil {
		t.Fatal(err)
	}
	want = quota.Limits{MaxUserBytes: 2000, MaxEventBytes: 3, MaxContactBytes: 5000, MaxCalendars: 0,
		MaxAddressBooks: 4, MaxCollectionObjects: 9, MaxInboxItems: 5, MaxContactSuggestions: 6,
		MaxDeadProperties: 7, MaxDeadPropertyBytes: 8, MaxExportObjects: 10, MaxExportBytes: 11}
	if *m.Server.Limits != want {
		t.Errorf("limits with flags = %+v, want %+v", *m.Server.Limits, want)
	}
	m, err = resolveArgs(t, "", "-max-contact-bytes", "77")
	if err != nil {
		t.Fatal(err)
	}
	if m.Server.Limits.MaxContactBytes != 77 || m.Server.Limits.MaxUserBytes != quota.DefaultMaxUserBytes {
		t.Errorf("limits with one flag and no file = %+v", *m.Server.Limits)
	}

	// Negative values are refused, naming the setting, from either source.
	for _, key := range []string{"max_user_bytes", "max_event_bytes", "max_contact_bytes", "max_calendars",
		"max_address_books", "max_collection_objects", "max_inbox_items", "max_contact_suggestions",
		"max_dead_properties", "max_dead_property_bytes", "max_export_objects", "max_export_bytes"} {
		if _, err := resolveArgs(t, "[limits]\n"+key+" = -1\n"); err == nil || !strings.Contains(err.Error(), key) {
			t.Errorf("%s = -1 in the file: err = %v, want a config error naming it", key, err)
		}
		if _, err := resolveArgs(t, "", "-"+strings.ReplaceAll(key, "_", "-"), "-1"); err == nil || !strings.Contains(err.Error(), key) {
			t.Errorf("-%s -1: err = %v, want a config error naming it", strings.ReplaceAll(key, "_", "-"), err)
		}
	}

	// A wrong type or a misspelt key fails the load, like any other key.
	for name, content := range map[string]string{
		"string":  "[limits]\nmax_user_bytes = \"50M\"\n",
		"unknown": "[limits]\nmax_bytes = 5\n",
	} {
		if _, err := resolveArgs(t, content); err == nil {
			t.Errorf("%s value in [limits] was accepted", name)
		}
	}
}

// The sample config documents the limits with their defaults: loading it
// must give exactly what a server without a config file runs with.
func TestSampleConfigLimitsAreTheDefaults(t *testing.T) {
	cfg, err := Load(filepath.Join("..", "..", "config.toml.example"))
	if err != nil {
		t.Fatal(err)
	}
	for name, v := range map[string]*int{
		"max_user_bytes": cfg.Limits.MaxUserBytes, "max_event_bytes": cfg.Limits.MaxEventBytes,
		"max_contact_bytes": cfg.Limits.MaxContactBytes, "max_calendars": cfg.Limits.MaxCalendars,
		"max_address_books": cfg.Limits.MaxAddressBooks, "max_collection_objects": cfg.Limits.MaxCollectionObjects,
		"max_inbox_items": cfg.Limits.MaxInboxItems, "max_contact_suggestions": cfg.Limits.MaxContactSuggestions,
		"max_dead_properties": cfg.Limits.MaxDeadProperties, "max_dead_property_bytes": cfg.Limits.MaxDeadPropertyBytes,
		"max_export_objects": cfg.Limits.MaxExportObjects, "max_export_bytes": cfg.Limits.MaxExportBytes,
	} {
		if v == nil {
			t.Errorf("config.toml.example does not set [limits] %s", name)
		}
	}
	if got := cfg.FileLimits(); got != quota.DefaultLimits() {
		t.Errorf("config.toml.example limits = %+v, want the defaults %+v", got, quota.DefaultLimits())
	}
}
