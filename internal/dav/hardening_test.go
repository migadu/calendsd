package dav

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// pickyColl refuses to store a file whose content is "invalid", as a
// calendar refuses data that is not a calendar object.
type pickyColl struct{ *memColl }

func (c pickyColl) CreateFile(ctx context.Context, name string, data io.Reader) (string, error) {
	contents, err := io.ReadAll(data)
	if err != nil {
		return "", err
	}
	if string(contents) == "invalid" {
		return "", ErrUnsupportedMediaType("not valid here")
	}
	return c.memColl.CreateFile(ctx, name, strings.NewReader(string(contents)))
}

// A COPY or MOVE that overwrites has to delete the destination first. When
// the copy then fails, the destination must come back.
func TestFailedOverwriteRestoresDestination(t *testing.T) {
	for _, method := range []string{"COPY", "MOVE"} {
		src := &memFile{name: "src.txt", contents: []byte("invalid"), etag: `"s"`}
		dst := &memFile{name: "dst.txt", contents: []byte("precious"), etag: `"d"`}
		other := newMemColl("other", src)
		root := pickyColl{newMemColl("root", other, dst)}
		s := NewServer("/", root)

		req := httptest.NewRequest(method, "/other/src.txt", nil)
		req.Header.Set("Destination", "/dst.txt")
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnsupportedMediaType {
			t.Fatalf("%s of invalid data = %d, want 415: %s", method, rec.Code, rec.Body.String())
		}
		node, err := root.Child(t.Context(), "dst.txt")
		if err != nil {
			t.Fatalf("%s: the overwritten destination is gone: %v", method, err)
		}
		if got := string(node.(*memFile).contents); got != "precious" {
			t.Errorf("%s: destination content = %q, want the original", method, got)
		}
		if !childExists(t, other, "src.txt") {
			t.Errorf("%s: the source was lost too", method)
		}
	}
}

// Line breaks, NUL and invalid UTF-8 are refused in any path, encoded or
// not; the per-user property store keys on a newline never being in one.
func TestPathRejectsLineBreaks(t *testing.T) {
	s := NewServer("/", testRoot())
	for _, uri := range []string{"/a/%0Ab", "/a/%0Db", "/a/%00b", "/a/%FFb"} {
		req := httptest.NewRequest("PROPFIND", uri, nil)
		if _, err := s.Path(req); err == nil || AsError(err).Status != http.StatusBadRequest {
			t.Errorf("Path(%s) error = %v, want 400", uri, err)
		}
	}
	// A Destination header can carry raw bytes the request line cannot.
	if _, err := s.ResolveHref("/a/\xffb"); err == nil || AsError(err).Status != http.StatusBadRequest {
		t.Errorf("ResolveHref of raw invalid UTF-8: error = %v, want 400", err)
	}
	// Everything else stays reachable, other control characters included.
	for _, ok := range []string{"/a/b%20c", "/caf%C3%A9/x.ics", "/a/b@c.d", "/a/b%09c"} {
		if _, err := s.ResolveHref(ok); err != nil {
			t.Errorf("ResolveHref(%q) refused: %v", ok, err)
		}
	}
}

// A file overwritten by a collection copy that fails halfway is not put
// back over the partial result, and that is reported, not silent.
func TestRestoreRefusesOccupiedDestination(t *testing.T) {
	root := newMemColl("root", newMemColl("partial"))
	s := NewServer("/", root)
	core := s.Plugin("core").(*CorePlugin)
	if err := core.restoreFile(t.Context(), "partial", []byte("old")); err == nil {
		t.Error("restore over an occupied destination reported success")
	}
	if err := core.restoreFile(t.Context(), "gone.txt", []byte("old")); err != nil {
		t.Errorf("restore to a free destination: %v", err)
	}
	if !childExists(t, root, "gone.txt") {
		t.Error("restored file missing")
	}
}

