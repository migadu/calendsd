// Package adminapi is the account API: a small machine-to-machine HTTP API
// through which the mailbox control panel soft-deletes, restores and purges
// calendar accounts (docs/design/ACCOUNT-API-PLAN.md §3), and reads and sets
// each domain's cross-domain sharing policy (docs/cross-domain-sharing.md §7).
//
// It exposes account lifecycle and the sharing policy only. Passwords,
// properties and provisioning stay with `calctl` and its panel. Every
// request needs the bearer token and has to come from an allowed address;
// the listener is plain HTTP and belongs on a private network.
package adminapi

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/migadu/calendsd/internal/metrics"
	"github.com/migadu/calendsd/internal/storage"
)

// Store is the storage the API needs; *storage.AdminWrites satisfies it.
type Store interface {
	ScheduleDelete(ctx context.Context, username string, retainDays int, reason string) error
	CancelDelete(ctx context.Context, username string) error
	DeleteUserCascade(ctx context.Context, username string) error
	AccountStatus(ctx context.Context, username string) (*storage.AccountDetail, error)
	Accounts(ctx context.Context, f storage.AccountFilter, limit, offset int) ([]storage.Account, int, error)
	Ping(ctx context.Context) error
}

// SharingStore is the storage of the sharing endpoints; *storage.DomainPolicy
// satisfies it.
type SharingStore interface {
	SharingPolicy(ctx context.Context, domain string) (storage.SharingPolicy, error)
	SetSharingPolicy(ctx context.Context, p storage.SharingPolicy) (storage.SharingPolicy, error)
	ForgetDomain(ctx context.Context, domain string) error
	ListSharingPolicies(ctx context.Context, limit, offset int, after string) ([]storage.SharingPolicy, int, error)
}

// Options configures New.
type Options struct {
	// APIKey is the bearer token every request must carry. Required.
	APIKey string
	// AllowedHosts are the client addresses that may connect, as IP
	// addresses or CIDR prefixes. Empty allows loopback only.
	AllowedHosts []string
	// RetentionDays is the soft-delete window when a request gives none.
	RetentionDays int
	// Sharing serves the /admin/domains/{domain}/sharing and /admin/sharing
	// endpoints. Without it they are not routed (404).
	Sharing SharingStore
	Logger  *slog.Logger
	Metrics *metrics.Set
}

const (
	defaultLimit = 100
	maxLimit     = 1000
	// maxDays bounds ?days: a typo must not park an account for centuries.
	maxDays = 3650
	// maxReason bounds ?reason, which is stored and shown to operators.
	maxReason = 200
	// maxPolicyBody bounds a PUT body: 50 partners of 253 bytes and some.
	maxPolicyBody = 64 << 10
)

type handler struct {
	store   Store
	sharing SharingStore
	keySum  [sha256.Size]byte
	allowed []netip.Prefix // empty: loopback only
	days    int
	log     *slog.Logger
	metrics *metrics.Set
}

