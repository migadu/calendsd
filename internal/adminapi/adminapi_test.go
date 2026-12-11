package adminapi_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/migadu/calendsd/internal/adminapi"
	"github.com/migadu/calendsd/internal/metrics"
	"github.com/migadu/calendsd/internal/storage"
)

const testKey = "s3cret-token"

// fakeStore is an in-memory Store: accounts by username, tombstoned or not.
type fakeStore struct {
	accounts  map[string]*storage.AccountDetail
	scheduled []string // "username days reason" per ScheduleDelete
	failWith  error    // returned by every call when set
}

func newFakeStore(usernames ...string) *fakeStore {
	f := &fakeStore{accounts: map[string]*storage.AccountDetail{}}
	for _, u := range usernames {
		f.accounts[u] = &storage.AccountDetail{
			Account: storage.Account{Username: u, Principal: "principals/" + u},
			Exists:  true, Calendars: 2, AddressBooks: 1,
		}
	}
	return f
}

func (f *fakeStore) ScheduleDelete(_ context.Context, username string, days int, reason string) error {
	if f.failWith != nil {
		return f.failWith
	}
	a, ok := f.accounts[username]
	if !ok {
		return fmt.Errorf("no principal: %w", storage.ErrNoPrincipal)
	}
	f.scheduled = append(f.scheduled, fmt.Sprintf("%s %d %s", username, days, reason))
	a.Deleted, a.Reason = true, reason
	a.DeletedAt = time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	a.PurgeAfter = a.DeletedAt.AddDate(0, 0, days)
	return nil
}

func (f *fakeStore) CancelDelete(_ context.Context, username string) error {
	if f.failWith != nil {
		return f.failWith
	}
	a, ok := f.accounts[username]
	if !ok || !a.Deleted {
		return fmt.Errorf("%q: %w", username, storage.ErrNotScheduled)
	}
	a.Deleted = false
	return nil
}

func (f *fakeStore) DeleteUserCascade(_ context.Context, username string) error {
	if f.failWith != nil {
		return f.failWith
	}
	if _, ok := f.accounts[username]; !ok {
		return fmt.Errorf("no principal: %w", storage.ErrNoPrincipal)
	}
	delete(f.accounts, username)
	return nil
}

func (f *fakeStore) AccountStatus(_ context.Context, username string) (*storage.AccountDetail, error) {
	if f.failWith != nil {
		return nil, f.failWith
	}
	if a, ok := f.accounts[username]; ok {
		return a, nil
	}
	return &storage.AccountDetail{Account: storage.Account{Username: username}}, nil
}

func (f *fakeStore) Accounts(_ context.Context, flt storage.AccountFilter, limit, offset int) ([]storage.Account, int, error) {
	if f.failWith != nil {
		return nil, 0, f.failWith
	}
	if flt.Status != "" && flt.Status != "active" && flt.Status != "deleted" {
		return nil, 0, fmt.Errorf("status: %w", storage.ErrInvalidFilter)
	}
	// One synthetic row that echoes the arguments, so the test can see what
	// the handler passed down.
	after := ""
	if flt.After != "" {
		after = " after=" + flt.After
	}
	return []storage.Account{{
		Username: fmt.Sprintf("status=%s domain=%s limit=%d offset=%d", flt.Status, flt.Domain, limit, offset) + after,
	}}, 42, nil
}

func (f *fakeStore) Ping(context.Context) error { return f.failWith }

