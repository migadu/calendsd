package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/migadu/calendsd/internal/quota"
	"github.com/migadu/calendsd/internal/storage"
	"github.com/migadu/calendsd/internal/storage/storagetest"
)

// adminFixture is the console over a scratch database with two accounts.
// Postgres-only; skips when the dev Postgres isn't reachable.
func adminFixture(t *testing.T, name string) http.Handler {
	t.Helper()
	db := storagetest.NewDB(t, name)
	if _, err := db.ExecContext(t.Context(), `
INSERT INTO principals (uri, email, displayname) VALUES
  ('principals/alice@example.org', 'alice@example.org', 'Alice'),
  ('principals/bob@other.example', 'bob@other.example', 'Bob'),
  ('principals/Carol@Example.org', 'carol@example.org', 'Carol');
INSERT INTO addressbooks (principaluri, uri, displayname, synctoken)
  VALUES ('principals/alice@example.org', 'contacts', 'Contacts', 1);
INSERT INTO cards (addressbookid, carddata, uri, lastmodified, etag, size)
  VALUES (currval('addressbooks_id_seq'), 'BEGIN:VCARD', 'a.vcf', 0, 'e', 1000);`); err != nil {
		t.Fatal(err)
	}
	limits := quota.DefaultLimits()
	limits.MaxUserBytes = 5000
	a := &quotaAdmin{store: &storage.Quota{DB: db}, limits: limits, assets: http.Dir("web")}
	return a.handler()
}

// adminDo sends one request the way the console's page does (write is the
// headers its script adds to a change) and decodes the JSON answer.
func adminDo(t *testing.T, h http.Handler, method, target, body string, headers map[string]string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.Host = "127.0.0.1:8093"
	for k, v := range headers {
		if k == "Host" {
			req.Host = v
			continue
		}
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out map[string]any
	if strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") {
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("%s %s: answer is not JSON: %v\n%s", method, target, err, rec.Body.String())
		}
	}
	return rec.Code, out
}

var adminWrite = map[string]string{
	"Content-Type":      "application/json",
	"X-Calclient-Admin": "1",
	"Sec-Fetch-Site":    "same-origin",
	"X-Remote-User":     "operator",
}

func TestQuotaConsoleLookupAndOverrides(t *testing.T) {
	h := adminFixture(t, "calclient_admin_overrides")

	code, got := adminDo(t, h, "GET", "/admin/api/user?name=Alice@Example.org", "", nil)
	if code != http.StatusOK || got["usedBytes"] != float64(1000) || got["limitBytes"] != float64(5000) || got["limitSource"] != "default" {
		t.Fatalf("lookup = %d %v, want 1000 used of the 5000 default", code, got)
	}
	if code, _ := adminDo(t, h, "GET", "/admin/api/user?name=nobody@example.org", "", nil); code != http.StatusNotFound {
		t.Errorf("unknown account = %d, want 404", code)
	}
	if code, _ := adminDo(t, h, "GET", "/admin/api/user?name=", "", nil); code != http.StatusBadRequest {
		t.Errorf("empty name = %d, want 400", code)
	}

	// A domain override applies to the account; a user override beats it.
	if code, got := adminDo(t, h, "POST", "/admin/api/override", `{"scope":"domain","name":"Example.ORG","size":"2K"}`, adminWrite); code != http.StatusOK || got["maxBytes"] != float64(2048) {
		t.Fatalf("set domain = %d %v", code, got)
	}
	if _, got := adminDo(t, h, "GET", "/admin/api/user?name=alice@example.org", "", nil); got["limitBytes"] != float64(2048) || got["limitSource"] != "domain override" {
		t.Errorf("after the domain override: %v", got)
	}
	if code, got := adminDo(t, h, "POST", "/admin/api/override", `{"scope":"user","name":"alice@example.org","size":"0"}`, adminWrite); code != http.StatusOK {
		t.Fatalf("set user = %d %v", code, got)
	}
	if _, got := adminDo(t, h, "GET", "/admin/api/user?name=alice@example.org", "", nil); got["unlimited"] != true || got["limitSource"] != "user override" {
		t.Errorf("after the user override: %v", got)
	}
	_, got = adminDo(t, h, "GET", "/admin/api/overrides", "", nil)
	if list, _ := got["overrides"].([]any); len(list) != 2 || got["defaultBytes"] != float64(5000) {
		t.Errorf("overrides = %v, want the two set and the default", got)
	}

	// Removing again says there was none.
	for _, want := range []bool{true, false} {
		code, got := adminDo(t, h, "POST", "/admin/api/override", `{"scope":"user","name":"principals/alice@example.org","remove":true}`, adminWrite)
		if code != http.StatusOK || got["removed"] != want {
			t.Errorf("unset user = %d %v, want removed=%v", code, got, want)
		}
	}
	if _, got := adminDo(t, h, "GET", "/admin/api/user?name=alice@example.org", "", nil); got["limitSource"] != "domain override" {
		t.Errorf("after removing the user override: %v", got)
	}

	// An account stored with capitals is found as typed and as stored, set
	// under its stored name, and removed by it.
	if code, got := adminDo(t, h, "GET", "/admin/api/user?name=Carol@Example.org", "", nil); code != http.StatusOK || got["principal"] != "principals/Carol@Example.org" {
		t.Errorf("mixed-case lookup = %d %v", code, got)
	}
	if code, got := adminDo(t, h, "POST", "/admin/api/override", `{"scope":"user","name":"Carol@Example.org","size":"1M"}`, adminWrite); code != http.StatusOK || got["name"] != "principals/Carol@Example.org" {
		t.Errorf("mixed-case set = %d %v", code, got)
	}
	if code, got := adminDo(t, h, "POST", "/admin/api/override", `{"scope":"user","name":"principals/Carol@Example.org","remove":true}`, adminWrite); code != http.StatusOK || got["removed"] != true {
		t.Errorf("mixed-case remove = %d %v", code, got)
	}

	_, got = adminDo(t, h, "GET", "/admin/api/top?n=5", "", nil)
	users, _ := got["users"].([]any)
	if len(users) != 1 || users[0].(map[string]any)["principal"] != "principals/alice@example.org" {
		t.Errorf("top = %v, want alice alone", got)
	}
}

