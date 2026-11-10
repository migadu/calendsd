package dav

import (
	"log/slog"
	"strconv"

	"encoding/xml"

	davxml "github.com/migadu/calendsd/internal/dav/xml"
	"github.com/migadu/calendsd/internal/quota"
)

// HandleQuotaProps serves the RFC 4331 quota properties of a collection
// owned by owner: {DAV:}quota-used-bytes, what the owner stores in all
// their calendars and address books together, and
// {DAV:}quota-available-bytes, what is left under their limit (0 once they
// are at or over it). The figures are the owner's, not the collection's:
// the limit is on the account, so every collection of it reports the same
// pair, which is what RFC 4331 asks of collections sharing one quota. An
// unlimited owner has no quota-available-bytes; the RFC reads its absence
// as "no limit known", where any number would be wrong.
//
// The caller decides which nodes get them. They must be nodes only the
// owner, their delegates and administrators can read: the ACL plugin has
// by now refused every property of a node the requester may not read, and
// nothing here checks again.
//
// Both properties are part of allprop, so a home listing asks for them on
// every collection. The Enforcer answers from its remembered figure; the
// sum runs at most once a minute per owner. For that reason an allprop
// request is answered for the requester's own collections only: an
// administrator listing the calendar root with allprop would otherwise run
// one sum per home in it. Someone else's figures are served when they are
// asked for by name.
func HandleQuotaProps(pf *PropFind, q *quota.Enforcer, owner string) {
	if !q.Active() || owner == "" {
		return
	}
	if pf.IsAllProps() && Principal(pf.Context()) != owner {
		return
	}
	var (
		asked bool
		usage quota.Usage
		limit quota.Limit
		err   error
	)
	status := func() bool {
		if !asked {
			asked = true
			if usage, limit, err = q.Status(pf.Context(), owner); err != nil {
				// The property is left unresolved rather than failing the
				// whole PROPFIND over a figure that is only informative.
				slog.WarnContext(pf.Context(), "quota properties: reading usage", "principal", owner, "err", err)
			}
		}
		return err == nil
	}
	pf.Handle(xml.Name{Space: davxml.NSDav, Local: "quota-used-bytes"}, func() any {
		if !status() {
			return nil
		}
		return strconv.FormatInt(usage.Bytes, 10)
	})
	pf.Handle(xml.Name{Space: davxml.NSDav, Local: "quota-available-bytes"}, func() any {
		if !status() || limit.Unlimited() {
			return nil
		}
		return strconv.FormatInt(limit.Available(usage.Bytes), 10)
	})
}
