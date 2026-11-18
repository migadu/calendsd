package auth

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// accountBackend is a backend over a fake rcptd that knows a mailbox, a login
// identity of it and a master login to it, all with the password "pw". own
// lists the principals that exist, for HasAccount.
func accountBackend(t *testing.T, ttl time.Duration, own ...string) (*RcptdBackend, *fakeRcptd, *[]string) {
	t.Helper()
	hash := bcryptHashT(t, "pw")
	f := &fakeRcptd{
		users: map[string][]string{
			"amy@example.com":      {hash},
			"amy.work@example.com": {hash},
			"amy@example.com@tok":  {hash},
		},
		accounts: map[string]string{
			"amy@example.com":      "amy@example.com",
			"amy.work@example.com": "Amy@example.com", // any case: it is lowercased
			"amy@example.com@tok":  "amy@example.com",
		},
		identities: map[string]string{
			"amy@example.com":      "amy@example.com",
			"amy.work@example.com": "amy.work@example.com",
			"amy@example.com@tok":  "amy@example.com",
		},
	}
	b, _ := newBackend(t, f, ttl)
	b.HasAccount = func(_ context.Context, principal string) (bool, error) {
		for _, p := range own {
			if p == principal {
				return true, nil
			}
		}
		return false, nil
	}
	provisioned := &[]string{}
	b.Provision = func(_ context.Context, principal, email string) error {
		*provisioned = append(*provisioned, principal+" "+email)
		return nil
	}
	return b, f, provisioned
}

func TestAccountOfMailboxIsItself(t *testing.T) {
	b, _, provisioned := accountBackend(t, 0)
	principal, ok, reason := check(b, basicReq(t, "Amy@Example.com", "pw"))
	if !ok || principal != "principals/amy@example.com" {
		t.Fatalf("principal = %q (%v, %s), want the mailbox's own", principal, ok, reason)
	}
	if got := *provisioned; len(got) != 1 || got[0] != "principals/amy@example.com amy@example.com" {
		t.Errorf("provisioned %q", got)
	}
}

// A login identity works in its mailbox's account, and it is that account
// which is provisioned, never one for the identity.
func TestIdentityLoginLeadsToItsMailbox(t *testing.T) {
	b, _, provisioned := accountBackend(t, 0)
	principal, ok, reason := check(b, basicReq(t, "amy.work@example.com", "pw"))
	if !ok || principal != "principals/amy@example.com" {
		t.Fatalf("principal = %q (%v, %s), want the mailbox's", principal, ok, reason)
	}
	if got := *provisioned; len(got) != 1 || got[0] != "principals/amy@example.com amy@example.com" {
		t.Errorf("provisioned %q, want only the mailbox's account", got)
	}
}

// An identity that had an account of its own before keeps it.
func TestIdentityLoginKeepsItsOwnAccount(t *testing.T) {
	b, _, provisioned := accountBackend(t, 0, "principals/amy.work@example.com")
	principal, ok, reason := check(b, basicReq(t, "amy.work@example.com", "pw"))
	if !ok || principal != "principals/amy.work@example.com" {
		t.Fatalf("principal = %q (%v, %s), want the identity's own", principal, ok, reason)
	}
	if got := *provisioned; len(got) != 1 || got[0] != "principals/amy.work@example.com amy.work@example.com" {
		t.Errorf("provisioned %q", got)
	}
}

// A master login is support access to the mailbox: it never has an account
// of its own to keep, even where one was created before.
func TestMasterLoginLeadsToTheMailbox(t *testing.T) {
	b, _, _ := accountBackend(t, 0, "principals/amy@example.com@tok")
	principal, ok, reason := check(b, basicReq(t, "amy@example.com@TOK", "pw"))
	if !ok || principal != "principals/amy@example.com" {
		t.Fatalf("principal = %q (%v, %s), want the mailbox's", principal, ok, reason)
	}
}

// An rcptd without the destuser table names no account. A login identity is
// then its own account, as it always was; a master login still leads to the
// mailbox, which every rcptd names as the identity.
func TestWithoutAccountInTheReply(t *testing.T) {
	b, f, _ := accountBackend(t, 0)
	f.accounts = nil

	principal, ok, _ := check(b, basicReq(t, "amy.work@example.com", "pw"))
	if !ok || principal != "principals/amy.work@example.com" {
		t.Errorf("identity login: principal = %q (%v), want its own", principal, ok)
	}
	principal, ok, _ = check(b, basicReq(t, "amy@example.com@tok", "pw"))
	if !ok || principal != "principals/amy@example.com" {
		t.Errorf("master login: principal = %q (%v), want the mailbox's", principal, ok)
	}

	// Without the identity either (a stand-in that is not rcptd): its own.
	f.identities = nil
	principal, ok, _ = check(b, basicReq(t, "amy@example.com@tok", "pw"))
	if !ok || principal != "principals/amy@example.com@tok" {
		t.Errorf("master login without identity: principal = %q (%v), want its own", principal, ok)
	}
}

