package dav

import (
	"context"
	"io"
	"net/http"
	"sync"
	"time"
)

// The method handlers read a request body whole (a PUT's payload goes
// through the write interceptors, a REPORT's is parsed twice), so every
// in-flight body is held in memory. MaxRequestBodySize bounds one of them;
// nothing bounded their sum, and a few dozen parallel uploads at the cap
// were enough to exhaust the process. bodyBudget bounds the sum, and each
// principal's part of it, so one account cannot take the whole budget (by
// declaring large bodies and sending them slowly, say) and stall every
// other user's uploads.

const (
	// DefaultMaxBufferedBodyBytes is the budget for the request bodies held
	// in memory at once, when a Server does not set MaxBufferedBodyBytes.
	DefaultMaxBufferedBodyBytes = 512 << 20
	// smallBody is the part of every body that is not counted: ordinary
	// calendar and contact traffic stays far below it and never waits.
	smallBody = 1 << 20
	// bodyStep is how much budget a body of unknown length takes at a time.
	bodyStep = 4 << 20
	// xmlBodyLimit caps the body of the methods that carry a request
	// document rather than a resource (PROPFIND, REPORT, MKCOL, ...).
	xmlBodyLimit = 10 << 20
	// bodyShare is the fraction of the budget one principal may hold.
	bodyShare = 4
	// bodyWait is how long a request queues for budget before it is told
	// the server is busy.
	bodyWait = 15 * time.Second
)

type bodyBudget struct {
	mu    sync.Mutex
	free  int64
	share int64            // the most one owner may hold
	held  map[string]int64 // by owner (the principal; "" when there is none)
	wake  chan struct{}    // closed, and replaced, whenever bytes are released
}

func newBodyBudget(total int64) *bodyBudget {
	return &bodyBudget{free: total, share: total / bodyShare, held: map[string]int64{}, wake: make(chan struct{})}
}

// take gives owner n bytes if both the budget and owner's share have them;
// mu is held.
func (b *bodyBudget) take(owner string, n int64) bool {
	if n > b.free || b.held[owner]+n > b.share {
		return false
	}
	b.free -= n
	b.held[owner] += n
	return true
}

func (b *bodyBudget) tryAcquire(owner string, n int64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.take(owner, n)
}

// acquire waits for n bytes of budget, until ctx ends or bodyWait passes.
// A request larger than one owner's share takes the whole share rather than
// waiting forever. It returns what it took, for release.
func (b *bodyBudget) acquire(ctx context.Context, owner string, n int64) (int64, error) {
	n = min(n, b.share)
	ctx, cancel := context.WithTimeout(ctx, bodyWait)
	defer cancel()
	for {
		b.mu.Lock()
		if b.take(owner, n) {
			b.mu.Unlock()
			return n, nil
		}
		wake := b.wake
		b.mu.Unlock()
		select {
		case <-wake:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
}

func (b *bodyBudget) release(owner string, n int64) {
	if n <= 0 {
		return
	}
	b.mu.Lock()
	b.free += n
	if b.held[owner] -= n; b.held[owner] <= 0 {
		delete(b.held, owner)
	}
	close(b.wake)
	b.wake = make(chan struct{})
	b.mu.Unlock()
}

// errServerBusy answers a request whose body the server has no memory
// budget for right now.
func errServerBusy() *Error {
	e := davError(http.StatusServiceUnavailable, "ServiceUnavailable",
		"The server is handling too many large requests; retry shortly")
	e.RetryAfter = 5 * time.Second
	return e
}

// bodyLimit is the largest body the method may send.
func (s *Server) bodyLimit(method string) int64 {
	limit := s.MaxRequestBodySize
	if limit <= 0 {
		limit = DefaultMaxRequestBodySize
	}
	if method != http.MethodPut && method != http.MethodPost {
		limit = min(limit, xmlBodyLimit)
	}
	return limit
}

func (s *Server) budget() *bodyBudget {
	s.budgetOnce.Do(func() {
		total := s.MaxBufferedBodyBytes
		if total <= 0 {
			total = DefaultMaxBufferedBodyBytes
		}
		s.bodyBudget = newBodyBudget(total)
	})
	return s.bodyBudget
}

// reserveBody accounts r's body against the budget, for the request's
// principal, and returns the func that gives it back when the request is
// done. A body with a declared length is reserved in full before any of it
// is read, queueing for up to bodyWait; one without (chunked) is charged as
// it is read and refused with 503 once the budget runs out, since requests
// that each held part of what they need could otherwise wait on one another.
func (s *Server) reserveBody(r *http.Request, limit int64) (release func(), err error) {
	if r.Body == nil || r.Body == http.NoBody || r.ContentLength == 0 {
		return func() {}, nil
	}
	b, owner := s.budget(), Principal(r.Context())
	if r.ContentLength > 0 {
		// Over the limit: the MaxBytesReader refuses it, nothing is buffered.
		if r.ContentLength <= smallBody || r.ContentLength > limit {
			return func() {}, nil
		}
		held, err := b.acquire(r.Context(), owner, r.ContentLength-smallBody)
		if err != nil {
			return nil, errServerBusy()
		}
		return func() { b.release(owner, held) }, nil
	}
	metered := &meteredBody{ReadCloser: r.Body, budget: b, owner: owner}
	r.Body = metered
	return metered.release, nil
}

// meteredBody charges a body of unknown length to the budget as it is read.
type meteredBody struct {
	io.ReadCloser
	budget *bodyBudget
	owner  string
	read   int64
	held   int64
}

func (m *meteredBody) Read(p []byte) (int, error) {
	n, err := m.ReadCloser.Read(p)
	m.read += int64(n)
	for m.read > smallBody+m.held {
		if !m.budget.tryAcquire(m.owner, bodyStep) {
			return n, errServerBusy()
		}
		m.held += bodyStep
	}
	return n, err
}

func (m *meteredBody) release() {
	m.budget.release(m.owner, m.held)
	m.held = 0
}
