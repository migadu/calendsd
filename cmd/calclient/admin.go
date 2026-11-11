package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/migadu/calendsd/internal/quota"
	"github.com/migadu/calendsd/internal/storage"
)

// The quota console: a page under /admin/ for the operators to look up what
// an account stores and to set, change and remove storage limits, per user
// and per email domain. It is what `calctl quota` does, from a browser.
//
// It has no login of its own. It is served on a listener of its own, which
// must be a loopback address, and the web server in front puts it behind
// its Basic Auth, the way the other operator sites are (the ops_web_users
// of the deployment): /admin* goes to this listener and to nothing else, and
// nothing else is proxied to it. So a request that arrives here has been let
// in by the front, and one that did not come through it came from the
// machine itself. The name the front authenticated is passed along in
// X-Remote-User and is only ever written to the log.
//
// A browser can also reach the listener without the front, on the machine
// itself or through a forwarded port, and then any page could aim a name of
// its own at 127.0.0.1 and be "the same origin" as the console. So every
// request must be addressed to a loopback name (see loopbackHost); the front
// proxies with the upstream's address as Host and says in X-Forwarded-Host
// which site the browser asked for.
//
// The browser sends that Basic Auth with every request to the site, also
// with one another site makes it send. A forged read tells the forger
// nothing, since they cannot see the answer, but it costs a query, so the
// API refuses one the browser marks as coming from another site (see
// crossSiteAPIRead). Changing something is refused unless the request came
// from a page of the console's own origin (see sameOriginWrite). That
// origin is the calendar site's: a script running in the calendar app in an
// operator's browser would pass. Serving the console under a host name of
// its own is what would close that.

// quotaStore is what the console needs of storage.Quota.
type quotaStore interface {
	Report(ctx context.Context, limits quota.Limits, principalURI string) (*storage.QuotaReport, error)
	Top(ctx context.Context, n int) ([]storage.QuotaUser, error)
	Overrides(ctx context.Context) ([]storage.QuotaOverride, error)
	SetOverride(ctx context.Context, scope, name string, maxBytes int64) error
	RemoveOverrideRow(ctx context.Context, scope, name string) (bool, error)
}

// adminRequestTimeout bounds one request of the console. The largest-accounts
// listing reads every object row once, which is slow on a large database but
// must not hang a connection forever.
const adminRequestTimeout = 60 * time.Second

// maxTop is the most accounts the largest-accounts listing returns.
const maxTop = 200

type quotaAdmin struct {
	store  quotaStore
	limits quota.Limits
	assets http.FileSystem
}

// checkAdminAddr refuses a listen address for the console that is not
// loopback: it has no login, so it may only be reachable through the front
// that has one.
func checkAdminAddr(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("invalid -admin-addr %q: %w", addr, err)
	}
	if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return fmt.Errorf("-admin-addr %q is not a loopback address: the quota console has no login of its own and must only be reachable through the web server that puts one in front of it", addr)
	}
	return nil
}

// handler is the console's routes.
func (a *quotaAdmin) handler() http.Handler {
	mux := http.NewServeMux()
	static := noCacheAssets(http.FileServer(a.assets))
	mux.Handle("GET /admin/", static)
	// The page's modules import the escaping templates from /shared/. In
	// production those come from the client's own listener; serving them
	// here too lets the console work when it is opened directly.
	mux.Handle("GET /shared/", static)
	mux.Handle("GET /admin", http.RedirectHandler("/admin/", http.StatusFound))
	mux.HandleFunc("GET /admin/api/user", a.user)
	mux.HandleFunc("GET /admin/api/overrides", a.overrides)
	mux.HandleFunc("GET /admin/api/top", a.top)
	mux.HandleFunc("POST /admin/api/override", a.setOverride)
	return a.guard(mux)
}

