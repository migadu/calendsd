package auth

// Login throttling (audit 5.8). Every DAV Basic attempt costs an rcptd round
// trip plus a bcrypt verification, and the contacts API authenticates through
// the same backend; nothing bounded how fast a client could try passwords.
//
// Throttle is a keyed token bucket of *failures*: a key may fail Burst times
// at once and then Rate times per second; a successful login refills nothing
// (success must not help an attacker pace a guess). Limiter wraps the auth
// backends with two keys per attempt: the client address, and the attempted
// username (which also stops distributed guessing of one account). On a
// loopback listener without X-Forwarded-For — the contacts API, where every
// webmail user arrives as 127.0.0.1 — only the username key applies, so one
// user's failures cannot lock the whole address book.
//
// The username key alone would let anyone who knows an address lock its owner
// out by failing on purpose. So a client address that has logged a user in
// recently, and the loopback callers that have no address at all, are held
// to a budget of their own for that user instead (see Limiter.ByPair): the
// owner's devices keep working while guesses from elsewhere stay limited.

import (
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// Throttle is a bounded map of failure buckets.
type Throttle struct {
	// Rate is the refill in failures per second; Burst the bucket size. A
	// zero Burst disables the throttle.
	Rate, Burst float64
	// MaxEntries bounds the map; idle (full) buckets are dropped when it is
	// reached. Zero means 10000.
	MaxEntries int
	// Now is the clock; nil means time.Now.
	Now func() time.Time

	mu      sync.Mutex
	buckets map[string]*bucket
}

type bucket struct {
	tokens  float64
	updated time.Time
}

func (t *Throttle) now() time.Time {
	if t.Now != nil {
		return t.Now()
	}
	return time.Now()
}

func (t *Throttle) refilled(key string, now time.Time) *bucket {
	b, ok := t.buckets[key]
	if !ok {
		return nil
	}
	b.tokens = math.Min(t.Burst, b.tokens+now.Sub(b.updated).Seconds()*t.Rate)
	b.updated = now
	return b
}

// maxKeyLength bounds a bucket key. Keys come from the request (a username,
// a forwarded address), and a megabyte key per bucket would make the map's
// entry bound meaningless; longer keys share the bucket of their prefix.
const maxKeyLength = 512

func boundKey(key string) string {
	if len(key) > maxKeyLength {
		return key[:maxKeyLength]
	}
	return key
}

// RetryAfter reports how long key must wait before another attempt is
// allowed; zero means it may try now.
func (t *Throttle) RetryAfter(key string) time.Duration {
	if t == nil || t.Burst <= 0 || key == "" {
		return 0
	}
	key = boundKey(key)
	t.mu.Lock()
	defer t.mu.Unlock()
	b := t.refilled(key, t.now())
	if b == nil || b.tokens >= 1 {
		return 0
	}
	if t.Rate <= 0 {
		return time.Hour
	}
	secs := (1 - b.tokens) / t.Rate
	return time.Duration(math.Ceil(secs)) * time.Second
}

// Fail records a failed attempt for key.
func (t *Throttle) Fail(key string) {
	if t == nil || t.Burst <= 0 || key == "" {
		return
	}
	key = boundKey(key)
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	b := t.refilled(key, now)
	if b == nil {
		t.prune(now)
		b = &bucket{tokens: t.Burst, updated: now}
		t.buckets[key] = b
	}
	b.tokens = math.Max(0, b.tokens-1)
}

// prune drops idle buckets once the map is full; called with mu held.
func (t *Throttle) prune(now time.Time) {
	if t.buckets == nil {
		t.buckets = map[string]*bucket{}
	}
	limit := t.MaxEntries
	if limit <= 0 {
		limit = 10000
	}
	if len(t.buckets) < limit {
		return
	}
	for k := range t.buckets {
		if b := t.refilled(k, now); b.tokens >= t.Burst {
			delete(t.buckets, k)
		}
	}
	if len(t.buckets) < limit {
		return
	}
	// Still full of live buckets: drop the fuller half rather than grow
	// without bound. The buckets with the most tokens left have failed the
	// least, so a flood of one-failure keys (many addresses, many usernames)
	// evicts itself and cannot reset the nearly empty bucket of an account
	// under attack. The loop above has refilled every bucket to now.
	tokens := make([]float64, 0, len(t.buckets))
	for _, b := range t.buckets {
		tokens = append(tokens, b.tokens)
	}
	sort.Float64s(tokens)
	cut := tokens[len(tokens)/2]
	for k, b := range t.buckets {
		if b.tokens > cut {
			delete(t.buckets, k)
		}
	}
	for k, b := range t.buckets {
		if len(t.buckets) <= limit/2 {
			break
		}
		if b.tokens == cut {
			delete(t.buckets, k)
		}
	}
}

// ThrottledError is the Check failure for a throttled attempt. It carries
// the wait so callers answer 429 with Retry-After; its text is safe to show.
type ThrottledError struct{ RetryAfter time.Duration }

func (e *ThrottledError) Error() string {
	return fmt.Sprintf("too many failed login attempts; retry after %d seconds", int(math.Ceil(e.RetryAfter.Seconds())))
}

// Throttled reports whether err is a throttle, and the wait it carries.
func Throttled(err error) (retryAfter time.Duration, ok bool) {
	var te *ThrottledError
	if errors.As(err, &te) {
		return te.RetryAfter, true
	}
	return 0, false
}

// Limiter is a Backend that throttles failed attempts across the backends
// it wraps. It tries them in order like Plugin does, so it stands in for the
// whole set: the DAV plugin and the contacts API both authenticate through
// it, which is what makes the limit cover every login path.
type Limiter struct {
	Backends []Backend
	// ByAddress throttles per client address; ByUser per attempted username.
	// Either nil disables that key.
	ByAddress, ByUser *Throttle
	// ByPair throttles a (username, origin) pair that ByUser does not gate:
	// a client address that logged the user in within trustTTL, or the
	// loopback callers without an address (the contacts API behind webmail).
	// Such a pair waits on its own bucket instead of the username's, so
	// failures from other addresses cannot lock the user's own devices out.
	// Its failures still count against ByUser and ByAddress as well, and its
	// own budget is the same size, so the pair is no faster way to guess: an
	// attacker sharing the owner's address gets one more username budget,
	// not an unlimited one. Nil gates every attempt by ByUser.
	ByPair *Throttle
	// Now is the clock for the trusted pairs; nil means time.Now.
	Now func() time.Time

	// trusted holds the (username, address) pairs that logged in within
	// trustTTL, by expiry.
	mu      sync.RWMutex
	trusted map[string]time.Time
}

// trustTTL is how long a successful login moves its (username, address)
// pair from the username throttle to the pair's own.
const trustTTL = 24 * time.Hour

// localOrigin stands in for the address in the pair key of a caller that
// has none. It is not a valid address, so no client can be keyed as it.
const localOrigin = "local"

// maxTrusted bounds the trusted pairs; past it, expired pairs are dropped
// and, if none are, all of them (losing the exemption is the safe side).
const maxTrusted = 100000

// MaxLoginLength bounds the username an attempt may present: longer than any
// address the users table can hold. Without it a client could park megabyte
// usernames in the throttle's keys.
const MaxLoginLength = 320

func (l *Limiter) now() time.Time {
	if l.Now != nil {
		return l.Now()
	}
	return time.Now()
}

func (l *Limiter) isTrusted(pair string) bool {
	if pair == "" {
		return false
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	expiry, ok := l.trusted[pair]
	return ok && l.now().Before(expiry)
}

// trust records a successful login by pair. Nearly every request of a
// syncing client lands here with the pair already trusted, so the entry is
// only rewritten once an hour of its lifetime has gone.
func (l *Limiter) trust(pair string) {
	if pair == "" {
		return
	}
	now := l.now()
	l.mu.RLock()
	expiry, known := l.trusted[pair]
	l.mu.RUnlock()
	if known && expiry.Sub(now) > trustTTL-time.Hour {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.trusted == nil {
		l.trusted = map[string]time.Time{}
	}
	if _, known := l.trusted[pair]; !known && len(l.trusted) >= maxTrusted {
		for k, expiry := range l.trusted {
			if !now.Before(expiry) {
				delete(l.trusted, k)
			}
		}
		if len(l.trusted) >= maxTrusted {
			clear(l.trusted)
		}
	}
	l.trusted[pair] = now.Add(trustTTL)
}

// NewLimiter wraps backends with the default budgets: 10 failures per minute
// with a burst of 20 per address, and 20 failures per 5 minutes per username.
func NewLimiter(backends ...Backend) *Limiter {
	return &Limiter{
		Backends:  backends,
		ByAddress: &Throttle{Rate: 10.0 / 60, Burst: 20},
		ByUser:    &Throttle{Rate: 20.0 / 300, Burst: 20},
		ByPair:    &Throttle{Rate: 20.0 / 300, Burst: 20},
	}
}

// ClientAddress is the throttling key for the client: the X-Forwarded-For
// address when the request arrived through the loopback reverse proxy
// (calclient sets it), the connection's address otherwise. A loopback
// request without X-Forwarded-For has no usable address key: on the
// contacts API every caller is loopback, and one bucket for all of them
// would let any user's failures lock everyone out.
//
// Of a multi-entry X-Forwarded-For the LAST entry is used: a reverse proxy
// appends the address it saw to whatever the client sent, so only the last
// entry is the proxy's own observation; the first is attacker-chosen. This
// assumes ONE proxy hop between the client and this server. A second hop
// that appended its own view would put the first proxy's address last and
// bucket every client together, so calclient, which runs behind the front
// proxy, passes the header through instead (cmd/calclient).
//
// An IPv6 address is keyed by its /64: one host is routinely handed the
// whole prefix, so keying on the full address would give it 2^64 buckets.
func ClientAddress(r *http.Request) (string, bool) {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = strings.Trim(r.RemoteAddr, "[]")
	}
	ip := net.ParseIP(host)
	loopback := ip != nil && ip.IsLoopback()
	if !loopback {
		if host == "" {
			return "", false
		}
		return addressKey(host), true
	}
	// Every X-Forwarded-For line counts: a proxy may add a line of its own
	// rather than extend the client's, and then only the last line is its.
	xff := strings.TrimSpace(strings.Join(r.Header.Values("X-Forwarded-For"), ","))
	if xff == "" {
		return "", false
	}
	last := xff
	if i := strings.LastIndex(xff, ","); i >= 0 {
		last = xff[i+1:]
	}
	last = strings.TrimSpace(last)
	if last == "" {
		return "", false
	}
	return addressKey(last), true
}

// addressKey is the throttle key for a client address: an IPv4 address as
// is, an IPv6 one as its /64, anything unparsable verbatim.
func addressKey(host string) string {
	ip := net.ParseIP(host)
	if ip == nil {
		return host
	}
	if v4 := ip.To4(); v4 != nil {
		return v4.String()
	}
	return ip.Mask(net.CIDRMask(64, 128)).String() + "/64"
}

// Check implements Backend.
func (l *Limiter) Check(r *http.Request) (string, error) {
	user, presented := attemptedLogin(r)
	var addrKey, userKey, pair, pairKey, masterKey, masterPair string
	if presented {
		if a, ok := ClientAddress(r); ok {
			addrKey = a
		}
		wait := l.ByAddress.RetryAfter(addrKey)
		if len(user) > MaxLoginLength {
			// No account has such a name. Refused here so it never becomes a
			// throttle key or a lookup, and counted against the address only.
			if wait > 0 {
				return "", &ThrottledError{RetryAfter: wait}
			}
			l.ByAddress.Fail(addrKey)
			return "", ErrBadCredentials
		}
		userKey = strings.ToLower(strings.TrimSpace(user))
		// pair is what a success makes trusted; pairKey is set when this
		// attempt is gated by the pair's bucket rather than the username's.
		switch {
		case userKey == "" || l.ByPair == nil:
		case addrKey == "":
			pairKey = userKey + "\x00" + localOrigin
		default:
			pair = userKey + "\x00" + addrKey
			if l.isTrusted(pair) {
				pairKey = pair
			}
		}
		gate := l.ByUser.RetryAfter(userKey)
		if pairKey != "" {
			gate = l.ByPair.RetryAfter(pairKey)
		}
		// A master login also waits on its credential's bucket, unless the
		// credential logged in from this address lately (any mailbox behind
		// it): support staff keep working while it is being sprayed.
		if masterKey = masterThrottleKey(userKey); masterKey != "" {
			if addrKey != "" {
				masterPair = masterKey + "\x00" + addrKey
			}
			if !l.isTrusted(masterPair) {
				gate = max(gate, l.ByUser.RetryAfter(masterKey))
			}
		}
		if gate > wait {
			wait = gate
		}
		if wait > 0 {
			return "", &ThrottledError{RetryAfter: wait}
		}
	}
	var errs []error
	for _, b := range l.Backends {
		principal, err := b.Check(r)
		if err == nil {
			l.trust(pair)
			l.trust(masterPair)
			return principal, nil
		}
		errs = append(errs, err)
	}
	err := errors.Join(errs...)
	// Only a real bad-credentials rejection counts. A server-side fault
	// (rcptd unreachable, provisioning failed, a bad server token) is not
	// the client's doing and must not lock a legitimate user out while they
	// retry.
	if presented && errors.Is(err, ErrBadCredentials) {
		l.ByAddress.Fail(addrKey)
		l.ByUser.Fail(userKey)
		l.ByPair.Fail(pairKey)
		if masterKey != "" {
			l.ByUser.Fail(masterKey)
		}
	}
	if len(errs) == 1 {
		return "", errs[0]
	}
	return "", err
}

// masterThrottleKey is the ByUser key shared by every master login through
// one master credential, "" for a login that isn't one. A master login,
// "mailbox@domain@suffix", is checked against the credential behind suffix
// (rcptd splits at the second "@", see isMasterLogin), so keyed on the whole
// login each guess with another mailbox got a fresh budget: unlimited guesses
// at a password that opens every mailbox (review-2026-12 A2). No username
// contains a NUL, so the key cannot be a username's.
func masterThrottleKey(login string) string {
	if !isMasterLogin(login) {
		return ""
	}
	first := strings.IndexByte(login, '@')
	second := first + 1 + strings.IndexByte(login[first+1:], '@')
	return "\x00master\x00" + login[second+1:]
}

// Challenge implements Backend.
func (l *Limiter) Challenge(h http.Header, r *http.Request) {
	for _, b := range l.Backends {
		b.Challenge(h, r)
	}
}
