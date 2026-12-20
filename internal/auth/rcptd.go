package auth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"golang.org/x/crypto/bcrypt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/migadu/calendsd/internal/metrics"
	"github.com/migadu/calendsd/internal/passwd"
)

// RcptdBackend authenticates HTTP Basic credentials against an rcptd daemon's
// /auth endpoint. Unlike an IMAP backend (send password, get yes/no), rcptd is
// a hash *provider*: GET /auth?email=<user> returns the user's Dovecot
// password hashes, and verification happens here, locally, via internal/passwd —
// the same implementation Mizu uses at SMTP AUTH. The plaintext password never
// leaves this process. The passwd source of truth is the same Dovecot file the
// mail stack uses, so DAV logins and mail logins stay in lock-step.
//
// The same backend serves a local Dovecot passwd-file instead of rcptd when
// built with NewPasswdFileBackend; only the hash lookup differs.
type RcptdBackend struct {
	// Realm is advertised in Basic challenges.
	Realm string
	// PrincipalPrefix is prepended to the (lowercased) login to form the
	// principal path; defaults to "principals/", like BasicBackend.
	PrincipalPrefix string
	// URL is the rcptd base URL, e.g. "http://127.0.0.1:8090". /auth is
	// appended.
	URL string
	// Token is the bearer token rcptd requires (its auth_token). Empty sends
	// no Authorization header.
	Token string
	// HTTP is the client used for /auth lookups; defaults to a 5s-timeout
	// client when nil.
	HTTP *http.Client
	// Provision, when set, is called after a successful verification with the
	// resolved principal path and the login (an email). It must be idempotent
	// — it runs on every cache-missed login. ctx is the request's, so a
	// stalled provisioning write ends with the request.
	Provision func(ctx context.Context, principal, email string) error
	// HasAccount reports whether a principal exists. It decides one case: a
	// login that leads to another mailbox's account (a login identity) but
	// already has an account of its own keeps that one. Such accounts are
	// from before a login identity led to its mailbox's account, and hold
	// data. Nil means no login has an account of its own to keep.
	HasAccount func(ctx context.Context, principal string) (bool, error)
	// Logger records unusable stored hashes (a user whose only hash uses an
	// unsupported scheme can never authenticate). Nil disables logging.
	Logger *slog.Logger
	// Metrics counts attempts by typed outcome, times the whole check and the
	// /auth roundtrip separately (disambiguating "rcptd is slow" from "the
	// hash verify is eating the CPU"), and counts credential-cache hits and
	// misses. A nil Set records nothing.
	Metrics *metrics.Set

	// file, when set, replaces the rcptd /auth lookup with a passwd-file one
	// (NewPasswdFileBackend); URL, Token and HTTP are then unused.
	file *passwdFile

	// Positive-credential cache: skips the /auth round-trip and the (bcrypt)
	// verification for repeat logins, which chatty CalDAV clients produce in
	// bursts. It stores an HMAC of the credential under a per-process random
	// key, never the password itself. ttl == 0 disables it.
	ttl   time.Duration
	key   []byte
	mu    sync.Mutex
	cache map[string]cacheEntry

	// verifySem bounds concurrent lookup+verify work to the CPU count, so a
	// burst of distinct wrong passwords queues instead of pinning every
	// core with bcrypt and starving the rest of the server (audit 5.8).
	// Acquired under the request context: a caller that gives up waiting
	// is told the service is busy, never that its password was wrong.
	semOnce   sync.Once
	verifySem chan struct{}
	// dummies holds one bcrypt hash per cost seen in real answers, so an
	// unknown user's attempt pays the same verification as a wrong password
	// instead of returning straight from rcptd's 404. lastKind and lastCrypt
	// follow the scheme of the last real answer, for deployments whose
	// hashes are not bcrypt (see noteShape).
	dummies   map[int]string
	lastCost  int
	lastKind  hashKind
	lastCrypt string

	// swept is when cacheStore last dropped expired entries.
	swept time.Time
}

// hashKind is the cost class of a stored hash, which the unknown-user dummy
// imitates.
type hashKind int

const (
	kindUnseen   hashKind = iota // no real hash seen yet: assume bcrypt
	kindBcrypt                   // bcrypt at lastCost
	kindShaCrypt                 // SHA-crypt with lastCrypt's rounds
	kindFast                     // a plain digest (SSHA512, SHA512) or nothing usable
)