// New builds the API handler. It refuses an empty key, an unusable retention
// window and an AllowedHosts entry it cannot parse, so a misconfiguration
// stops the server at startup instead of opening or closing the API quietly.
func New(store Store, o Options) (http.Handler, error) {
	if o.APIKey == "" {
		return nil, errors.New("admin api: api_key is required")
	}
	if o.RetentionDays <= 0 {
		return nil, fmt.Errorf("admin api: retention days must be positive, got %d", o.RetentionDays)
	}
	h := &handler{
		store:   store,
		sharing: o.Sharing,
		keySum:  sha256.Sum256([]byte(o.APIKey)),
		days:    o.RetentionDays,
		log:     o.Logger,
		metrics: o.Metrics,
	}
	if h.log == nil {
		h.log = slog.Default()
	}
	for _, entry := range o.AllowedHosts {
		p, err := parseHost(entry)
		if err != nil {
			return nil, fmt.Errorf("admin api: allowed_hosts entry %q: %w", entry, err)
		}
		h.allowed = append(h.allowed, p)
	}

	mux := http.NewServeMux()
	endpoints := map[string]string{}
	route := func(pattern, endpoint string, fn func(http.ResponseWriter, *http.Request) int) {
		endpoints[pattern] = endpoint
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			h.count(endpoint, fn(w, r))
		})
	}
	route("GET /admin/health", "health", h.health)
	route("GET /admin/accounts", "list", h.list)
	route("GET /admin/domains/{domain}/accounts", "domain_list", h.list)
	route("GET /admin/accounts/{email}/exists", "exists", h.exists)
	route("GET /admin/accounts/{email}", "get", h.get)
	route("DELETE /admin/accounts/{email}", "delete", h.delete)
	route("POST /admin/accounts/{email}/restore", "restore", h.restore)
	if h.sharing != nil {
		route("GET /admin/domains/{domain}/sharing", "sharing_get", h.getSharing)
		route("PUT /admin/domains/{domain}/sharing", "sharing_put", h.putSharing)
		route("DELETE /admin/domains/{domain}/sharing", "sharing_forget", h.forgetSharing)
		route("GET /admin/sharing", "sharing_list", h.listSharing)
	}
	route("/", "other", func(w http.ResponseWriter, r *http.Request) int {
		return writeError(w, http.StatusNotFound, "not found")
	})
	// The checks run in front of the mux, not inside its handlers: the mux
	// answers some requests itself (a redirect for an unclean path, 405 for
	// a wrong method), and nothing may be answered before the address and
	// the token have been checked.
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if status, ok := h.check(w, r); !ok {
			endpoint := "other"
			if _, pattern := mux.Handler(r); endpoints[pattern] != "" {
				endpoint = endpoints[pattern]
			}
			h.count(endpoint, status)
			return
		}
		mux.ServeHTTP(w, r)
	}), nil
}

// parseHost reads one allowed_hosts entry: an address or a CIDR prefix.
func parseHost(entry string) (netip.Prefix, error) {
	if p, err := netip.ParsePrefix(entry); err == nil {
		return p.Masked(), nil
	}
	a, err := netip.ParseAddr(entry)
	if err != nil {
		return netip.Prefix{}, errors.New("not an IP address or CIDR prefix")
	}
	a = a.Unmap()
	return netip.PrefixFrom(a, a.BitLen()), nil
}

func (h *handler) count(endpoint string, status int) {
	h.metrics.AdminAPIRequest(endpoint, strconv.Itoa(status/100)+"xx")
}

// check passes only a request from an allowed address that carries the
// token; otherwise it answers and returns the status it sent. The address is
// checked first, so a caller outside the list learns nothing about the
// token. It is the TCP peer: forwarding headers are not consulted, since
// anyone who can connect can set them.
func (h *handler) check(w http.ResponseWriter, r *http.Request) (int, bool) {
	if !h.allowedAddr(r.RemoteAddr) {
		h.refused(r, http.StatusForbidden, "client address not allowed")
		return writeError(w, http.StatusForbidden, "client address not allowed"), false
	}
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	sum := sha256.Sum256([]byte(token))
	// Comparing digests keeps the comparison constant-time whatever the
	// length of the token presented.
	if !ok || subtle.ConstantTimeCompare(sum[:], h.keySum[:]) != 1 {
		h.refused(r, http.StatusUnauthorized, "missing or wrong bearer token")
		w.Header().Set("WWW-Authenticate", "Bearer")
		return writeError(w, http.StatusUnauthorized, "missing or wrong bearer token"), false
	}
	return 0, true
}

