package auth

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/migadu/calendsd/internal/dav"
)

// rejecting is a Basic backend that accepts one password.
type rejecting struct{ pass string }

func (b rejecting) Check(r *http.Request) (string, error) {
	u, p, ok := r.BasicAuth()
	if !ok {
		return "", errors.New("no credentials")
	}
	if p != b.pass {
		return "", ErrBadCredentials
	}
	return "principals/" + u, nil
}
func (rejecting) Challenge(h http.Header, _ *http.Request) {
	h.Add("WWW-Authenticate", `Basic realm="t"`)
}

func attempt(t *testing.T, p *Plugin, user, pass, remote, xff string) (int, http.Header) {
	t.Helper()
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = remote
	if xff != "" {
		r.Header.Set("X-Forwarded-For", xff)
	}
	if user != "" {
		r.SetBasicAuth(user, pass)
	}
	w := httptest.NewRecorder()
	proceed, err := p.BeforeMethod(w, r)
	if proceed {
		return 200, w.Header()
	}
	de := dav.AsError(err)
	hdr := w.Header()
	if de.RetryAfter > 0 {
		hdr.Set("Retry-After", de.RetryAfter.String())
	}
	return de.Status, hdr
}

func newLimitedPlugin() (*Plugin, *Limiter) {
	l := NewLimiter(rejecting{pass: "right"})
	// A pinned clock: the buckets refill with wall time, and a slow run
	// must not hand the 21st attempt a refilled token.
	frozen := time.Unix(1_700_000_000, 0)
	l.ByAddress.Now = func() time.Time { return frozen }
	l.ByUser.Now = func() time.Time { return frozen }
	l.ByPair.Now = func() time.Time { return frozen }
	p := NewPlugin(l)
	p.AutoRequireLogin = true
	return p, l
}

func TestLimiterThrottlesPerAddress(t *testing.T) {
	p, _ := newLimitedPlugin()
	for i := 0; i < 20; i++ {
		if code, _ := attempt(t, p, "alice", "wrong", "198.51.100.7:1", ""); code != 401 {
			t.Fatalf("attempt %d: %d, want 401", i, code)
		}
	}
	code, hdr := attempt(t, p, "bob", "wrong", "198.51.100.7:2", "")
	if code != http.StatusTooManyRequests || hdr.Get("Retry-After") == "" {
		t.Fatalf("21st failure from one address: %d (Retry-After %q), want 429 with Retry-After", code, hdr.Get("Retry-After"))
	}
	if hdr.Get("WWW-Authenticate") != "" {
		t.Error("a 429 must not challenge")
	}
	// Even the right password is refused while throttled (the backend is
	// never consulted), and another address is unaffected.
	if code, _ := attempt(t, p, "alice", "right", "198.51.100.7:3", ""); code != http.StatusTooManyRequests {
		t.Errorf("throttled address with the right password: %d, want 429", code)
	}
	if code, _ := attempt(t, p, "carol", "right", "203.0.113.9:1", ""); code != 200 {
		t.Errorf("other address: %d, want 200", code)
	}
}

func TestLimiterThrottlesPerUsernameAcrossAddresses(t *testing.T) {
	p, _ := newLimitedPlugin()
	for i := 0; i < 20; i++ {
		remote := "203.0.113." + string(rune('0'+i%10)) + ":1"
		if i >= 10 {
			remote = "198.51.100." + string(rune('0'+i%10)) + ":1"
		}
		if code, _ := attempt(t, p, "Alice", "wrong", remote, ""); code != 401 {
			t.Fatalf("attempt %d: %d, want 401", i, code)
		}
	}
	if code, _ := attempt(t, p, "alice", "right", "192.0.2.77:1", ""); code != http.StatusTooManyRequests {
		t.Errorf("21st failure for one username from a fresh address: %d, want 429", code)
	}
	if code, _ := attempt(t, p, "dave", "right", "192.0.2.77:1", ""); code != 200 {
		t.Errorf("other username from the same address: %d, want 200", code)
	}
}

func TestLimiterSuccessDoesNotRefill(t *testing.T) {
	p, _ := newLimitedPlugin()
	for i := 0; i < 19; i++ {
		attempt(t, p, "alice", "wrong", "198.51.100.7:1", "")
	}
	for i := 0; i < 5; i++ {
		if code, _ := attempt(t, p, "eve", "right", "198.51.100.7:1", ""); code != 200 {
			t.Fatalf("success %d: %d", i, code)
		}
	}
	attempt(t, p, "alice", "wrong", "198.51.100.7:1", "")
	if code, _ := attempt(t, p, "alice", "wrong", "198.51.100.7:1", ""); code != http.StatusTooManyRequests {
		t.Errorf("successes refilled the failure budget: %d, want 429", code)
	}
}