// guard sets the headers every response of the console carries and refuses
// a write that did not come from its own page.
func (a *quotaAdmin) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Cache-Control", "no-store")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		if !loopbackHost(r.Host) {
			writeAdminError(w, http.StatusMisdirectedRequest, "The quota console is not served under this name.")
			return
		}
		write := r.Method != http.MethodGet && r.Method != http.MethodHead
		if (write && !sameOriginWrite(r)) || (!write && crossSiteAPIRead(r)) {
			writeAdminError(w, http.StatusForbidden, "This request did not come from the quota console.")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), adminRequestTimeout)
		defer cancel()
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// loopbackHost reports whether a Host header names this machine by a loopback
// name: localhost or a loopback address, with or without a port. A page that
// points its own name at 127.0.0.1 arrives with that name as Host and is
// turned away, whatever else it sends.
func loopbackHost(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// crossSiteAPIRead reports whether a read of the API was caused by another
// site, as far as the browser tells. The other site cannot see the answer,
// but it can make the browser ask, with the operator's login attached, and
// the largest-accounts listing reads every object row: asked for in a loop,
// that is load on the database. The pages themselves may be linked to.
func crossSiteAPIRead(r *http.Request) bool {
	if !strings.HasPrefix(r.URL.Path, "/admin/api/") {
		return false
	}
	site := r.Header.Get("Sec-Fetch-Site")
	return site != "" && site != "same-origin" && site != "none"
}

// sameOriginWrite reports whether a state-changing request can only have
// been sent by the console's own script. The browser attaches the site's
// Basic Auth to any request to it, whoever caused it, so the credentials
// prove nothing about that. Three things do, and all are required:
//
//   - a JSON body: a form on another site cannot post one;
//   - the X-Calclient-Admin header: a page of another origin cannot set a
//     custom header without a CORS preflight, which is never answered here;
//   - where the browser says so (Sec-Fetch-Site, Origin), that the request
//     is same-origin. The origin is compared with the site the browser
//     asked for: X-Forwarded-Host when the front proxied the request (it
//     sets that header itself, and a request that did not come through it
//     has already had to name a loopback host), else Host.
func sameOriginWrite(r *http.Request) bool {
	if r.Header.Get("X-Calclient-Admin") != "1" {
		return false
	}
	if ct, _, _ := strings.Cut(r.Header.Get("Content-Type"), ";"); strings.TrimSpace(strings.ToLower(ct)) != "application/json" {
		return false
	}
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" {
		return false
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		site := r.Header.Get("X-Forwarded-Host")
		if site == "" {
			site = r.Host
		}
		_, host, found := strings.Cut(origin, "://")
		if !found || !strings.EqualFold(host, site) {
			return false
		}
	}
	return true
}

func writeAdminJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeAdminError(w http.ResponseWriter, status int, message string) {
	writeAdminJSON(w, status, map[string]string{"error": message})
}

// fail answers a request that could not be served. A database error is
// logged and not shown: its text names tables and hosts.
func (a *quotaAdmin) fail(w http.ResponseWriter, r *http.Request, what string, err error) {
	if errors.Is(err, storage.ErrNoPrincipal) {
		writeAdminError(w, http.StatusNotFound, "There is no such account.")
		return
	}
	slog.Error("quota console: "+what, "err", err, "path", r.URL.Path)
	writeAdminError(w, http.StatusInternalServerError, "The database could not be read.")
}

// principalsOf turns what an operator types for a user, a login name or
// address, into the principal URIs to try: as typed, and lower-cased when
// that differs. Logins are normally lower-case and operators paste addresses
// in any case; an account that is stored with capitals is still found, and
// found first.
func principalsOf(user string) []string {
	user = strings.TrimPrefix(strings.TrimSpace(user), "principals/")
	if user == "" || strings.ContainsAny(user, "/ \t\r\n") {
		return nil
	}
	out := []string{"principals/" + user}
	if lower := strings.ToLower(user); lower != user {
		out = append(out, "principals/"+lower)
	}
	return out
}

// user answers what one account stores and which limit applies to it.
func (a *quotaAdmin) user(w http.ResponseWriter, r *http.Request) {
	principals := principalsOf(r.URL.Query().Get("name"))
	if principals == nil {
		writeAdminError(w, http.StatusBadRequest, "Give the account's login, for example alice@example.org.")
		return
	}
	var report *storage.QuotaReport
	var err error
	for _, principal := range principals {
		if report, err = a.store.Report(r.Context(), a.limits, principal); !errors.Is(err, storage.ErrNoPrincipal) {
			break
		}
	}
	if err != nil {
		a.fail(w, r, "reading an account", err)
		return
	}
	writeAdminJSON(w, http.StatusOK, report)
}