// maxDummyRounds bounds the SHA-crypt dummy's rounds, as maxDummyCost bounds
// bcrypt's.
const maxDummyRounds = 1000000

// defaultDummyCost is the bcrypt cost used for the unknown-user dummy until
// a real hash has shown the deployment's cost.
const defaultDummyCost = 10

// maxDummyCost bounds the dummy's cost (bcrypt cost 14 is about a second).
const maxDummyCost = 14

func (b *RcptdBackend) sem() chan struct{} {
	b.semOnce.Do(func() {
		n := runtime.NumCPU()
		if n < 1 {
			n = 1
		}
		b.verifySem = make(chan struct{}, n)
	})
	return b.verifySem
}

// noteShape records what verifying a real answer costs — the bcrypt cost, or
// the SHA-crypt variant and rounds, of its first such hash — so the dummy an
// unknown user pays matches it. The kind only ever moves to a costlier one
// (fast, then SHA-crypt, then bcrypt): if a cheap account could pull the
// dummy down, probing one before each guess would bring the timing
// difference back. So where accounts use different schemes, an unknown user
// looks like one with the costliest scheme, and the cheaper accounts remain
// distinguishable from it.
func (b *RcptdBackend) noteShape(hashes []string) {
	if len(hashes) == 0 {
		return
	}
	kind, cost, crypt := kindFast, 0, ""
	for _, h := range hashes {
		raw := h
		if i := strings.Index(raw, "}"); strings.HasPrefix(raw, "{") && i > 0 {
			raw = raw[i+1:]
		}
		if c, err := bcrypt.Cost([]byte(raw)); err == nil {
			kind, cost = kindBcrypt, c
			break
		}
		if d := shaCryptDummy(raw); d != "" {
			kind, crypt = kindShaCrypt, d
			break
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if kind.rank() < b.lastKind.rank() {
		return
	}
	b.lastKind = kind
	switch kind {
	case kindBcrypt:
		// Within bcrypt the cost follows the last hash seen, as before.
		b.lastCost = cost
	case kindShaCrypt:
		b.lastCrypt = crypt
	}
}

// rank orders the kinds by what a verification costs.
func (k hashKind) rank() int {
	switch k {
	case kindBcrypt:
		return 3
	case kindShaCrypt:
		return 2
	case kindFast:
		return 1
	}
	return 0
}

// shaCryptDummy returns a SHA-crypt hash no password matches, with the
// variant and rounds of raw, or "" if raw is not a SHA-crypt hash that
// passwd.Verify would compute (a malformed one is rejected at once, so it
// has no cost to imitate).
func shaCryptDummy(raw string) string {
	var prefix string
	switch {
	case strings.HasPrefix(raw, "$5$"):
		prefix = "$5$"
	case strings.HasPrefix(raw, "$6$"):
		prefix = "$6$"
	default:
		return ""
	}
	if r, ok := strings.CutPrefix(raw[len(prefix):], "rounds="); ok {
		n, _, found := strings.Cut(r, "$")
		rounds, err := strconv.ParseUint(n, 10, 64)
		switch {
		case !found, err != nil && !errors.Is(err, strconv.ErrRange):
			return ""
		case err != nil, rounds > maxDummyRounds:
			rounds = maxDummyRounds
		}
		prefix += "rounds=" + strconv.FormatUint(rounds, 10) + "$"
	}
	// "!" is outside the crypt alphabet, so the digest can never be produced.
	return prefix + "unknownuserdummy$!"
}

// payUnknownUser spends what verifying a wrong password for a real user
// costs, so the time to a rejection does not say whether the user exists.
func (b *RcptdBackend) payUnknownUser(password string) {
	b.mu.Lock()
	kind, crypt := b.lastKind, b.lastCrypt
	b.mu.Unlock()
	switch kind {
	case kindFast:
		// Real verifications are a single digest; nothing worth imitating.
	case kindShaCrypt:
		_ = passwd.Verify(crypt, password)
	default:
		if dummy := b.dummyHash(); dummy != "" {
			_ = bcrypt.CompareHashAndPassword([]byte(dummy), []byte(password))
		}
	}
}

// dummyHash returns a bcrypt hash at the last seen cost, generated once per
// cost.
func (b *RcptdBackend) dummyHash() string {
	b.mu.Lock()
	cost := b.lastCost
	if cost == 0 {
		cost = defaultDummyCost
	}
	h, ok := b.dummies[cost]
	b.mu.Unlock()
	if ok {
		return h
	}
	// Generated outside the lock (shared with the credential cache): at a
	// high cost this takes seconds, and other logins must not wait on it.
	// Two racing first callers both generate; the second write wins, which
	// is harmless. The cost is capped at maxDummyCost so an absurd stored
	// cost cannot be used to wedge every unknown-user attempt; a real hash
	// above that is already an operational problem for known users.
	if cost > maxDummyCost {
		cost = maxDummyCost
	}
	gen, err := bcrypt.GenerateFromPassword([]byte("calserver-unknown-user-dummy"), cost)
	if err != nil {
		return ""
	}
	b.mu.Lock()
	if b.dummies == nil {
		b.dummies = map[int]string{}
	}
	b.dummies[cost] = string(gen)
	b.mu.Unlock()
	return string(gen)
}

type cacheEntry struct {
	mac    []byte
	expiry time.Time
	// account is what the login resolved to when it was verified, so a hit
	// needs neither the lookup nor the database to name the principal.
	account string
}

// NewRcptdBackend builds a backend with a positive-auth cache of the given
// TTL (0 disables caching). It panics only if the system CSPRNG is unreadable,
// which is unrecoverable.
func NewRcptdBackend(realm, rcptdURL, token string, ttl time.Duration) *RcptdBackend {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		panic("auth: reading CSPRNG for rcptd cache key: " + err.Error())
	}
	return &RcptdBackend{
		Realm: realm,
		URL:   strings.TrimRight(rcptdURL, "/"),
		Token: token,
		ttl:   ttl,
		key:   key,
		cache: map[string]cacheEntry{},
	}
}

func (b *RcptdBackend) client() *http.Client {
	if b.HTTP != nil {
		return b.HTTP
	}
	return &http.Client{Timeout: 5 * time.Second}
}

// name is the backend label in the auth metrics.
func (b *RcptdBackend) name() string {
	if b.file != nil {
		return "passwdfile"
	}
	return "rcptd"
}

func (b *RcptdBackend) Check(r *http.Request) (string, error) {
	username, password, ok := r.BasicAuth()
	if !ok {
		return "", errNoBasic
	}
	username = strings.ToLower(username)
	if len(password) > passwd.MaxPasswordLength {
		// passwd.Verify would refuse it anyway; stopping here also keeps it
		// out of the cache MAC and the unknown-user dummy.
		b.Metrics.AuthAttempt(b.name(), "bad_credentials")
		return "", ErrBadCredentials
	}
	start := time.Now()
	account, outcome, err := b.verify(r.Context(), username, password)
	b.Metrics.ObserveAuthCheck(b.name(), time.Since(start).Seconds())
	if err != nil {
		b.Metrics.AuthAttempt(b.name(), outcome)
		return "", err
	}
	// The principal is the account's, not the login's: a login identity and
	// a master login work in their mailbox's account.
	principal := principalPath(b.PrincipalPrefix, account)
	if b.Provision != nil {
		if err := b.Provision(r.Context(), principal, account); err != nil {
			// Fail closed: an authenticated user with no principal would hit
			// confusing downstream errors, so surface it as an auth failure.
			// Operationally nothing like bad_credentials: a first-login DB
			// write failed, so it gets its own outcome. The database error is
			// logged, never sent to the client.
			b.Metrics.AuthAttempt(b.name(), "provision_error")
			return "", &serverError{msg: "provisioning failed", err: err}
		}
	}
	b.Metrics.AuthAttempt(b.name(), "ok")
	return principal, nil
}

func (b *RcptdBackend) Challenge(h http.Header, _ *http.Request) { basicChallenge(h, b.Realm) }

// verify returns a typed outcome for the attempts metric and, when the
// credentials are not valid, why. "user unknown" and "wrong password"
// deliberately share ErrBadCredentials so the response can't be used to
// enumerate accounts (the metric outcome merges them too — it is aggregate,
// so nothing leaks, but per-user separation stays out on principle).
func (b *RcptdBackend) verify(ctx context.Context, username, password string) (account, outcome string, err error) {
	if account, ok := b.cacheHit(username, password); ok {
		b.Metrics.AuthCacheEvent("hit")
		return account, "ok", nil
	}
	if b.ttl != 0 {
		// Only a real consultation counts: with the cache disabled (ttl 0) a
		// permanent 0% hit rate would read as a broken cache, not a missing one.
		b.Metrics.AuthCacheEvent("miss")
	}

	var hashes []string
	var served string // the account the source names for this login, if it names one
	var status int
	if b.file != nil {
		hashes, served, status, err = b.file.lookup(username)
	} else {
		hashes, served, status, err = b.lookup(ctx, username)
	}
	if err != nil {
		return "", "unavailable", &serverError{msg: "authentication service is unreachable",
			err: errors.Join(ErrUnavailable, err)}
	}
	// The semaphore bounds only the CPU work (bcrypt), never the rcptd
	// round trip above: holding it across a slow rcptd would turn a slow
	// lookup service into an auth outage for everyone.
	var release func() // set below; every path past the select has one
	select {
	case b.sem() <- struct{}{}:
		release = sync.OnceFunc(func() { <-b.verifySem })
		defer release()
	case <-ctx.Done():
		return "", "unavailable", ErrUnavailable
	}
	switch status {
	case http.StatusOK:
		b.noteShape(hashes)
		// fall through to verification
	case http.StatusNotFound:
		b.payUnknownUser(password)
		return "", "bad_credentials", ErrBadCredentials
	case http.StatusServiceUnavailable:
		// Transient CDB fault on rcptd's side; retryable, not a definitive no.
		return "", "unavailable", ErrUnavailable
	case http.StatusUnauthorized:
		// Our own bearer token is wrong — an operator misconfiguration.
		return "", "error", errors.New("authentication service rejected this server's credentials")
	default:
		return "", "error", fmt.Errorf("authentication service returned status %d", status)
	}

	res := passwd.VerifyAny(hashes, password)
	if b.Logger != nil && (res.Unsupported > 0 || len(res.Malformed) > 0) {
		b.Logger.Warn(b.name()+" auth: unusable stored hash(es)",
			"user", username, "unsupported", res.Unsupported, "malformed", res.Malformed)
	}
	if !res.Matched {
		return "", "bad_credentials", ErrBadCredentials
	}
	// The hashing is done; what follows may ask the database, which the
	// semaphore must not wait on any more than on rcptd.
	release()
	account, err = b.resolveAccount(ctx, username, served)
	if errors.Is(err, errBadAccount) {
		// The source's data is wrong for this login; retrying changes nothing.
		return "", "error", err
	}
	if err != nil {
		// Not a guess either way: the wrong answer would put the user in an
		// empty account, or in someone else's.
		return "", "unavailable", &serverError{msg: "the account of this login could not be looked up",
			err: errors.Join(ErrUnavailable, err)}
	}
	b.cacheStore(username, password, account)
	return account, "ok", nil
}

// resolveAccount names the account a verified login works in. served is what
// the source says: the mailbox the login logs into, or "" when it does not
// say (an rcptd without the destuser table), which leaves the login its own
// account, as it always was.
//
// A login identity whose own account exists keeps it (HasAccount). A master
// login never does: it is support access to the mailbox, and an account of
// its own was only ever an empty artefact.
func (b *RcptdBackend) resolveAccount(ctx context.Context, login, served string) (string, error) {
	served = strings.ToLower(strings.TrimSpace(served))
	if served == "" || served == login {
		return login, nil
	}
	if strings.ContainsAny(served, "/\x00\r\n") || len(served) > 320 {
		return "", fmt.Errorf("%w %q for %q", errBadAccount, served, login)
	}
	if isMasterLogin(login) || b.HasAccount == nil {
		return served, nil
	}
	own, err := b.HasAccount(ctx, principalPath(b.PrincipalPrefix, login))
	if err != nil {
		return "", fmt.Errorf("checking for an account of %q: %w", login, err)
	}
	if own {
		return login, nil
	}
	return served, nil
}

// errBadAccount is a served account that cannot name a principal.
var errBadAccount = errors.New("authentication service named an unusable account")

// isMasterLogin reports whether login is "address@suffix": access to the
// mailbox at address, granted by a master password or token. rcptd splits at
// the second "@" (rcptengine/login), so a second "@" is the whole test.
func isMasterLogin(login string) bool { return strings.Count(login, "@") >= 2 }

// authResponse is the subset of rcptd's /auth JSON we consume. allowed_from
// (send-as authorization) is meaningless for CalDAV and intentionally ignored.
type authResponse struct {
	PasswordHashes []string `json:"password_hashes"`
	// Identity is the address the login acts as: the login itself, or for a
	// master login the mailbox address without the suffix.
	Identity string `json:"identity"`
	// Account is the mailbox the login logs into, served where rcptd has
	// the destuser table: itself for a mailbox, the mailbox for a login
	// identity or a master login. Absent from an rcptd without the table.
	Account string `json:"account"`
}

func (b *RcptdBackend) lookup(ctx context.Context, email string) (hashes []string, account string, status int, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		b.URL+"/auth?email="+url.QueryEscape(email), nil)
	if err != nil {
		return nil, "", 0, err
	}
	if b.Token != "" {
		req.Header.Set("Authorization", "Bearer "+b.Token)
	}
	start := time.Now()
	resp, err := b.client().Do(req)
	if err != nil {
		b.Metrics.RcptdRequest("error", time.Since(start).Seconds())
		return nil, "", 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		// Drain a bounded amount so the connection can be reused.
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		b.Metrics.RcptdRequest(rcptdCodeLabel(resp.StatusCode), time.Since(start).Seconds())
		return nil, "", resp.StatusCode, nil
	}
	var ar authResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&ar); err != nil {
		// A 200 whose body doesn't decode (a proxy error page, a broken
		// rcptd) fails every login; counting it as code="200" would keep the
		// rcptd health alert green through the outage.
		b.Metrics.RcptdRequest("error", time.Since(start).Seconds())
		return nil, "", 0, fmt.Errorf("decoding /auth response: %w", err)
	}
	b.Metrics.RcptdRequest("200", time.Since(start).Seconds())
	account = ar.Account
	// Every rcptd names the mailbox behind a master login, as the identity;
	// only one with the destuser table names an account.
	if account == "" && isMasterLogin(email) {
		account = ar.Identity
	}
	return ar.PasswordHashes, account, http.StatusOK, nil
}