func TestLimiterLoopbackKeys(t *testing.T) {
	p, _ := newLimitedPlugin()
	// Loopback without X-Forwarded-For (the contacts API): no address key,
	// so twenty different users' failures do not lock a twenty-first out.
	for i := 0; i < 25; i++ {
		attempt(t, p, "user"+string(rune('a'+i)), "wrong", "127.0.0.1:1", "")
	}
	if code, _ := attempt(t, p, "fresh", "right", "127.0.0.1:1", ""); code != 200 {
		t.Errorf("loopback callers were bucketed together: %d, want 200", code)
	}
	// Loopback with X-Forwarded-For (behind calclient): the LAST forwarded
	// entry is the key — the proxy appends the address it saw, so a
	// client-supplied first entry must not pick the bucket.
	for i := 0; i < 20; i++ {
		spoofed := "10.9.9." + string(rune('0'+i%10))
		attempt(t, p, "user"+string(rune('a'+i)), "wrong", "127.0.0.1:1", spoofed+", 198.51.100.50")
	}
	if code, _ := attempt(t, p, "fresh2", "right", "127.0.0.1:1", "198.51.100.50"); code != http.StatusTooManyRequests {
		t.Errorf("forwarded address not throttled despite rotating spoofed first entries: %d, want 429", code)
	}
	if code, _ := attempt(t, p, "fresh3", "right", "127.0.0.1:1", "198.51.100.51"); code != 200 {
		t.Errorf("other forwarded address affected: %d, want 200", code)
	}
}

// Server-side faults are not the client's failures: a wrong password counts,
// an rcptd outage or a provisioning error does not.
func TestLimiterCountsOnlyBadCredentials(t *testing.T) {
	flaky := &errBackend{err: ErrUnavailable}
	l := NewLimiter(flaky)
	frozen := time.Unix(1_700_000_000, 0)
	l.ByAddress.Now = func() time.Time { return frozen }
	l.ByUser.Now = func() time.Time { return frozen }
	p := NewPlugin(l)
	p.AutoRequireLogin = true
	for i := 0; i < 30; i++ {
		attempt(t, p, "alice", "x", "198.51.100.7:1", "")
	}
	flaky.err = &serverError{msg: "provisioning failed", err: errors.New("db down")}
	for i := 0; i < 30; i++ {
		attempt(t, p, "alice", "x", "198.51.100.7:1", "")
	}
	if w := l.ByUser.RetryAfter("alice"); w != 0 {
		t.Errorf("server faults counted against the user: wait %v", w)
	}
	flaky.err = ErrBadCredentials
	for i := 0; i < 20; i++ {
		attempt(t, p, "alice", "x", "198.51.100.7:1", "")
	}
	if w := l.ByUser.RetryAfter("alice"); w == 0 {
		t.Error("bad credentials not counted")
	}
}

type errBackend struct{ err error }

func (b *errBackend) Check(r *http.Request) (string, error) {
	if _, _, ok := r.BasicAuth(); !ok {
		return "", errors.New("no credentials")
	}
	return "", b.err
}
func (*errBackend) Challenge(http.Header, *http.Request) {}

func TestThrottleRefillsAndParses(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	th := &Throttle{Rate: 1.0 / 6, Burst: 2, Now: func() time.Time { return now }}
	th.Fail("k")
	th.Fail("k")
	if w := th.RetryAfter("k"); w != 6*time.Second {
		t.Errorf("RetryAfter after burst = %v, want 6s", w)
	}
	now = now.Add(6 * time.Second)
	if w := th.RetryAfter("k"); w != 0 {
		t.Errorf("RetryAfter after refill = %v, want 0", w)
	}
	if ra, ok := Throttled(&ThrottledError{RetryAfter: 42 * time.Second}); !ok || ra != 42*time.Second {
		t.Errorf("Throttled round trip = %v %v", ra, ok)
	}
	if _, ok := Throttled(ErrBadCredentials); ok {
		t.Error("ordinary rejection parsed as throttled")
	}
	// Credential-less probes never count.
	p, l := newLimitedPlugin()
	for i := 0; i < 30; i++ {
		attempt(t, p, "", "", "198.51.100.7:1", "")
	}
	if w := l.ByAddress.RetryAfter("198.51.100.7"); w != 0 {
		t.Errorf("probes without credentials counted as failures: wait %v", w)
	}
}

