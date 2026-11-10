package dav

import "context"

// principalState carries the authenticated principal — and the request-scoped
// submission credential used to send mail as them — through one request. It is
// a mutable holder injected by ServeHTTP before the beforeMethod hooks run, so
// the auth plugin can set them and later hooks can read them — per request,
// since plugin instances are shared across requests.
type principalState struct {
	principal string
	// secret is the plaintext credential the principal presented (the Basic
	// password), stashed by the auth plugin so iMIP can authenticate to the mail
	// submission server as the logged-in user. Request-scoped only: never
	// logged, never persisted, dropped when the request ends. Empty for logins
	// that carry no reusable plaintext (Digest, fixed-principal test logins).
	secret string
	// principals memoizes the requester's principal set (itself plus its
	// groups) for the request, keyed by the principal it was computed for;
	// every node of a multi-object response needs it for its ACL check.
	principals    []string
	principalsFor string
	// values holds what plugins memoize for the request (a prefetch of
	// stored properties, say), keyed by a type of the plugin's own.
	values map[any]any
	// done are run when ServeHTTP returns (AfterRequest).
	done []func()
}

// AfterRequest registers fn to run when the request ctx belongs to has been
// handled, whatever its outcome. It reports false, registering nothing,
// for a context ServeHTTP did not make.
//
// It is for cleaning up what a plugin keeps per request. The request's
// context being cancelled is not the same moment: that also happens when
// the client disconnects, while the handler is still at work.
func AfterRequest(ctx context.Context, fn func()) bool {
	s, ok := ctx.Value(principalKey{}).(*principalState)
	if !ok {
		return false
	}
	s.done = append(s.done, fn)
	return true
}

// runAfterRequest runs what AfterRequest registered, last first.
func runAfterRequest(ctx context.Context) {
	if s, ok := ctx.Value(principalKey{}).(*principalState); ok {
		for i := len(s.done) - 1; i >= 0; i-- {
			s.done[i]()
		}
		s.done = nil
	}
}

// RequestValue returns what SetRequestValue stored under key for this
// request, or false when nothing is held or no request holder is present.
func RequestValue(ctx context.Context, key any) (any, bool) {
	if s, ok := ctx.Value(principalKey{}).(*principalState); ok {
		v, ok := s.values[key]
		return v, ok
	}
	return nil, false
}

// SetRequestValue memoizes value under key for the rest of the request. A
// no-op without a request holder (a context not made by ServeHTTP).
func SetRequestValue(ctx context.Context, key, value any) {
	if s, ok := ctx.Value(principalKey{}).(*principalState); ok {
		if s.values == nil {
			s.values = map[any]any{}
		}
		s.values[key] = value
	}
}

// RequestPrincipals returns the principal set memoized for the request's
// current principal by SetRequestPrincipals, or false when none is held.
func RequestPrincipals(ctx context.Context) ([]string, bool) {
	s, ok := ctx.Value(principalKey{}).(*principalState)
	if !ok || s.principalsFor == "" || s.principalsFor != s.principal {
		return nil, false
	}
	return s.principals, true
}

// SetRequestPrincipals memoizes the current principal's set for the rest of
// the request. A no-op when no holder is present or no principal is set.
func SetRequestPrincipals(ctx context.Context, principals []string) {
	if s, ok := ctx.Value(principalKey{}).(*principalState); ok && s.principal != "" {
		s.principals, s.principalsFor = principals, s.principal
	}
}

type principalKey struct{}

// withPrincipalState injects an empty principal holder.
func withPrincipalState(ctx context.Context) context.Context {
	return context.WithValue(ctx, principalKey{}, &principalState{})
}

// SetPrincipal records the authenticated principal for this request.
func SetPrincipal(ctx context.Context, principal string) {
	if s, ok := ctx.Value(principalKey{}).(*principalState); ok {
		s.principal = principal
	}
}

// Principal returns the authenticated principal path for this request, or
// "" when unauthenticated.
func Principal(ctx context.Context) string {
	if s, ok := ctx.Value(principalKey{}).(*principalState); ok {
		return s.principal
	}
	return ""
}

// SetSubmissionSecret records the plaintext credential the authenticated
// principal presented, so send-as-logged-in-user delivery (iMIP) can
// authenticate to the mail submission server as them. It lives only in the
// request-scoped holder and must never be logged or persisted. A no-op when no
// holder is present.
func SetSubmissionSecret(ctx context.Context, secret string) {
	if s, ok := ctx.Value(principalKey{}).(*principalState); ok {
		s.secret = secret
	}
}

// SubmissionSecret returns the credential set by SetSubmissionSecret, or "" if
// none was stashed — an unauthenticated request, or a login mechanism that
// carries no reusable plaintext (Digest, fixed-principal test logins).
func SubmissionSecret(ctx context.Context) string {
	if s, ok := ctx.Value(principalKey{}).(*principalState); ok {
		return s.secret
	}
	return ""
}

// ContextWithPrincipal returns a context carrying principal as the
// authenticated principal, for server-internal callers that act on a
// principal's behalf outside an HTTP request. The WebDAV-Push worker uses it
// to re-check {DAV:}read via the ACL plugin before dispatching a notification,
// reproducing the principal state ServeHTTP installs on a real request.
func ContextWithPrincipal(ctx context.Context, principal string) context.Context {
	ctx = withPrincipalState(ctx)
	SetPrincipal(ctx, principal)
	return ctx
}
