package adminapi_test

// The account API against the real storage and a real DAV server: what the
// control panel's worker relies on, end to end. Postgres-only; skips when the
// dev Postgres is not reachable.

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/migadu/calendsd/internal/adminapi"
	"github.com/migadu/calendsd/internal/auth"
	"github.com/migadu/calendsd/internal/server"
	"github.com/migadu/calendsd/internal/storage"
	"github.com/migadu/calendsd/internal/storage/storagetest"
)

func TestSoftDeleteBlocksLoginUntilRestored(t *testing.T) {
	db := storagetest.NewDB(t, "calserver_d_adminapi_e2e")
	writes := &storage.AdminWrites{DB: db}
	const user, pass = "amy@example.org", "correct horse"
	if err := writes.CreateUser(t.Context(), user, auth.DigestA1(user, server.DefaultRealm, pass), user, "Amy"); err != nil {
		t.Fatal(err)
	}
	dav := httptest.NewServer(server.Build(db, server.Config{BaseURI: "/"}, "").Handler)
	defer dav.Close()
	api := newAPI(t, writes, adminapi.Options{RetentionDays: 14})

	login := func() int {
		t.Helper()
		req, err := http.NewRequest("PROPFIND", dav.URL+"/principals/"+user+"/", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.SetBasicAuth(user, pass)
		req.Header.Set("Depth", "0")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	status := func() (exists, deleted bool) {
		t.Helper()
		code, body := call(t, api, "GET", "/admin/accounts/"+user+"/exists", nil)
		if code != http.StatusOK {
			t.Fatalf("exists = %d %v", code, body)
		}
		return body["exists"] == true, body["deleted"] == true
	}

	if got := login(); got != http.StatusMultiStatus {
		t.Fatalf("login before any delete = %d, want 207", got)
	}

	code, body := call(t, api, "DELETE", "/admin/accounts/"+user+"?reason=mailbox+deleted", nil)
	if code != http.StatusOK || body["purge_after"] == nil {
		t.Fatalf("soft delete = %d %v", code, body)
	}
	if exists, deleted := status(); !exists || !deleted {
		t.Fatalf("after soft delete: exists=%v deleted=%v", exists, deleted)
	}
	if got := login(); got != http.StatusForbidden {
		t.Fatalf("login of a soft-deleted account = %d, want 403", got)
	}

	if code, body := call(t, api, "POST", "/admin/accounts/"+user+"/restore", nil); code != http.StatusOK {
		t.Fatalf("restore = %d %v", code, body)
	}
	if got := login(); got != http.StatusMultiStatus {
		t.Fatalf("login after restore = %d, want 207", got)
	}

	// Purge a soft-deleted account: the principal and the tombstone both go,
	// so the name is free again.
	if code, _ := call(t, api, "DELETE", "/admin/accounts/"+user, nil); code != http.StatusOK {
		t.Fatalf("second soft delete = %d", code)
	}
	if code, body := call(t, api, "DELETE", "/admin/accounts/"+user+"?purge=true", nil); code != http.StatusOK {
		t.Fatalf("purge = %d %v", code, body)
	}
	if exists, deleted := status(); exists || deleted {
		t.Fatalf("after purge: exists=%v deleted=%v, want neither", exists, deleted)
	}
	if got := login(); got != http.StatusUnauthorized {
		t.Fatalf("login after purge = %d, want 401", got)
	}
	var left int
	if err := db.QueryRow(`SELECT
  (SELECT count(*) FROM principals WHERE uri LIKE 'principals/' || $1 || '%') +
  (SELECT count(*) FROM users WHERE username = $1) +
  (SELECT count(*) FROM deleted_principals WHERE username = $1)`, user).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != 0 {
		t.Fatalf("purge left %d row(s) of the account behind", left)
	}
}
