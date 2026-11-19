package server_test

// Which account a login works in, through the whole server: the passwd-file
// backend, the provisioner and the database. Postgres-only; skips when the
// dev Postgres is not reachable.

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"

	"github.com/migadu/calendsd/internal/server"
	"github.com/migadu/calendsd/internal/storage"
	"github.com/migadu/calendsd/internal/storage/storagetest"
)

func TestLoginIdentityWorksInItsMailboxAccount(t *testing.T) {
	db := storagetest.NewDB(t, "calserver_d_login_account")
	raw, err := bcrypt.GenerateFromPassword([]byte("pw"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	hash := "{BLF-CRYPT}" + string(raw)
	passwd := filepath.Join(t.TempDir(), "passwd")
	lines := "" +
		"amy@example.com:" + hash + "::::::director_tag=sora\n" +
		"amy.new@example.com:" + hash + "::::::destuser=amy@example.com director_tag=sora\n" +
		"amy.old@example.com:" + hash + "::::::destuser=amy@example.com director_tag=sora\n" +
		"amy@example.com@tok:" + hash + "::::::destuser=amy@example.com director_tag=sora\n"
	if err := os.WriteFile(passwd, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	// amy.old had an account of its own before identity logins led to the
	// mailbox's; so did the master login.
	writes := &storage.AdminWrites{DB: db}
	for _, u := range []string{"amy.old@example.com", "amy@example.com@tok"} {
		if err := writes.CreateUser(t.Context(), u, storage.BlockedDigestA1(), u, ""); err != nil {
			t.Fatal(err)
		}
	}

	srv := httptest.NewServer(server.Build(db, server.Config{
		BaseURI: "/", PasswdFile: passwd, AutoProvision: true,
	}, "").Handler)
	defer srv.Close()

	// whoami returns the principal the server takes login for, as it reports
	// it in DAV:current-user-principal.
	whoami := func(login string) string {
		t.Helper()
		body := `<?xml version="1.0"?><d:propfind xmlns:d="DAV:"><d:prop><d:current-user-principal/></d:prop></d:propfind>`
		req, err := http.NewRequest("PROPFIND", srv.URL+"/", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.SetBasicAuth(login, "pw")
		req.Header.Set("Depth", "0")
		req.Header.Set("Content-Type", "application/xml")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusMultiStatus {
			t.Fatalf("PROPFIND / as %s = %d: %s", login, resp.StatusCode, data)
		}
		m := regexp.MustCompile(`current-user-principal>\s*<[^>]*href[^>]*>([^<]+)<`).FindSubmatch(data)
		if m == nil {
			t.Fatalf("no current-user-principal for %s in: %s", login, data)
		}
		got, err := url.PathUnescape(string(m[1]))
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	exists := func(principal string) bool {
		t.Helper()
		var n int
		if err := db.QueryRow(`SELECT count(*) FROM principals WHERE uri = $1`, principal).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n == 1
	}

	// A new identity login is in the mailbox's account, which its first login
	// provisions; no account is made for the identity.
	if got := whoami("amy.new@example.com"); got != "/principals/amy@example.com/" {
		t.Fatalf("new identity login is %q, want the mailbox's principal", got)
	}
	if !exists("principals/amy@example.com") {
		t.Error("the mailbox's account was not provisioned by the identity's login")
	}
	if exists("principals/amy.new@example.com") {
		t.Error("an account was provisioned for the identity itself")
	}
	// The mailbox's own login is the same account.
	if got := whoami("amy@example.com"); got != "/principals/amy@example.com/" {
		t.Errorf("mailbox login is %q", got)
	}

	// An identity with an account of its own stays in it.
	if got := whoami("amy.old@example.com"); got != "/principals/amy.old@example.com/" {
		t.Errorf("old identity login is %q, want its own principal", got)
	}

	// Soft-deleted, the identity's own account is no longer one to keep: the
	// login works in the mailbox's account instead of being refused. Restored,
	// it is the identity's again. The second server starts without the first
	// one's cached logins.
	if err := writes.ScheduleDelete(t.Context(), "amy.old@example.com", 14, ""); err != nil {
		t.Fatal(err)
	}
	fresh := httptest.NewServer(server.Build(db, server.Config{
		BaseURI: "/", PasswdFile: passwd, AutoProvision: true,
	}, "").Handler)
	old := srv
	srv = fresh
	if got := whoami("amy.old@example.com"); got != "/principals/amy@example.com/" {
		t.Errorf("identity login with a soft-deleted account of its own is %q, want the mailbox's principal", got)
	}
	fresh.Close()
	srv = old
	if err := writes.CancelDelete(t.Context(), "amy.old@example.com"); err != nil {
		t.Fatal(err)
	}

	// A master login is in the mailbox's account, although an account of its
	// own exists.
	if got := whoami("amy@example.com@tok"); got != "/principals/amy@example.com/" {
		t.Errorf("master login is %q, want the mailbox's principal", got)
	}
}