func TestQuotaConsoleRefusesBadOverrides(t *testing.T) {
	h := adminFixture(t, "calclient_admin_bad")
	for _, tc := range []struct {
		name, body string
		want       int
	}{
		{"unknown account", `{"scope":"user","name":"nobody@example.org","size":"1M"}`, http.StatusNotFound},
		{"no account", `{"scope":"user","name":"","size":"1M"}`, http.StatusBadRequest},
		{"path in account", `{"scope":"user","name":"a/b","size":"1M"}`, http.StatusBadRequest},
		{"address as domain", `{"scope":"domain","name":"alice@example.org","size":"1M"}`, http.StatusBadRequest},
		{"domain without dot", `{"scope":"domain","name":"localhost","size":"1M"}`, http.StatusBadRequest},
		{"unknown scope", `{"scope":"all","name":"example.org","size":"1M"}`, http.StatusBadRequest},
		{"bad size", `{"scope":"domain","name":"example.org","size":"lots"}`, http.StatusBadRequest},
		{"no size", `{"scope":"domain","name":"example.org","size":""}`, http.StatusBadRequest},
		{"blank size", `{"scope":"domain","name":"example.org","size":" "}`, http.StatusBadRequest},
		{"negative size", `{"scope":"domain","name":"example.org","size":"-1"}`, http.StatusBadRequest},
		{"not JSON", `scope=domain`, http.StatusBadRequest},
	} {
		if code, got := adminDo(t, h, "POST", "/admin/api/override", tc.body, adminWrite); code != tc.want {
			t.Errorf("%s = %d %v, want %d", tc.name, code, got, tc.want)
		}
	}
	// An empty size once meant "remove": it must not.
	if code, _ := adminDo(t, h, "POST", "/admin/api/override", `{"scope":"domain","name":"example.org","size":"1M"}`, adminWrite); code != http.StatusOK {
		t.Fatalf("set domain = %d", code)
	}
	adminDo(t, h, "POST", "/admin/api/override", `{"scope":"domain","name":"example.org","size":" "}`, adminWrite)
	// Removal takes the stored name as it is: nothing to remove is said so,
	// and no name is an error of the request, not of the database.
	if code, got := adminDo(t, h, "POST", "/admin/api/override", `{"scope":"domain","name":"Example.ORG","remove":true}`, adminWrite); code != http.StatusOK || got["removed"] != false {
		t.Errorf("remove under another spelling = %d %v, want removed=false", code, got)
	}
	if code, _ := adminDo(t, h, "POST", "/admin/api/override", `{"scope":"user","name":"","remove":true}`, adminWrite); code != http.StatusBadRequest {
		t.Errorf("remove without a name = %d, want 400", code)
	}
	if _, got := adminDo(t, h, "GET", "/admin/api/overrides", "", nil); len(got["overrides"].([]any)) != 1 {
		t.Errorf("overrides after the refused requests = %v, want the one set", got)
	}
}