// overrides lists every override, with the default they override.
func (a *quotaAdmin) overrides(w http.ResponseWriter, r *http.Request) {
	list, err := a.store.Overrides(r.Context())
	if err != nil {
		a.fail(w, r, "listing overrides", err)
		return
	}
	if list == nil {
		list = []storage.QuotaOverride{}
	}
	writeAdminJSON(w, http.StatusOK, map[string]any{
		"defaultBytes": a.limits.MaxUserBytes,
		"overrides":    list,
	})
}

// top lists the accounts that store the most.
func (a *quotaAdmin) top(w http.ResponseWriter, r *http.Request) {
	n := 20
	if v := r.URL.Query().Get("n"); v != "" {
		parsed, err := strconv.Atoi(v)
		if err != nil || parsed < 1 {
			writeAdminError(w, http.StatusBadRequest, "n must be a positive number.")
			return
		}
		n = min(parsed, maxTop)
	}
	users, err := a.store.Top(r.Context(), n)
	if err != nil {
		a.fail(w, r, "listing the largest accounts", err)
		return
	}
	if users == nil {
		users = []storage.QuotaUser{}
	}
	writeAdminJSON(w, http.StatusOK, map[string]any{"users": users})
}

// overrideRequest sets or removes one override. Size is what an operator
// types: a byte count, or a number with a K, M or G suffix; "0" means
// unlimited. Remove removes the override instead, and then Name is the
// stored name exactly as the listing gave it: whatever is in the table can
// be removed, also a row another tool wrote in a form this page would not.
type overrideRequest struct {
	Scope  string `json:"scope"` // "user" or "domain"
	Name   string `json:"name"`  // a login, or an email domain
	Size   string `json:"size"`
	Remove bool   `json:"remove"`
}

func (a *quotaAdmin) setOverride(w http.ResponseWriter, r *http.Request) {
	var req overrideRequest
	body, err := io.ReadAll(io.LimitReader(r.Body, 4<<10))
	if err != nil || json.Unmarshal(body, &req) != nil {
		writeAdminError(w, http.StatusBadRequest, "The request is not valid JSON.")
		return
	}
	if req.Scope != storage.QuotaScopeUser && req.Scope != storage.QuotaScopeDomain {
		writeAdminError(w, http.StatusBadRequest, "The scope must be user or domain.")
		return
	}
	// Who did it is what the front authenticated; here it is a name for
	// the log and nothing is decided by it.
	by := r.Header.Get("X-Remote-User")

	if req.Remove {
		name := req.Name
		if name == "" {
			writeAdminError(w, http.StatusBadRequest, "Name the override to remove.")
			return
		}
		removed, err := a.store.RemoveOverrideRow(r.Context(), req.Scope, name)
		if err != nil {
			a.fail(w, r, "removing an override", err)
			return
		}
		slog.Info("quota console: override removed", "scope", req.Scope, "name", name, "by", by, "existed", removed)
		writeAdminJSON(w, http.StatusOK, map[string]any{"removed": removed})
		return
	}

	// An empty size is a mistake, never a removal: a slip of the space bar
	// must not take a domain's limit away.
	maxBytes, err := quota.ParseSize(strings.TrimSpace(req.Size))
	if strings.TrimSpace(req.Size) == "" || err != nil {
		writeAdminError(w, http.StatusBadRequest, "The size must be a byte count or a number with a K, M or G suffix; 0 means unlimited.")
		return
	}
	var names []string
	if req.Scope == storage.QuotaScopeUser {
		if names = principalsOf(req.Name); names == nil {
			writeAdminError(w, http.StatusBadRequest, "Give the account's login, for example alice@example.org.")
			return
		}
	} else {
		domain := strings.ToLower(strings.TrimSpace(req.Name))
		if domain == "" || strings.ContainsAny(domain, "@/ \t\r\n") || !strings.Contains(domain, ".") {
			writeAdminError(w, http.StatusBadRequest, "Give an email domain, for example example.org.")
			return
		}
		names = []string{domain}
	}
	var name string
	for _, name = range names {
		if err = a.store.SetOverride(r.Context(), req.Scope, name, maxBytes); !errors.Is(err, storage.ErrNoPrincipal) {
			break
		}
	}
	if err != nil {
		a.fail(w, r, "setting an override", err)
		return
	}
	slog.Info("quota console: override set", "scope", req.Scope, "name", name, "max_bytes", maxBytes, "by", by)
	writeAdminJSON(w, http.StatusOK, map[string]any{"name": name, "maxBytes": maxBytes})
}
