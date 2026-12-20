package server_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"

	"github.com/migadu/calendsd/internal/server"
	"github.com/migadu/calendsd/internal/storage/storagetest"
)

// A login named admin is an ordinary user unless admin_principals names it.
// principals/admin used to be a hard-coded superuser, so an admin entry in
// the passwd-file read and wrote everybody's data (review-2026-12 O3).
func TestAdminLoginIsOrdinaryUnlessConfigured(t *testing.T) {
	raw, err := bcrypt.GenerateFromPassword([]byte("pw"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	passwd := filepath.Join(t.TempDir(), "passwd")
	hash := "{BLF-CRYPT}" + string(raw)
	if err := os.WriteFile(passwd, []byte("admin:"+hash+"::::::\nalice:"+hash+"::::::\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	propfind := func(srv *httptest.Server, login, path string) (int, string) {
		t.Helper()
		req, err := http.NewRequest("PROPFIND", srv.URL+path, strings.NewReader(
			`<?xml version="1.0"?><d:propfind xmlns:d="DAV:"><d:prop><d:resourcetype/></d:prop></d:propfind>`))
		if err != nil {
			t.Fatal(err)
		}
		req.SetBasicAuth(login, "pw")
		req.Header.Set("Depth", "1")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(data)
	}

	for name, tc := range map[string]struct {
		admins []string
		reads  bool
	}{
		"default":    {nil, false},
		"configured": {[]string{"principals/admin"}, true},
	} {
		t.Run(name, func(t *testing.T) {
			db := storagetest.NewDB(t, "calserver_d_admin_"+name)
			srv := httptest.NewServer(server.Build(db, server.Config{
				BaseURI: "/", PasswdFile: passwd, AutoProvision: true, AdminPrincipals: tc.admins,
			}, "").Handler)
			defer srv.Close()
			if code, body := propfind(srv, "alice", "/calendars/alice/"); code != 207 {
				t.Fatalf("alice's own home = %d: %s", code, body)
			}
			code, body := propfind(srv, "admin", "/calendars/alice/")
			reads := code == 207 && strings.Contains(body, "/calendars/alice/calendar/")
			if reads != tc.reads {
				t.Errorf("admin reads alice's calendars = %v (%d), want %v:\n%.400s", reads, code, tc.reads, body)
			}
		})
	}
}
