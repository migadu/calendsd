package health

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// The calendsd probe asks /health, which pings the daemon's database pool:
// a daemon that answers but has lost its database, or answers 5xx, is
// unhealthy. Before, the OPTIONS probe graded any answer healthy
// (review-2026-12 O4).
func TestCheckServerUsesHealthEndpoint(t *testing.T) {
	for name, tc := range map[string]struct {
		health  int // 0: /health not served (404)
		options int
		want    string
	}{
		"database ok":             {200, 200, Healthy},
		"database unreachable":    {503, 200, Unhealthy},
		"health errors":           {500, 200, Unhealthy},
		"no /health, DAV answers": {0, 200, Healthy},
		"no /health, DAV 401":     {0, 401, Healthy},
		"no /health, DAV 500":     {0, 500, Unhealthy},
		"no /health, DAV 502":     {0, 502, Unhealthy},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/health" && tc.health != 0:
					w.WriteHeader(tc.health)
				case r.URL.Path == "/health":
					http.NotFound(w, r)
				case r.Method == http.MethodOptions:
					if tc.options < 300 {
						w.Header().Set("DAV", "1, 2, calendar-access")
					}
					w.WriteHeader(tc.options)
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			o := Options{Timeout: time.Second, HTTP: &http.Client{}, ServerURL: srv.URL + "/dav"}
			if r := checkServer(context.Background(), o); r.Status != tc.want {
				t.Errorf("probe = %s %q, want %s", r.Status, r.Message, tc.want)
			}
		})
	}
}