func newAPI(t *testing.T, store adminapi.Store, o adminapi.Options) http.Handler {
	t.Helper()
	if o.APIKey == "" {
		o.APIKey = testKey
	}
	if o.RetentionDays == 0 {
		o.RetentionDays = 14
	}
	h, err := adminapi.New(store, o)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// call sends one request as a loopback client with the right token, unless
// edit changes it, and returns the status and the decoded JSON body.
func call(t *testing.T, h http.Handler, method, target string, edit func(*http.Request)) (int, map[string]any) {
	t.Helper()
	r := httptest.NewRequest(method, target, nil)
	r.RemoteAddr = "127.0.0.1:50000"
	r.Header.Set("Authorization", "Bearer "+testKey)
	if edit != nil {
		edit(r)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	body := map[string]any{}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("%s %s: body is not a JSON object: %q", method, target, w.Body.String())
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("%s %s: Content-Type = %q", method, target, ct)
	}
	return w.Code, body
}

func TestNewRejectsBadOptions(t *testing.T) {
	for name, o := range map[string]adminapi.Options{
		"no key":       {RetentionDays: 14},
		"no retention": {APIKey: testKey},
		"bad host":     {APIKey: testKey, RetentionDays: 14, AllowedHosts: []string{"web.example.org"}},
	} {
		if _, err := adminapi.New(newFakeStore(), o); err == nil {
			t.Errorf("%s: New accepted %+v", name, o)
		}
	}
}

func TestTokenCheck(t *testing.T) {
	h := newAPI(t, newFakeStore("amy@example.org"), adminapi.Options{})
	for name, auth := range map[string]string{
		"missing":      "",
		"wrong":        "Bearer nope",
		"prefix of it": "Bearer " + testKey[:5],
		"basic":        "Basic " + testKey,
		"no scheme":    testKey,
	} {
		code, body := call(t, h, "GET", "/admin/accounts/amy@example.org", func(r *http.Request) {
			r.Header.Del("Authorization")
			if auth != "" {
				r.Header.Set("Authorization", auth)
			}
		})
		if code != http.StatusUnauthorized || body["error"] == nil {
			t.Errorf("%s: got %d %v, want 401", name, code, body)
		}
	}
	// An unknown path is still 401 without the token, and 404 with it.
	if code, _ := call(t, h, "GET", "/nope", func(r *http.Request) { r.Header.Del("Authorization") }); code != http.StatusUnauthorized {
		t.Errorf("unknown path without a token = %d, want 401", code)
	}
	if code, _ := call(t, h, "GET", "/nope", nil); code != http.StatusNotFound {
		t.Errorf("unknown path with a token = %d, want 404", code)
	}
	// The mux would answer these itself (a redirect, a 405); the checks come
	// first.
	for _, c := range []struct{ method, target string }{
		{"GET", "//admin/accounts"}, {"GET", "/admin/../admin/accounts"}, {"PUT", "/admin/accounts/amy@example.org"},
	} {
		r := httptest.NewRequest(c.method, "/", nil)
		r.URL.Path = c.target
		r.RemoteAddr = "127.0.0.1:50000"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusUnauthorized {
			t.Errorf("%s %s without a token = %d, want 401", c.method, c.target, w.Code)
		}
	}
}

func TestHostCheck(t *testing.T) {
	from := func(addr string) func(*http.Request) {
		return func(r *http.Request) { r.RemoteAddr = addr }
	}
	// Empty list: loopback only, and a forwarding header changes nothing.
	h := newAPI(t, newFakeStore(), adminapi.Options{})
	for addr, want := range map[string]int{
		"127.0.0.1:1":   http.StatusOK,
		"[::1]:1":       http.StatusOK,
		"10.10.2.150:1": http.StatusForbidden,
		"garbage":       http.StatusForbidden,
	} {
		if code, _ := call(t, h, "GET", "/admin/health", from(addr)); code != want {
			t.Errorf("loopback-only, from %s: got %d, want %d", addr, code, want)
		}
	}
	code, _ := call(t, h, "GET", "/admin/health", func(r *http.Request) {
		r.RemoteAddr = "10.10.2.150:1"
		r.Header.Set("X-Forwarded-For", "127.0.0.1")
	})
	if code != http.StatusForbidden {
		t.Errorf("X-Forwarded-For was honoured: got %d", code)
	}

	// A list replaces the loopback default; addresses and prefixes both work.
	h = newAPI(t, newFakeStore(), adminapi.Options{AllowedHosts: []string{"10.10.2.150", "192.168.7.0/24", "fd00::/8"}})
	for addr, want := range map[string]int{
		"10.10.2.150:1":            http.StatusOK,
		"[::ffff:10.10.2.150]:1":   http.StatusOK,
		"10.10.2.151:1":            http.StatusForbidden,
		"192.168.7.9:1":            http.StatusOK,
		"192.168.8.9:1":            http.StatusForbidden,
		"[fd00::1]:1":              http.StatusOK,
		"127.0.0.1:1":              http.StatusForbidden,
		"[fe80::1%25eth0]:1":       http.StatusForbidden,
		"[2001:db8::1]:1":          http.StatusForbidden,
		"[::ffff:192.168.8.9]:443": http.StatusForbidden,
	} {
		if code, _ := call(t, h, "GET", "/admin/health", from(addr)); code != want {
			t.Errorf("with a list, from %s: got %d, want %d", addr, code, want)
		}
	}
	// The address is checked before the token: a wrong token from a
	// disallowed address is 403, not 401.
	code, _ = call(t, h, "GET", "/admin/health", func(r *http.Request) {
		r.RemoteAddr = "10.9.9.9:1"
		r.Header.Set("Authorization", "Bearer nope")
	})
	if code != http.StatusForbidden {
		t.Errorf("disallowed address with a wrong token = %d, want 403", code)
	}
}

func TestExistsAndGet(t *testing.T) {
	store := newFakeStore("amy@example.org")
	h := newAPI(t, store, adminapi.Options{})

	code, body := call(t, h, "GET", "/admin/accounts/amy@example.org/exists", nil)
	if code != 200 || body["exists"] != true || body["deleted"] != false {
		t.Errorf("exists = %d %v", code, body)
	}
	// Never 404, and the address is matched as calserver stores it: lowercase.
	code, body = call(t, h, "GET", "/admin/accounts/nobody@example.org/exists", nil)
	if code != 200 || body["exists"] != false || body["deleted"] != false {
		t.Errorf("exists for an unknown account = %d %v", code, body)
	}
	code, body = call(t, h, "GET", "/admin/accounts/AMY%40Example.ORG/exists", nil)
	if code != 200 || body["exists"] != true {
		t.Errorf("exists with a percent-encoded, mixed-case address = %d %v", code, body)
	}

	code, body = call(t, h, "GET", "/admin/accounts/amy@example.org", nil)
	if code != 200 || body["email"] != "amy@example.org" || body["principal"] != "principals/amy@example.org" ||
		body["deleted"] != false || body["deleted_at"] != nil || body["purge_after"] != nil ||
		body["calendars"] != float64(2) || body["address_books"] != float64(1) {
		t.Errorf("get = %d %v", code, body)
	}
	if code, _ := call(t, h, "GET", "/admin/accounts/nobody@example.org", nil); code != http.StatusNotFound {
		t.Errorf("get of an unknown account = %d, want 404", code)
	}
	// An account an operator created in mixed case is reachable as spelled.
	store.accounts["Bob@Example.org"] = &storage.AccountDetail{
		Account: storage.Account{Username: "Bob@Example.org", Principal: "principals/Bob@Example.org"}, Exists: true,
	}
	code, body = call(t, h, "GET", "/admin/accounts/Bob@Example.org", nil)
	if code != 200 || body["email"] != "Bob@Example.org" {
		t.Errorf("get of a mixed-case account = %d %v", code, body)
	}
	// A slash, even encoded, is not part of any username.
	for _, target := range []string{"/admin/accounts/a%2Fb", "/admin/accounts/a%2Fb/exists", "/admin/accounts/a%0Ab"} {
		if code, _ := call(t, h, "GET", target, nil); code != http.StatusBadRequest {
			t.Errorf("GET %s = %d, want 400", target, code)
		}
	}
}

func TestSoftDeleteRestorePurge(t *testing.T) {
	store := newFakeStore("amy@example.org")
	h := newAPI(t, store, adminapi.Options{RetentionDays: 14})

	code, body := call(t, h, "DELETE", "/admin/accounts/amy@example.org", nil)
	if code != 200 || body["purge_after"] != "2026-12-01T12:00:00Z" {
		t.Fatalf("soft delete = %d %v", code, body)
	}
	if got := store.scheduled; len(got) != 1 || got[0] != "amy@example.org 14 " {
		t.Fatalf("ScheduleDelete calls = %q, want the configured 14 days", got)
	}
	code, body = call(t, h, "GET", "/admin/accounts/amy@example.org", nil)
	if code != 200 || body["deleted"] != true || body["deleted_at"] != "2026-11-17T12:00:00Z" {
		t.Errorf("get after soft delete = %d %v", code, body)
	}

	// Again, with a window and a reason: 200, the window is renewed.
	code, body = call(t, h, "DELETE", "/admin/accounts/amy@example.org?days=3&reason=mailbox+deleted", nil)
	if code != 200 || body["purge_after"] != "2026-11-20T12:00:00Z" {
		t.Errorf("repeated soft delete = %d %v", code, body)
	}
	if got := store.scheduled[len(store.scheduled)-1]; got != "amy@example.org 3 mailbox deleted" {
		t.Errorf("ScheduleDelete got %q", got)
	}

	for _, q := range []string{"days=0", "days=-1", "days=x", "days=99999", "purge=maybe", "reason=" + strings.Repeat("x", 201)} {
		if code, _ := call(t, h, "DELETE", "/admin/accounts/amy@example.org?"+q, nil); code != http.StatusBadRequest {
			t.Errorf("DELETE ?%s = %d, want 400", q, code)
		}
	}
	if code, _ := call(t, h, "DELETE", "/admin/accounts/nobody@example.org", nil); code != http.StatusNotFound {
		t.Errorf("soft delete of an unknown account = %d, want 404", code)
	}

	if code, _ := call(t, h, "POST", "/admin/accounts/amy@example.org/restore", nil); code != 200 {
		t.Fatalf("restore = %d", code)
	}
	if store.accounts["amy@example.org"].Deleted {
		t.Fatal("restore left the account deleted")
	}
	if code, _ := call(t, h, "POST", "/admin/accounts/amy@example.org/restore", nil); code != http.StatusConflict {
		t.Errorf("restore of an account that is not deleted = %d, want 409", code)
	}
	if code, _ := call(t, h, "POST", "/admin/accounts/nobody@example.org/restore", nil); code != http.StatusNotFound {
		t.Errorf("restore of an unknown account = %d, want 404", code)
	}

	if code, _ := call(t, h, "DELETE", "/admin/accounts/amy@example.org?purge=true", nil); code != 200 {
		t.Fatalf("purge = %d", code)
	}
	if _, ok := store.accounts["amy@example.org"]; ok {
		t.Fatal("purge left the account")
	}
	if code, _ := call(t, h, "DELETE", "/admin/accounts/amy@example.org?purge=true", nil); code != http.StatusNotFound {
		t.Errorf("second purge = %d, want 404", code)
	}
}

func TestList(t *testing.T) {
	h := newAPI(t, newFakeStore(), adminapi.Options{})
	first := func(body map[string]any) string {
		return body["accounts"].([]any)[0].(map[string]any)["email"].(string)
	}
	for target, want := range map[string]string{
		"/admin/accounts": "status= domain= limit=100 offset=0",
		"/admin/accounts?status=deleted&limit=5&offset=10":    "status=deleted domain= limit=5 offset=10",
		"/admin/domains/example.org/accounts?status=active":   "status=active domain=example.org limit=100 offset=0",
		"/admin/accounts?status=active&after=b%40one.example": "status=active domain= limit=100 offset=0 after=b@one.example",
	} {
		code, body := call(t, h, "GET", target, nil)
		if code != 200 || body["total"] != float64(42) || first(body) != want {
			t.Errorf("GET %s = %d %v, want %q", target, code, body, want)
		}
	}
	for _, q := range []string{"status=bogus", "limit=0", "limit=1001", "limit=x", "offset=-1",
		"after=a%40one.example&offset=5", "after=" + strings.Repeat("a", 321)} {
		if code, _ := call(t, h, "GET", "/admin/accounts?"+q, nil); code != http.StatusBadRequest {
			t.Errorf("GET /admin/accounts?%s = %d, want 400", q, code)
		}
	}
}

func TestStorageFailureIsGeneric(t *testing.T) {
	store := newFakeStore("amy@example.org")
	h := newAPI(t, store, adminapi.Options{})
	store.failWith = errors.New("pq: connection to 10.0.0.5 refused")
	for _, c := range []struct{ method, target string }{
		{"GET", "/admin/accounts/amy@example.org"},
		{"GET", "/admin/accounts/amy@example.org/exists"},
		{"GET", "/admin/accounts"},
		{"DELETE", "/admin/accounts/amy@example.org"},
		{"DELETE", "/admin/accounts/amy@example.org?purge=true"},
		{"POST", "/admin/accounts/amy@example.org/restore"},
	} {
		code, body := call(t, h, c.method, c.target, nil)
		if code != http.StatusInternalServerError || body["error"] != "internal error" {
			t.Errorf("%s %s = %d %v, want a generic 500", c.method, c.target, code, body)
		}
	}
	if code, _ := call(t, h, "GET", "/admin/health", nil); code != http.StatusServiceUnavailable {
		t.Errorf("health with the database down = %d, want 503", code)
	}
}

func TestRequestMetric(t *testing.T) {
	set := metrics.New("test")
	h := newAPI(t, newFakeStore("amy@example.org"), adminapi.Options{Metrics: set})
	call(t, h, "GET", "/admin/accounts/amy@example.org", nil)
	call(t, h, "GET", "/admin/accounts/nobody@example.org", nil)
	call(t, h, "DELETE", "/admin/accounts/amy@example.org", func(r *http.Request) { r.Header.Del("Authorization") })
	want := `# HELP calserver_admin_api_requests_total Admin API requests (accounts and sharing policy) by endpoint and status class; 4xx on auth means a caller with a wrong token or address.
# TYPE calserver_admin_api_requests_total counter
calserver_admin_api_requests_total{endpoint="delete",status="4xx"} 1
calserver_admin_api_requests_total{endpoint="get",status="2xx"} 1
calserver_admin_api_requests_total{endpoint="get",status="4xx"} 1
`
	if err := testutil.GatherAndCompare(set.Registry(), strings.NewReader(want), "calserver_admin_api_requests_total"); err != nil {
		t.Error(err)
	}
}
