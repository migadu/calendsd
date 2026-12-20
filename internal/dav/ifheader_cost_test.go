package dav

import (
	"net/http/httptest"
	"strings"
	"testing"
)

// etagCountingFile counts the reads of its ETag.
type etagCountingFile struct {
	*memFile
	reads int
}

func (f *etagCountingFile) ETag() string {
	f.reads++
	return f.memFile.ETag()
}

// An If header naming one resource in every clause reads its ETag once.
// Before, each of the 64 clauses looked the resource up and read it again
// (review-2026-12 D3).
func TestIfHeaderReadsEachETagOnce(t *testing.T) {
	file := &etagCountingFile{memFile: &memFile{name: "file.txt", contents: []byte("old"), etag: `"tag1"`}}
	s := NewServer("/", newMemColl("root", file))
	// Every list must hold, so each is evaluated.
	header := strings.Repeat(`</file.txt> (["tag1"]) `, maxIfLists)
	req := httptest.NewRequest("PUT", "/file.txt", strings.NewReader("new"))
	req.Header.Set("If", header)
	rec := httptest.NewRecorder()
	file.reads = 0
	s.ServeHTTP(rec, req)
	if rec.Code >= 400 {
		t.Fatalf("PUT = %d: %s", rec.Code, rec.Body.String())
	}
	if file.reads > 3 {
		t.Errorf("the ETag was read %d times for %d clauses", file.reads, maxIfLists)
	}
}