// The browser sends the site's Basic Auth with a request another site makes
// it send, so a change must prove it came from the console's own page.
func TestQuotaConsoleRefusesCrossSiteWrites(t *testing.T) {
	h := adminFixture(t, "calclient_admin_csrf")
	body := `{"scope":"domain","name":"example.org","size":"0"}`
	with := func(change func(map[string]string)) map[string]string {
		m := map[string]string{}
		for k, v := range adminWrite {
			m[k] = v
		}
		change(m)
		return m
	}
	for name, headers := range map[string]map[string]string{
		"no custom header": with(func(m map[string]string) { delete(m, "X-Calclient-Admin") }),
		"form content type": with(func(m map[string]string) {
			m["Content-Type"] = "text/plain"
		}),
		"cross-site":   with(func(m map[string]string) { m["Sec-Fetch-Site"] = "cross-site" }),
		"same-site":    with(func(m map[string]string) { m["Sec-Fetch-Site"] = "same-site" }),
		"other origin": with(func(m map[string]string) { m["Origin"] = "https://evil.example" }),
	} {
		if code, _ := adminDo(t, h, "POST", "/admin/api/override", body, headers); code != http.StatusForbidden {
			t.Errorf("%s = %d, want 403", name, code)
		}
	}
	// The page's own request, with the Origin a browser adds to it: opened
	// directly, and through the front, which names the site it serves.
	for name, headers := range map[string]map[string]string{
		"direct": with(func(m map[string]string) { m["Origin"] = "http://127.0.0.1:8093" }),
		"through the front": with(func(m map[string]string) {
			m["Origin"] = "https://calendar.example.org"
			m["X-Forwarded-Host"] = "calendar.example.org"
		}),
	} {
		if code, got := adminDo(t, h, "POST", "/admin/api/override", body, headers); code != http.StatusOK {
			t.Errorf("own request, %s = %d %v, want 200", name, code, got)
		}
	}
	// Through the front from another site's page.
	other := with(func(m map[string]string) {
		m["Origin"] = "https://evil.example"
		m["X-Forwarded-Host"] = "calendar.example.org"
		delete(m, "Sec-Fetch-Site")
	})
	if code, _ := adminDo(t, h, "POST", "/admin/api/override", body, other); code != http.StatusForbidden {
		t.Errorf("another site through the front = %d, want 403", code)
	}
	// Another site may not make the browser read the API either: the
	// largest-accounts listing is a scan of every object.
	for site, want := range map[string]int{"cross-site": http.StatusForbidden, "same-site": http.StatusForbidden, "same-origin": http.StatusOK, "": http.StatusOK} {
		headers := map[string]string{}
		if site != "" {
			headers["Sec-Fetch-Site"] = site
		}
		if code, _ := adminDo(t, h, "GET", "/admin/api/top?n=5", "", headers); code != want {
			t.Errorf("read with Sec-Fetch-Site %q = %d, want %d", site, code, want)
		}
	}
	// Changing by GET is not a route.
	if code, _ := adminDo(t, h, "GET", "/admin/api/override?scope=domain&name=example.org&size=0", "", nil); code == http.StatusOK {
		t.Errorf("GET on the write route = %d", code)
	}
}

// A page that points a name of its own at 127.0.0.1 is same-origin with the
// listener in every header; only the name gives it away.
func TestQuotaConsoleRefusesOtherHostNames(t *testing.T) {
	h := adminFixture(t, "calclient_admin_host")
	rebound := map[string]string{"Host": "evil.example:8093", "Origin": "http://evil.example:8093"}
	for k, v := range adminWrite {
		rebound[k] = v
	}
	if code, _ := adminDo(t, h, "GET", "/admin/api/overrides", "", map[string]string{"Host": "evil.example:8093"}); code != http.StatusMisdirectedRequest {
		t.Errorf("read under another name = %d, want 421", code)
	}
	if code, _ := adminDo(t, h, "POST", "/admin/api/override", `{"scope":"domain","name":"example.org","size":"0"}`, rebound); code != http.StatusMisdirectedRequest {
		t.Errorf("write under another name = %d, want 421", code)
	}
	for host, want := range map[string]bool{
		"127.0.0.1:8093": true, "127.0.0.1": true, "localhost:8093": true, "LOCALHOST": true, "[::1]:8093": true, "[::1]": true,
		"evil.example": false, "127.0.0.1.evil.example:8093": false, "localhost.evil.example": false, "192.0.2.1:8093": false, "": false,
	} {
		if got := loopbackHost(host); got != want {
			t.Errorf("loopbackHost(%q) = %v, want %v", host, got, want)
		}
	}
}

func TestQuotaConsoleServesItsPage(t *testing.T) {
	h := adminFixture(t, "calclient_admin_page")
	for _, path := range []string{"/admin/", "/admin/admin.js", "/shared/dom.js"} {
		req := httptest.NewRequest("GET", path, nil)
		req.Host = "localhost:8093"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("GET %s = %d, want 200", path, rec.Code)
		}
		if rec.Header().Get("Content-Security-Policy") == "" || rec.Header().Get("X-Frame-Options") != "DENY" {
			t.Errorf("GET %s: missing the console's headers: %v", path, rec.Header())
		}
	}
}

func TestCheckAdminAddr(t *testing.T) {
	for addr, ok := range map[string]bool{
		"127.0.0.1:8093":   true,
		"[::1]:8093":       true,
		"localhost:8093":   true,
		"0.0.0.0:8093":     false,
		":8093":            false,
		"192.0.2.10:8093":  false,
		"[2001:db8::1]:80": false,
		"example.org:8093": false,
		"127.0.0.1":        false,
	} {
		if err := checkAdminAddr(addr); (err == nil) != ok {
			t.Errorf("checkAdminAddr(%q) = %v, want ok=%v", addr, err, ok)
		}
	}
}