func TestBodyLimitByMethod(t *testing.T) {
	s := NewServer("/", testRoot())
	if got := s.bodyLimit("PUT"); got != DefaultMaxRequestBodySize {
		t.Errorf("PUT limit = %d", got)
	}
	if got := s.bodyLimit("REPORT"); got != xmlBodyLimit {
		t.Errorf("REPORT limit = %d, want the request-document cap", got)
	}
	s.MaxRequestBodySize = 1024
	if got := s.bodyLimit("PROPFIND"); got != 1024 {
		t.Errorf("a smaller configured limit must win: %d", got)
	}
}

// Bodies with a declared length queue for the memory budget; they are never
// held in memory beyond it, and one principal never holds more than its
// share of it.
func TestBodyBudgetQueuesDeclaredBodies(t *testing.T) {
	s := NewServer("/", testRoot())
	s.MaxBufferedBodyBytes = 32 << 20 // 8 MiB per principal
	big := func(principal string) *http.Request {
		r := httptest.NewRequest("PUT", "/x", strings.NewReader("x"))
		r.ContentLength = smallBody + 6<<20
		return r.WithContext(ContextWithPrincipal(t.Context(), principal))
	}
	release1, err := s.reserveBody(big("principals/a"), DefaultMaxRequestBodySize)
	if err != nil {
		t.Fatal(err)
	}
	// A second one from the same principal does not fit its share until
	// the first is done...
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := s.reserveBody(big("principals/a").WithContext(
		ContextWithPrincipal(ctx, "principals/a")), DefaultMaxRequestBodySize); err == nil ||
		AsError(err).Status != http.StatusServiceUnavailable {
		t.Fatalf("second large body past the principal's share: %v, want 503", err)
	}
	// ...but another principal's goes straight through.
	releaseB, err := s.reserveBody(big("principals/b"), DefaultMaxRequestBodySize)
	if err != nil {
		t.Fatalf("another principal's body while a holds its share: %v", err)
	}
	releaseB()
	done := make(chan error, 1)
	go func() {
		release, err := s.reserveBody(big("principals/a"), DefaultMaxRequestBodySize)
		if err == nil {
			release()
		}
		done <- err
	}()
	release1()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("queued body after release: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("queued body never got the released budget")
	}
	if b := s.budget(); b.free != 32<<20 || len(b.held) != 0 {
		t.Errorf("budget after all releases: free %d, held %v; want all of it back", b.free, b.held)
	}
	// Ordinary small bodies never touch the budget.
	small := httptest.NewRequest("PUT", "/x", strings.NewReader("x"))
	if _, err := s.reserveBody(small, DefaultMaxRequestBodySize); err != nil || s.budget().free != 32<<20 {
		t.Errorf("small body: err %v, free %d", err, s.budget().free)
	}
}

// A body of unknown length is charged as it is read and refused once the
// principal's share is gone.
func TestBodyBudgetMetersChunkedBodies(t *testing.T) {
	s := NewServer("/", testRoot())
	s.MaxBufferedBodyBytes = bodyShare * 2 * bodyStep // two steps per principal
	chunked := func(n int) *http.Request {
		r := httptest.NewRequest("PUT", "/x", io.NopCloser(strings.NewReader(strings.Repeat("x", n))))
		r.ContentLength = -1
		return r
	}
	r1 := chunked(smallBody + bodyStep + 1) // needs two steps: the whole share
	release1, err := s.reserveBody(r1, DefaultMaxRequestBodySize)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(r1.Body); err != nil {
		t.Fatalf("first chunked body: %v", err)
	}
	r2 := chunked(smallBody + 1)
	release2, _ := s.reserveBody(r2, DefaultMaxRequestBodySize)
	_, err = io.ReadAll(r2.Body)
	var de *Error
	if !errors.As(err, &de) || de.Status != http.StatusServiceUnavailable {
		t.Errorf("chunked body past the share: %v, want 503", err)
	}
	release2()
	release1()
	if b := s.budget(); b.free != bodyShare*2*bodyStep || len(b.held) != 0 {
		t.Errorf("budget after releases: free %d, held %v", b.free, b.held)
	}
}

