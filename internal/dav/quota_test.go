package dav

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/migadu/calendsd/internal/quota"
)

// A quota refusal, from whichever layer and however wrapped, is answered
// 507 Insufficient Storage with the RFC 4331 precondition and the message
// that says which limit; it is not mistaken for a server failure.
func TestQuotaErrorIs507WithPrecondition(t *testing.T) {
	refusal := &quota.Error{Message: "The storage quota of this account is exceeded. Delete events or contacts to free space."}
	for _, err := range []error{refusal, fmt.Errorf("storing the object: %w", refusal)} {
		de := AsError(err)
		if de.Status != http.StatusInsufficientStorage || de.Message != refusal.Message || de.Cause() != nil {
			t.Errorf("AsError(%v) = %d %q (cause %v)", err, de.Status, de.Message, de.Cause())
		}
		if len(de.Precondition) != 1 || de.Precondition[0].Space != "DAV:" || de.Precondition[0].Local != "quota-not-exceeded" {
			t.Errorf("precondition = %v, want {DAV:}quota-not-exceeded", de.Precondition)
		}
	}

	w := httptest.NewRecorder()
	NewServer("/", nil).WriteError(w, refusal)
	body := w.Body.String()
	if w.Code != http.StatusInsufficientStorage {
		t.Fatalf("status = %d", w.Code)
	}
	for _, want := range []string{
		`<quota-not-exceeded xmlns="DAV:">`,
		`<exception xmlns="urn:calendsd">InsufficientStorage</exception>`,
		"Delete events or contacts to free space.",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("507 body lacks %q:\n%s", want, body)
		}
	}
}

// fullColl is a collection whose owner is at their storage quota: it takes
// no new file, except from a write marked as the server's own.
type fullColl struct{ *memColl }

func (c fullColl) CreateFile(ctx context.Context, name string, data io.Reader) (string, error) {
	if !quota.IsExempt(ctx) {
		return "", &quota.Error{Message: "the account is full"}
	}
	return c.memColl.CreateFile(ctx, name, data)
}

// A COPY or MOVE that overwrites deletes the destination first. When the
// copy is then refused for quota, putting the destination back is a create
// too, for an account that is full: it must not be refused in turn, or the
// failed request costs the user the object it was aimed at.
func TestFailedOverwriteRestoresDestinationOfFullAccount(t *testing.T) {
	for _, method := range []string{"COPY", "MOVE"} {
		src := &memFile{name: "src.txt", contents: []byte("new"), etag: `"s"`}
		dst := &memFile{name: "dst.txt", contents: []byte("precious"), etag: `"d"`}
		other := newMemColl("other", src)
		root := fullColl{newMemColl("root", other, dst)}
		s := NewServer("/", root)

		req := httptest.NewRequest(method, "/other/src.txt", nil)
		req.Header.Set("Destination", "/dst.txt")
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != http.StatusInsufficientStorage {
			t.Fatalf("%s into a full account = %d, want 507: %s", method, rec.Code, rec.Body.String())
		}
		node, err := root.Child(t.Context(), "dst.txt")
		if err != nil {
			t.Fatalf("%s: the overwritten destination was not put back: %v", method, err)
		}
		if got := string(node.(*memFile).contents); got != "precious" {
			t.Errorf("%s: destination content = %q, want the original", method, got)
		}
	}
}