// rcptdCodeLabel keeps the code label a closed set: the statuses verify()
// distinguishes stay literal, anything else — the remote server chooses the
// status, so it must not mint series — collapses to "other".
func rcptdCodeLabel(status int) string {
	switch status {
	case http.StatusOK, http.StatusNotFound, http.StatusUnauthorized, http.StatusServiceUnavailable:
		return strconv.Itoa(status)
	}
	return "other"
}

// mac binds an email+password pair to the per-process key. The NUL separator
// keeps ("ab","c") distinct from ("a","bc").
func (b *RcptdBackend) mac(email, password string) []byte {
	h := hmac.New(sha256.New, b.key)
	h.Write([]byte(email))
	h.Write([]byte{0})
	h.Write([]byte(password))
	return h.Sum(nil)
}

// cacheHit returns the account a cached credential resolved to.
func (b *RcptdBackend) cacheHit(email, password string) (account string, ok bool) {
	if b.ttl == 0 {
		return "", false
	}
	want := b.mac(email, password)
	b.mu.Lock()
	defer b.mu.Unlock()
	e, ok := b.cache[email]
	if !ok || time.Now().After(e.expiry) {
		return "", false
	}
	if subtle.ConstantTimeCompare(e.mac, want) != 1 {
		return "", false
	}
	return e.account, true
}

func (b *RcptdBackend) cacheStore(email, password, account string) {
	if b.ttl == 0 {
		return
	}
	now := time.Now()
	b.mu.Lock()
	defer b.mu.Unlock()
	// Drop expired entries so a churn of distinct logins can't grow the map
	// without bound — once per TTL, not per store: the scan holds the lock
	// every login's cache check takes.
	if now.Sub(b.swept) >= b.ttl {
		b.swept = now
		for k, e := range b.cache {
			if now.After(e.expiry) {
				delete(b.cache, k)
			}
		}
	}
	b.cache[email] = cacheEntry{mac: b.mac(email, password), expiry: now.Add(b.ttl), account: account}
}