// When it cannot be told whether the identity has an account of its own, the
// login fails instead of guessing: either guess could be the wrong account.
func TestAccountLookupFailureFailsTheLogin(t *testing.T) {
	b, _, provisioned := accountBackend(t, time.Minute)
	b.HasAccount = func(context.Context, string) (bool, error) { return false, errors.New("db down") }

	_, ok, reason := check(b, basicReq(t, "amy.work@example.com", "pw"))
	if ok {
		t.Fatal("login succeeded although the account could not be resolved")
	}
	if reason == "Username or password was incorrect" {
		t.Errorf("reason = %q: the client must not be told its password is wrong", reason)
	}
	if len(*provisioned) != 0 {
		t.Errorf("provisioned %q on a failed resolution", *provisioned)
	}
	// Nothing was cached: once the database answers, the login works.
	b.HasAccount = func(context.Context, string) (bool, error) { return false, nil }
	if principal, ok, _ := check(b, basicReq(t, "amy.work@example.com", "pw")); !ok || principal != "principals/amy@example.com" {
		t.Errorf("after recovery: principal = %q (%v)", principal, ok)
	}
	// A mailbox login needs no such lookup and is not affected.
	b.HasAccount = func(context.Context, string) (bool, error) { return false, errors.New("db down") }
	if _, ok, _ := check(b, basicReq(t, "amy@example.com", "pw")); !ok {
		t.Error("a mailbox login failed although it needs no account lookup")
	}
}

func TestUnusableAccountFailsTheLogin(t *testing.T) {
	b, f, _ := accountBackend(t, 0)
	for _, bad := range []string{"a/b@example.com", "x\ny@example.com"} {
		f.accounts["amy.work@example.com"] = bad
		if principal, ok, _ := check(b, basicReq(t, "amy.work@example.com", "pw")); ok {
			t.Errorf("account %q was accepted as %q", bad, principal)
		}
	}
}

// A cached credential carries the account it resolved to: a hit asks neither
// rcptd nor the database, and names the same principal.
func TestCachedLoginKeepsItsAccount(t *testing.T) {
	b, f, _ := accountBackend(t, time.Minute)
	var lookups int32
	b.HasAccount = func(context.Context, string) (bool, error) {
		atomic.AddInt32(&lookups, 1)
		return false, nil
	}
	for i := 0; i < 3; i++ {
		principal, ok, reason := check(b, basicReq(t, "amy.work@example.com", "pw"))
		if !ok || principal != "principals/amy@example.com" {
			t.Fatalf("attempt %d: principal = %q (%v, %s)", i, principal, ok, reason)
		}
	}
	if hits := atomic.LoadInt32(&f.hits); hits != 1 {
		t.Errorf("rcptd was asked %d times, want 1", hits)
	}
	if n := atomic.LoadInt32(&lookups); n != 1 {
		t.Errorf("the account lookup ran %d times, want 1", n)
	}
}

// The passwd-file names the same thing in its extra fields: destuser.
func TestPasswdFileDestuser(t *testing.T) {
	hash := "{BLF-CRYPT}" + bcryptHashT(t, "pw")
	path := filepath.Join(t.TempDir(), "passwd")
	writePasswdFile(t, path,
		"amy@example.com:"+hash+"::::::director_tag=sora\n"+
			"amy.work@example.com:"+hash+"::::::destuser=Amy@example.com director_tag=sora\n"+
			"amy@example.com@tok:"+hash+"::::::destuser=amy@example.com director_tag=sora\n"+
			"short@example.com:"+hash+":::::destuser=amy@example.com\n"+ // seven fields: not the extra field
			"colon@example.com:"+hash+"::::::userdb_mail=maildir:~/Maildir destuser=amy@example.com\n")
	b, err := NewPasswdFileBackend("Realm", path, 0)
	if err != nil {
		t.Fatal(err)
	}
	for login, want := range map[string]string{
		"amy@example.com":      "principals/amy@example.com",
		"amy.work@example.com": "principals/amy@example.com",
		"amy@example.com@tok":  "principals/amy@example.com",
		"short@example.com":    "principals/short@example.com",
		"colon@example.com":    "principals/amy@example.com", // a colon in the extra fields
	} {
		principal, ok, reason := check(b, basicReq(t, login, "pw"))
		if !ok || principal != want {
			t.Errorf("%s: principal = %q (%v, %s), want %q", login, principal, ok, reason, want)
		}
	}
}
