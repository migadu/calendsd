package acl_test

import (
	"strings"
	"testing"

	"github.com/migadu/calendsd/internal/acl"
)

// Two property-search terms on one property both apply under allof. They
// were kept in a map by property name, so one replaced the other and
// "Ann" + "Smith" found every Smith (review-2026-12 D8).
func TestPrincipalPropertySearchKeepsRepeatedTerms(t *testing.T) {
	named := func(uri, name string) acl.Principal {
		p := withEmail(uri, strings.TrimPrefix(uri, "principals/")+"@example.org")
		p.Props[xmlName{Space: "DAV:", Local: "displayname"}] = name
		return p
	}
	backend := &acl.MemoryBackend{Principals: []acl.Principal{
		named("principals/admin", "Admin"),
		named("principals/ann", "Ann Smith"),
		named("principals/annj", "Ann Jones"),
		named("principals/bob", "Bob Smith"),
	}}
	body := `<?xml version="1.0"?><d:principal-property-search xmlns:d="DAV:" test="allof">` +
		`<d:property-search><d:prop><d:displayname/></d:prop><d:match>Ann</d:match></d:property-search>` +
		`<d:property-search><d:prop><d:displayname/></d:prop><d:match>Smith</d:match></d:property-search>` +
		`<d:prop><d:displayname/></d:prop></d:principal-property-search>`
	w := do(t, proxyServer(t, backend, "principals/admin"), "REPORT", "/principals/", body)
	if w.Code != 207 {
		t.Fatalf("REPORT = %d: %s", w.Code, w.Body.String())
	}
	got := w.Body.String()
	if !strings.Contains(got, "/principals/ann/") || strings.Contains(got, "/principals/annj/") || strings.Contains(got, "/principals/bob/") {
		t.Errorf("Ann and Smith found:\n%s", got)
	}
}
