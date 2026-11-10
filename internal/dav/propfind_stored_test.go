package dav

import (
	"encoding/xml"
	"net/http"
	"testing"
)

// PROPPATCH stores any property nothing else claims, and stored values are
// applied after the hooks. They fill in what nothing computed; they must
// not replace what the server derived from the node.
func TestStoredValueDoesNotReplaceComputedProperty(t *testing.T) {
	owner := xml.Name{Space: "DAV:", Local: "owner"}
	color := xml.Name{Space: "http://apple.com/ns/ical/", Local: "calendar-color"}
	name := xml.Name{Space: "DAV:", Local: "displayname"}
	pf := NewPropFind(t.Context(), "x", []xml.Name{owner, color, name}, 0)

	pf.Handle(owner, func() any { return "/principals/real/" })
	pf.Set(name, "set by a hook", http.StatusOK) // hooks may still force values
	pf.Set(name, "set by a later hook", http.StatusOK)
	if got := pf.Get(name); got != "set by a later hook" {
		t.Errorf("a hook's Set did not replace an earlier one: %v", got)
	}
	pf.StoredOnly()
	pf.Set(color, "#00ff00", http.StatusOK) // the node's own value
	pf.Set(owner, "/principals/forged/", http.StatusOK)
	pf.Set(color, "#ff0000", http.StatusOK) // shared storage, after the node
	pf.Set(name, "stored name", http.StatusOK)

	if got := pf.Get(owner); got != "/principals/real/" {
		t.Errorf("computed {DAV:}owner replaced by a stored value: %v", got)
	}
	if got := pf.Get(color); got != "#00ff00" {
		t.Errorf("an unresolved property = %v, want the first stored value", got)
	}
	if got := pf.Get(name); got != "set by a later hook" {
		t.Errorf("a stored value replaced a resolved property: %v", got)
	}
	// Per-user values replace other stored values, never a computed one.
	_ = pf.Override(func() error {
		pf.Set(color, "#0000ff", http.StatusOK)
		pf.Set(owner, "/principals/forged/", http.StatusOK)
		return nil
	})
	if got := pf.Get(color); got != "#0000ff" {
		t.Errorf("per-user value did not replace the shared one: %v", got)
	}
	if got := pf.Get(owner); got != "/principals/real/" {
		t.Errorf("per-user value replaced a computed property: %v", got)
	}
	// The read gate's 403 still applies to anything.
	pf.Set(owner, nil, http.StatusForbidden)
	if got := pf.Get(owner); got != nil {
		t.Errorf("a non-2xx status must still replace a computed value, got %v", got)
	}
}