// A handler's own buffered data counts against the requester's share like a
// request body does: one user's parallel exports and reports cannot add up
// past it, another user's are unaffected, and Release gives it back.
func TestMemoryMeterSharesTheBodyBudget(t *testing.T) {
	s := NewServer("/", testRoot())
	s.MaxBufferedBodyBytes = bodyShare * 2 * bodyStep // two steps per principal
	ctxA, endA := context.WithCancel(ContextWithPrincipal(t.Context(), "principals/a"))
	a := s.MemoryMeter(ctxA)
	if err := a.Add(smallBody); err != nil {
		t.Fatalf("the uncounted first megabyte: %v", err)
	}
	if err := a.Add(2 * bodyStep); err != nil {
		t.Fatalf("up to the principal's share: %v", err)
	}
	second := s.MemoryMeter(ContextWithPrincipal(t.Context(), "principals/a"))
	if err := second.Add(smallBody + 1); err == nil || AsError(err).Status != http.StatusServiceUnavailable {
		t.Errorf("a second response of the same principal past the share: %v, want 503", err)
	}
	if err := s.MemoryMeter(ContextWithPrincipal(t.Context(), "principals/b")).Add(smallBody + 1); err != nil {
		t.Errorf("another principal while a holds its share: %v", err)
	}
	// A client that goes away does not free what the handler still holds.
	endA()
	time.Sleep(20 * time.Millisecond)
	if got := s.budget().held["principals/a"]; got != 2*bodyStep {
		t.Errorf("held after the client disconnected = %d, want it kept until Release", got)
	}
	a.Release()
	a.Release() // harmless twice
	if got := s.budget().held["principals/a"]; got != 0 {
		t.Errorf("held after Release = %d, want 0", got)
	}
}

// With a budget so small that a share is less than one step, a response
// over a megabyte still gets through alone instead of failing for good.
func TestMemoryMeterStepFitsASmallShare(t *testing.T) {
	s := NewServer("/", testRoot())
	s.MaxBufferedBodyBytes = 8 << 20 // a 2 MiB share, half a step
	m := s.MemoryMeter(t.Context())
	defer m.Release()
	if err := m.Add(smallBody + 1); err != nil {
		t.Errorf("a response just over the free megabyte with a small budget: %v", err)
	}
}

// AfterRequest runs when the request has been handled, not when its context
// is cancelled, which a disconnecting client does while the handler works.
func TestAfterRequestRunsWhenServeHTTPReturns(t *testing.T) {
	s := NewServer("/", testRoot())
	probe := &afterRequestProbe{}
	s.AddPlugin(probe)
	ctx, cancel := context.WithCancel(t.Context())
	probe.cancel = cancel
	s.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("OPTIONS", "/", nil).WithContext(ctx))
	if probe.ranDuringRequest {
		t.Error("the callback ran while the request was still being handled")
	}
	if !probe.ran {
		t.Error("the callback did not run when the request ended")
	}
	if AfterRequest(t.Context(), func() {}) {
		t.Error("AfterRequest claimed to register on a context no request made")
	}
}

type afterRequestProbe struct {
	cancel                context.CancelFunc
	ran, ranDuringRequest bool
}

func (*afterRequestProbe) PluginName() string { return "after-request-probe" }
func (*afterRequestProbe) Init(*Server)       {}

func (p *afterRequestProbe) BeforeMethod(_ http.ResponseWriter, r *http.Request) (bool, error) {
	AfterRequest(r.Context(), func() { p.ran = true })
	p.cancel() // the client goes away
	time.Sleep(10 * time.Millisecond)
	p.ranDuringRequest = p.ran
	return true, nil
}
