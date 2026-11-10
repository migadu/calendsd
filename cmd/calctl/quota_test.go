package main

import (
	"flag"
	"slices"
	"testing"
)

// The quota subcommands take their positionals wherever they stand among
// the flags: `quota set alice 200M --db ...` and `quota set --domain
// example.org 1G --db ...` both have to be read, and flag parsing alone
// stops at the first positional.
func TestQuotaArgumentsInAnyOrder(t *testing.T) {
	for _, tc := range []struct {
		args       []string
		positional []string
		domain, db string
	}{
		{nil, nil, "", ""},
		{[]string{"alice", "200M"}, []string{"alice", "200M"}, "", ""},
		{[]string{"alice", "200M", "--db", "postgres:///x"}, []string{"alice", "200M"}, "", "postgres:///x"},
		{[]string{"--db", "postgres:///x", "alice", "200M"}, []string{"alice", "200M"}, "", "postgres:///x"},
		{[]string{"alice", "--db=postgres:///x", "200M"}, []string{"alice", "200M"}, "", "postgres:///x"},
		{[]string{"--domain", "example.org", "1G"}, []string{"1G"}, "example.org", ""},
		{[]string{"--domain", "example.org", "1G", "--db", "postgres:///x"}, []string{"1G"}, "example.org", "postgres:///x"},
		{[]string{"1G", "-domain=example.org"}, []string{"1G"}, "example.org", ""},
	} {
		flags := flag.NewFlagSet("quota set", flag.ContinueOnError)
		domain := flags.String("domain", "", "")
		db := dbFlag(flags)
		positional := parseInterleaved(flags, tc.args)
		if !slices.Equal(positional, tc.positional) || *domain != tc.domain || *db != tc.db {
			t.Errorf("parseInterleaved(%q) = %q, domain %q, db %q; want %q, %q, %q",
				tc.args, positional, *domain, *db, tc.positional, tc.domain, tc.db)
		}
	}

	scope, name, _ := quotaTarget("alice@example.org", "")
	if scope != "user" || name != "principals/alice@example.org" {
		t.Errorf("target of a user = %q %q", scope, name)
	}
	scope, name, _ = quotaTarget("", "Example.org")
	if scope != "domain" || name != "Example.org" {
		t.Errorf("target of a domain = %q %q", scope, name)
	}
	if got := ofLimit(100); got != " of 100" {
		t.Errorf("ofLimit(100) = %q", got)
	}
	if got := ofLimit(0); got != "" {
		t.Errorf("ofLimit(0) = %q, want nothing for no limit", got)
	}
}
