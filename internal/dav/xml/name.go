// Package davxml implements the WebDAV XML layer: clark-notation names,
// request parsing, multistatus serialization, and the canonicalizer used by
// corpus comparison.
package davxml

import (
	"encoding/xml"
	"fmt"
	"strings"
)

// Well-known namespaces.
const (
	NSDav            = "DAV:"
	NSCalDAV         = "urn:ietf:params:xml:ns:caldav"
	NSCardDAV        = "urn:ietf:params:xml:ns:carddav"
	NSCalendarServer = "http://calendarserver.org/ns/"
	// NSCalendsd names calendsd's own extensions: the exception and message
	// of an error body, its properties (email-address, read-only,
	// quota-limit-bytes, free-busy-visibility, tempFile), the calendar-name
	// of a share invitation and its pseudo-principals
	// (docs/design/CALENDSD-NAMES-PLAN.md).
	NSCalendsd = "urn:calendsd"
)

// calendsd's own properties that more than one package names.
var (
	// PropEmailAddress is a principal's primary email address. It is
	// searchable in principal-property-search.
	PropEmailAddress = xml.Name{Space: NSCalendsd, Local: "email-address"}
	// PropReadOnly marks a calendar shared with the current user read-only.
	PropReadOnly = xml.Name{Space: NSCalendsd, Local: "read-only"}
)

// Clark formats a name in clark notation: {DAV:}response.
func Clark(n xml.Name) string {
	return "{" + n.Space + "}" + n.Local
}

// ParseClark parses clark notation into an xml.Name.
func ParseClark(s string) (xml.Name, error) {
	if !strings.HasPrefix(s, "{") {
		return xml.Name{}, fmt.Errorf("not a clark-notation name: %q", s)
	}
	end := strings.Index(s, "}")
	if end < 0 || end == len(s)-1 {
		return xml.Name{}, fmt.Errorf("not a clark-notation name: %q", s)
	}
	return xml.Name{Space: s[1:end], Local: s[end+1:]}, nil
}
