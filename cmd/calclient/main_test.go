package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// calendsd keys its login throttle on the last X-Forwarded-For entry, so what
// calclient sends there decides whose bucket a login lands in.
func TestProxyForwardsClientAddress(t *testing.T) {
	var gotXFF []string
	var gotHost, gotURI string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotXFF, gotHost, gotURI = r.Header.Values("X-Forwarded-For"), r.Host, r.RequestURI
	}))
	defer backend.Close()
	target, err := url.Parse(backend.URL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := newProxy(target)

	for _, tc := range []struct {
		name, remote, xff, want string
	}{
		// Behind the front proxy: its header is the client address; our own
		// loopback peer must not be appended after it.
		{"behind front proxy", "127.0.0.1:5000", "203.0.113.5", "203.0.113.5"},
		{"behind front proxy, IPv6 loopback", "[::1]:5000", "203.0.113.5", "203.0.113.5"},
		// Reached directly: the connection is the client, and a header the
		// client made up is dropped.
		{"direct", "198.51.100.7:5000", "", "198.51.100.7"},
		{"direct, spoofed header", "198.51.100.7:5000", "10.0.0.1", "198.51.100.7"},
		// A loopback peer without the header is not a client address:
		// sending none lets calendsd throttle by username alone.
		{"loopback, no header", "127.0.0.1:5000", "", ""},
	} {
		r := httptest.NewRequest("PROPFIND", "http://cal.example.com/calendars/a/?x=1", nil)
		r.RemoteAddr = tc.remote
		if tc.xff != "" {
			r.Header.Set("X-Forwarded-For", tc.xff)
		}
		gotXFF = nil
		proxy.ServeHTTP(httptest.NewRecorder(), r)
		if got := strings.Join(gotXFF, "|"); got != tc.want {
			t.Errorf("%s: X-Forwarded-For = %q, want %q", tc.name, gotXFF, tc.want)
		}
		if gotHost != "cal.example.com" || gotURI != "/calendars/a/?x=1" {
			t.Errorf("%s: proxied as host %q uri %q", tc.name, gotHost, gotURI)
		}
	}

	// A front proxy that adds its own line after the client's: one line goes
	// out, with the front proxy's entry last.
	r := httptest.NewRequest("GET", "http://cal.example.com/", nil)
	r.RemoteAddr = "127.0.0.1:5000"
	r.Header.Add("X-Forwarded-For", "10.9.9.9")
	r.Header.Add("X-Forwarded-For", "203.0.113.5")
	proxy.ServeHTTP(httptest.NewRecorder(), r)
	if len(gotXFF) != 1 || gotXFF[0] != "10.9.9.9, 203.0.113.5" {
		t.Errorf("two inbound lines: X-Forwarded-For = %q, want one joined line", gotXFF)
	}
}
