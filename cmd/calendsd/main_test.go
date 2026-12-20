package main

import "testing"

// Without a database calendsd refuses to start unless the unauthenticated
// in-memory server is asked for by name. Before, an empty DSN started it
// silently (review-2026-12 O1).
func TestStorageModeMustBeExplicit(t *testing.T) {
	for _, tc := range []struct {
		dsn      string
		inMemory bool
		ok       bool
	}{
		{"", false, false},
		{"", true, true},
		{"postgres:///calserver", false, true},
		{"postgres:///calserver", true, false},
	} {
		if err := checkStorageMode(tc.dsn, tc.inMemory); (err == nil) != tc.ok {
			t.Errorf("dsn %q, -in-memory %v: %v", tc.dsn, tc.inMemory, err)
		}
	}
}