func (h *handler) allowedAddr(remote string) bool {
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		return false
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	addr = addr.Unmap().WithZone("")
	if len(h.allowed) == 0 {
		return addr.IsLoopback()
	}
	for _, p := range h.allowed {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

// refused logs a request that was turned away. The path is left out: it
// holds an address, and an unauthenticated caller chooses it.
func (h *handler) refused(r *http.Request, status int, reason string) {
	h.log.Warn("admin api refused", "client", r.RemoteAddr, "method", r.Method, "status", status, "reason", reason)
}

// audit records one write that took effect.
func (h *handler) audit(r *http.Request, action, account string, kv ...any) {
	h.log.Info("admin api write", append([]any{"action", action, "account", account, "client", r.RemoteAddr}, kv...)...)
}

func writeJSON(w http.ResponseWriter, status int, v any) int {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
	return status
}

func writeError(w http.ResponseWriter, status int, msg string) int {
	return writeJSON(w, status, map[string]string{"error": msg})
}

// fail maps a storage error to a status. Only the refusals a caller can act
// on are named; anything else is a 500 whose cause goes to the log.
func (h *handler) fail(w http.ResponseWriter, r *http.Request, err error) int {
	var invalid *storage.InvalidPolicyError
	switch {
	case errors.As(err, &invalid):
		return writeError(w, http.StatusBadRequest, invalid.Reason)
	case errors.Is(err, storage.ErrInvalidUsername):
		return writeError(w, http.StatusBadRequest, "invalid address")
	case errors.Is(err, storage.ErrInvalidFilter):
		return writeError(w, http.StatusBadRequest, "status must be active or deleted")
	case errors.Is(err, storage.ErrNoPrincipal):
		return writeError(w, http.StatusNotFound, "no such account")
	case errors.Is(err, storage.ErrNotScheduled):
		return writeError(w, http.StatusConflict, "account is not deleted")
	}
	h.log.Error("admin api storage failure", "method", r.Method, "client", r.RemoteAddr, "err", err)
	return writeError(w, http.StatusInternalServerError, "internal error")
}

// account reads the {email} path value as a calserver username. A login is
// lowercased before it becomes a principal, so the address is matched
// lowercased. An account an operator created in mixed case exists only under
// that spelling, so the address as given wins when it names an account.
func (h *handler) account(r *http.Request) (string, bool) {
	email := r.PathValue("email")
	if email == "" || len(email) > 320 || strings.ContainsFunc(email, func(c rune) bool {
		return c == '/' || c <= 0x20 || c == 0x7f
	}) {
		return "", false
	}
	lower := strings.ToLower(email)
	if lower != email {
		if st, err := h.store.AccountStatus(r.Context(), email); err == nil && st.Exists {
			return email, true
		}
	}
	return lower, true
}

type accountJSON struct {
	Email        string     `json:"email"`
	Principal    string     `json:"principal"`
	Deleted      bool       `json:"deleted"`
	DeletedAt    *time.Time `json:"deleted_at"`
	PurgeAfter   *time.Time `json:"purge_after"`
	Reason       string     `json:"reason,omitempty"`
	Calendars    *int       `json:"calendars,omitempty"`
	AddressBooks *int       `json:"address_books,omitempty"`
}

func toJSON(a storage.Account) accountJSON {
	j := accountJSON{Email: a.Username, Principal: a.Principal, Deleted: a.Deleted, Reason: a.Reason}
	if a.Deleted {
		deletedAt, purgeAfter := a.DeletedAt.UTC(), a.PurgeAfter.UTC()
		j.DeletedAt, j.PurgeAfter = &deletedAt, &purgeAfter
	}
	return j
}

func (h *handler) health(w http.ResponseWriter, r *http.Request) int {
	if err := h.store.Ping(r.Context()); err != nil {
		h.log.Error("admin api health", "err", err)
		return writeError(w, http.StatusServiceUnavailable, "database unreachable")
	}
	return writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// exists never answers 404: "no such account" is an answer, not an error.
func (h *handler) exists(w http.ResponseWriter, r *http.Request) int {
	email, ok := h.account(r)
	if !ok {
		return writeError(w, http.StatusBadRequest, "invalid address")
	}
	st, err := h.store.AccountStatus(r.Context(), email)
	if err != nil {
		return h.fail(w, r, err)
	}
	return writeJSON(w, http.StatusOK, map[string]bool{"exists": st.Exists, "deleted": st.Deleted})
}

func (h *handler) get(w http.ResponseWriter, r *http.Request) int {
	email, ok := h.account(r)
	if !ok {
		return writeError(w, http.StatusBadRequest, "invalid address")
	}
	st, err := h.store.AccountStatus(r.Context(), email)
	if err != nil {
		return h.fail(w, r, err)
	}
	if !st.Exists {
		return writeError(w, http.StatusNotFound, "no such account")
	}
	j := toJSON(st.Account)
	j.Calendars, j.AddressBooks = &st.Calendars, &st.AddressBooks
	return writeJSON(w, http.StatusOK, j)
}

// list serves both listings; the domain one carries a {domain} path value.
func (h *handler) list(w http.ResponseWriter, r *http.Request) int {
	q := r.URL.Query()
	// after is a username, the last of the previous page.
	limit, offset, after, msg := paging(q, 320)
	if msg != "" {
		return writeError(w, http.StatusBadRequest, msg)
	}
	f := storage.AccountFilter{Status: q.Get("status"), Domain: r.PathValue("domain"), After: after}
	accounts, total, err := h.store.Accounts(r.Context(), f, limit, offset)
	if err != nil {
		return h.fail(w, r, err)
	}
	out := make([]accountJSON, 0, len(accounts))
	for _, a := range accounts {
		out = append(out, toJSON(a))
	}
	return writeJSON(w, http.StatusOK, map[string]any{"accounts": out, "total": total})
}

// paging reads a listing's limit, offset and after, or says what is wrong
// with them. after, the last entry of the previous page, is only ever
// compared, so it needs no more checking than its length.
func paging(q url.Values, maxAfter int) (limit, offset int, after, msg string) {
	limit = defaultLimit
	if s := q.Get("limit"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 || n > maxLimit {
			return 0, 0, "", fmt.Sprintf("limit must be between 1 and %d", maxLimit)
		}
		limit = n
	}
	if s := q.Get("offset"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 0 {
			return 0, 0, "", "offset must not be negative"
		}
		offset = n
	}
	after = q.Get("after")
	if len(after) > maxAfter {
		return 0, 0, "", fmt.Sprintf("after must be at most %d bytes", maxAfter)
	}
	if after != "" && offset != 0 {
		return 0, 0, "", "after and offset cannot be combined"
	}
	return limit, offset, after, ""
}

// delete soft-deletes, or with ?purge=true removes the account and its data
// now.
func (h *handler) delete(w http.ResponseWriter, r *http.Request) int {
	email, ok := h.account(r)
	if !ok {
		return writeError(w, http.StatusBadRequest, "invalid address")
	}
	q := r.URL.Query()
	switch q.Get("purge") {
	case "", "false":
	case "true":
		if err := h.store.DeleteUserCascade(r.Context(), email); err != nil {
			return h.fail(w, r, err)
		}
		h.audit(r, "purge", email)
		return writeJSON(w, http.StatusOK, map[string]string{"message": "account purged"})
	default:
		return writeError(w, http.StatusBadRequest, "purge must be true or false")
	}

	// ScheduleDelete reports a non-positive window with an untyped error,
	// which would surface as a 500; the range is checked here instead.
	days := h.days
	if s := q.Get("days"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 || n > maxDays {
			return writeError(w, http.StatusBadRequest, fmt.Sprintf("days must be between 1 and %d", maxDays))
		}
		days = n
	}
	reason := q.Get("reason")
	if len(reason) > maxReason {
		return writeError(w, http.StatusBadRequest, fmt.Sprintf("reason must be at most %d bytes", maxReason))
	}
	if err := h.store.ScheduleDelete(r.Context(), email, days, reason); err != nil {
		return h.fail(w, r, err)
	}
	h.audit(r, "delete", email, "days", days)
	resp := map[string]any{"message": "account scheduled for deletion"}
	// The write is done; a failed read-back only costs the caller the date.
	if st, err := h.store.AccountStatus(r.Context(), email); err == nil && st.Deleted {
		resp["purge_after"] = st.PurgeAfter.UTC()
	}
	return writeJSON(w, http.StatusOK, resp)
}

func (h *handler) restore(w http.ResponseWriter, r *http.Request) int {
	email, ok := h.account(r)
	if !ok {
		return writeError(w, http.StatusBadRequest, "invalid address")
	}
	if err := h.store.CancelDelete(r.Context(), email); err != nil {
		// CancelDelete cannot tell "not deleted" from "no such account".
		if errors.Is(err, storage.ErrNotScheduled) {
			if st, serr := h.store.AccountStatus(r.Context(), email); serr == nil && !st.Exists {
				return writeError(w, http.StatusNotFound, "no such account")
			}
		}
		return h.fail(w, r, err)
	}
	h.audit(r, "restore", email)
	return writeJSON(w, http.StatusOK, map[string]string{"message": "account restored"})
}
