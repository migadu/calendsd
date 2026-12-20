package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/migadu/calendsd/internal/metrics"
)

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

// pprof is off the metrics listener, has no cmdline (argv, with any DSN or
// token passed as a flag), and binds loopback only (review-2026-12 O2).
func TestPprofIsLoopbackOnlyAndOffTheMetricsListener(t *testing.T) {
	get := func(h http.Handler, path string) int {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		return rec.Code
	}
	set := metrics.New("test")
	if code := get(metricsMux(set), "/metrics"); code != 200 {
		t.Errorf("/metrics = %d", code)
	}
	for _, path := range []string{"/debug/pprof/", "/debug/pprof/cmdline", "/debug/pprof/heap"} {
		if code := get(metricsMux(set), path); code != 404 {
			t.Errorf("metrics listener %s = %d, want 404", path, code)
		}
	}
	if code := get(pprofMux(), "/debug/pprof/heap"); code != 200 {
		t.Errorf("pprof heap = %d", code)
	}
	rec := httptest.NewRecorder()
	pprofMux().ServeHTTP(rec, httptest.NewRequest("GET", "/debug/pprof/cmdline", nil))
	if rec.Code == 200 || strings.Contains(rec.Body.String(), os.Args[0]) {
		t.Errorf("pprof cmdline = %d: %q", rec.Code, rec.Body.String())
	}

	for addr, ok := range map[string]bool{
		"": true, "127.0.0.1:6060": true, "[::1]:6060": true, "localhost:6060": true,
		":6060": false, "0.0.0.0:6060": false, "10.0.0.5:6060": false, "example.org:6060": false,
	} {
		if err := checkLoopback(addr); (err == nil) != ok {
			t.Errorf("checkLoopback(%q) = %v", addr, err)
		}
	}
}