// A user's failures from elsewhere must not lock out the address that user
// is logged in from: anyone who knows the username could otherwise keep its
// owner out. The address is held to a budget of its own instead, so it is
// no way to guess faster either.
func TestLimiterTrustedAddressSurvivesUsernameLockout(t *testing.T) {
	p, l := newLimitedPlugin()
	const home, attacker = "192.0.2.10:1", "203.0.113.66:1"
	if code, _ := attempt(t, p, "alice", "right", home, ""); code != 200 {
		t.Fatalf("login: %d", code)
	}
	for i := 0; i < 20; i++ {
		attempt(t, p, "alice", "wrong", attacker, "")
	}
	if w := l.ByUser.RetryAfter("alice"); w == 0 {
		t.Fatal("username bucket not exhausted")
	}
	if code, _ := attempt(t, p, "alice", "right", home, ""); code != 200 {
		t.Errorf("owner's address locked out by another address's failures: %d, want 200", code)
	}
	// Not a bypass: the right password from any other address is still refused.
	if code, _ := attempt(t, p, "alice", "right", "198.51.100.99:1", ""); code != http.StatusTooManyRequests {
		t.Errorf("untrusted address while throttled: %d, want 429", code)
	}
	// The trusted address has a budget too: one stray failure costs it
	// nothing, twenty lock it out like anyone else.
	for i := 0; i < 19; i++ {
		if code, _ := attempt(t, p, "alice", "wrong", "192.0.2.10:2", ""); code != 401 {
			t.Fatalf("failure %d from the trusted address: %d, want 401", i, code)
		}
		if i == 0 {
			if code, _ := attempt(t, p, "alice", "right", home, ""); code != 200 {
				t.Fatalf("one failure ended the owner's access: %d, want 200", code)
			}
		}
	}
	attempt(t, p, "alice", "wrong", home, "")
	if code, _ := attempt(t, p, "alice", "right", home, ""); code != http.StatusTooManyRequests {
		t.Errorf("trusted address after 20 failures of its own: %d, want 429", code)
	}
}

// The contacts API's callers arrive on loopback without an address. Failures
// on the public side must not lock a user out there, and the loopback side
// still has its own per-user budget.
func TestLimiterLoopbackCallersSurviveUsernameLockout(t *testing.T) {
	p, _ := newLimitedPlugin()
	for i := 0; i < 20; i++ {
		attempt(t, p, "alice", "wrong", "203.0.113.66:1", "")
	}
	if code, _ := attempt(t, p, "alice", "right", "127.0.0.1:1", ""); code != 200 {
		t.Errorf("loopback caller locked out by public failures: %d, want 200", code)
	}
	for i := 0; i < 20; i++ {
		attempt(t, p, "alice", "wrong", "127.0.0.1:1", "")
	}
	if code, _ := attempt(t, p, "alice", "right", "127.0.0.1:1", ""); code != http.StatusTooManyRequests {
		t.Errorf("loopback caller after 20 failures of its own: %d, want 429", code)
	}
}

// A proxy may add an X-Forwarded-For line of its own instead of extending
// the client's; the key is the last entry of the last line, never a line
// the client wrote.
func TestClientAddressUsesLastForwardedLine(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "127.0.0.1:1"
	r.Header.Add("X-Forwarded-For", "10.9.9.9")
	r.Header.Add("X-Forwarded-For", "198.51.100.50")
	if got, ok := ClientAddress(r); !ok || got != "198.51.100.50" {
		t.Errorf("ClientAddress = %q, %v; want the proxy's line", got, ok)
	}
}

// Keys come from the request; a huge one must not be stored whole.
func TestThrottleBoundsKeyLength(t *testing.T) {
	th := &Throttle{Rate: 1, Burst: 1}
	long := strings.Repeat("k", 1<<20)
	th.Fail(long)
	for k := range th.buckets {
		if len(k) > maxKeyLength {
			t.Errorf("stored a %d-byte key", len(k))
		}
	}
	if th.RetryAfter(long) == 0 {
		t.Error("the long key's failure was not found again")
	}
}

func TestLimiterTrustExpires(t *testing.T) {
	p, l := newLimitedPlugin()
	now := time.Unix(1_700_000_000, 0)
	l.Now = func() time.Time { return now }
	attempt(t, p, "alice", "right", "192.0.2.10:1", "")
	for i := 0; i < 20; i++ {
		attempt(t, p, "alice", "wrong", "203.0.113.66:1", "")
	}
	now = now.Add(trustTTL + time.Second)
	if code, _ := attempt(t, p, "alice", "right", "192.0.2.10:1", ""); code != http.StatusTooManyRequests {
		t.Errorf("expired exemption honored: %d, want 429", code)
	}
}

// One IPv6 host owns its whole /64, so the prefix is the key.
func TestClientAddressKeysIPv6ByPrefix(t *testing.T) {
	for remote, want := range map[string]string{
		"[2001:db8:1:2:aaaa::1]:443": "2001:db8:1:2::/64",
		"[2001:db8:1:2:bbbb::9]:443": "2001:db8:1:2::/64",
		"[2001:db8:1:3::1]:443":      "2001:db8:1:3::/64",
		"198.51.100.7:443":           "198.51.100.7",
		"[::ffff:198.51.100.7]:443":  "198.51.100.7",
	} {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = remote
		if got, ok := ClientAddress(r); !ok || got != want {
			t.Errorf("ClientAddress(%s) = %q, %v; want %q", remote, got, ok, want)
		}
	}
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "127.0.0.1:1"
	r.Header.Set("X-Forwarded-For", "2001:db8:1:2:cccc::5")
	if got, _ := ClientAddress(r); got != "2001:db8:1:2::/64" {
		t.Errorf("forwarded IPv6 address keyed as %q", got)
	}
}

// An over-long username is refused before it can become a throttle key.
func TestLimiterRefusesOverlongUsername(t *testing.T) {
	p, l := newLimitedPlugin()
	long := strings.Repeat("a", MaxLoginLength+1)
	for i := 0; i < 20; i++ {
		if code, _ := attempt(t, p, long, "right", "198.51.100.7:1", ""); code != 401 {
			t.Fatalf("attempt %d: %d, want 401", i, code)
		}
	}
	if len(l.ByUser.buckets) != 0 {
		t.Errorf("over-long username became %d throttle key(s)", len(l.ByUser.buckets))
	}
	if code, _ := attempt(t, p, long, "right", "198.51.100.7:1", ""); code != http.StatusTooManyRequests {
		t.Errorf("over-long usernames not counted against the address: %d, want 429", code)
	}
}

// Filling the map with one-failure keys must not evict the bucket of a key
// that is actually being hammered.
func TestThrottlePruneKeepsSpentBuckets(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	th := &Throttle{Rate: 1.0 / 60, Burst: 5, MaxEntries: 100, Now: func() time.Time { return now }}
	for i := 0; i < 5; i++ {
		th.Fail("victim")
	}
	for i := 0; i < 500; i++ {
		th.Fail(fmt.Sprintf("junk-%d", i))
	}
	if len(th.buckets) > 100 {
		t.Errorf("map grew to %d entries past its bound of 100", len(th.buckets))
	}
	if w := th.RetryAfter("victim"); w == 0 {
		t.Error("a flood of fresh keys reset the exhausted bucket")
	}
}

// review-2026-12 A2: a master login was throttled on the whole login string,
// so guesses at one master credential spread over a fresh bucket per mailbox.
func TestLimiterThrottlesMasterLoginsOnTheMasterPart(t *testing.T) {
	p, _ := newLimitedPlugin()
	for i := range 20 {
		user := fmt.Sprintf("user%d@example.org@support", i)
		remote := fmt.Sprintf("198.51.100.%d:1", i)
		if code, _ := attempt(t, p, user, "wrong", remote, ""); code != 401 {
			t.Fatalf("attempt %d: %d, want 401", i, code)
		}
	}
	if code, _ := attempt(t, p, "fresh@example.org@support", "right", "192.0.2.77:1", ""); code != http.StatusTooManyRequests {
		t.Errorf("21st guess at one master credential, new mailbox and address: %d, want 429", code)
	}
	if code, _ := attempt(t, p, "fresh@example.org@other", "right", "192.0.2.77:1", ""); code != 200 {
		t.Errorf("another master credential: %d, want 200", code)
	}
	if code, _ := attempt(t, p, "fresh@example.org", "right", "192.0.2.77:1", ""); code != 200 {
		t.Errorf("the mailbox's own login: %d, want 200", code)
	}
}

// A master credential that logged in from an address lately keeps working
// there for any mailbox while it is being sprayed from elsewhere; a loopback
// caller with no address is gated like everyone else.
func TestLimiterMasterLoginTrustAndLoopback(t *testing.T) {
	p, _ := newLimitedPlugin()
	if code, _ := attempt(t, p, "alice@example.org@support", "right", "192.0.2.10:1", ""); code != 200 {
		t.Fatalf("first master login: %d", code)
	}
	for i := range 20 {
		attempt(t, p, fmt.Sprintf("user%d@example.org@support", i), "wrong", fmt.Sprintf("198.51.100.%d:1", i), "")
	}
	if code, _ := attempt(t, p, "bob@example.org@support", "right", "192.0.2.10:1", ""); code != 200 {
		t.Errorf("another mailbox from the staff's address: %d, want 200", code)
	}
	if code, _ := attempt(t, p, "carol@example.org@support", "right", "127.0.0.1:1", ""); code != http.StatusTooManyRequests {
		t.Errorf("a loopback master login while the credential is sprayed: %d, want 429", code)
	}
}
