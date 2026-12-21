package carddav

import (
	"bytes"
	"context"
	"encoding/xml"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	vcard "github.com/emersion/go-vcard"

	"github.com/migadu/calendsd/internal/acl"
	"github.com/migadu/calendsd/internal/dav"
	davxml "github.com/migadu/calendsd/internal/dav/xml"
	"github.com/migadu/calendsd/internal/pathutil"
	"github.com/migadu/calendsd/internal/quota"
)

// NSCardDAV is the CardDAV namespace.
const NSCardDAV = "urn:ietf:params:xml:ns:carddav"

var (
	nameAddressBook = xml.Name{Space: NSCardDAV, Local: "addressbook"}
	nameAddressData = xml.Name{Space: NSCardDAV, Local: "address-data"}
	nameQuery       = xml.Name{Space: NSCardDAV, Local: "addressbook-query"}
	nameMultiget    = xml.Name{Space: NSCardDAV, Local: "addressbook-multiget"}
)

// Plugin implements the CardDAV protocol layer.
type Plugin struct {
	// Quota supplies the storage limits: the largest vCard an address book
	// takes ({CARDDAV:}max-resource-size), the check a COPY or MOVE makes
	// before it removes anything, and the RFC 4331 quota properties. Nil
	// applies the default card size and serves no quota properties.
	Quota *quota.Enforcer

	server *dav.Server
}

func (p *Plugin) PluginName() string { return "carddav" }

func (p *Plugin) Init(s *dav.Server) {
	p.server = s
	s.AddResourceTypeMapping(func(n dav.Node) []xml.Name {
		if _, ok := n.(*AddressBook); ok {
			return []xml.Name{nameAddressBook}
		}
		return nil
	})
}

func (p *Plugin) Features() []string { return []string{"addressbook"} }

// PropFind provides the CardDAV properties.
func (p *Plugin) PropFind(pf *dav.PropFind, node dav.Node) error {
	card := func(local string) xml.Name { return xml.Name{Space: NSCardDAV, Local: local} }

	if ph, isPrincipal := node.(acl.PrincipalHolder); isPrincipal {
		pf.Handle(card("addressbook-home-set"), func() any {
			_, name := pathutil.Split(ph.PrincipalURL())
			return davxml.Href{p.server.Href("addressbooks/"+name) + "/"}
		})
		pf.Handle(card("principal-address"), func() any { return nil })
	}
	if _, isBook := node.(*AddressBook); isBook {
		pf.Handle(card("supported-address-data"), func() any {
			return davxml.Raw(`<card:address-data-type content-type="text/vcard" version="3.0"/>` +
				`<card:address-data-type content-type="text/vcard" version="4.0"/>`)
		})
		pf.Handle(card("supported-collation-set"), func() any {
			return davxml.Raw(`<card:supported-collation>i;ascii-casemap</card:supported-collation>` +
				`<card:supported-collation>i;octet</card:supported-collation>` +
				`<card:supported-collation>i;unicode-casemap</card:supported-collation>`)
		})
		// Advertised only while there is a limit; RFC 6352 §6.2.3 reads
		// the property's absence as "any size".
		pf.Handle(card("max-resource-size"), func() any {
			if max := p.Quota.Limits().MaxContactBytes; max > 0 {
				return strconv.FormatInt(max, 10)
			}
			return nil
		})
	}
	// The owner's usage and what is left of their quota (calendars and
	// contacts together), on their home and on each of their address books.
	switch n := node.(type) {
	case *AddressBookHome:
		dav.HandleQuotaProps(pf, p.Quota, n.Owner())
	case *AddressBook:
		dav.HandleQuotaProps(pf, p.Quota, n.Owner())
	}
	if c, isCard := node.(*Card); isCard {
		pf.Handle(nameAddressData, func() any {
			return string(c.Data())
		})
	}
	return nil
}

// InterceptWrite validates vCard bodies on PUT/create with ValidateCard, the
// check the contacts API applies too: a body that is not exactly one vCard
// with a UID is rejected with 415 rather than stored raw, and one over
// max-resource-size with 403. Only writes whose parent is an address book are
// inspected; anything else is left to other handlers.
func (p *Plugin) InterceptWrite(r *http.Request, path string, data []byte, isNew bool) ([]byte, error) {
	book, name, isBook := p.addressBookOf(r.Context(), path)
	if !isBook {
		return data, nil // not an address-book object write
	}
	if max := p.Quota.Limits().MaxContactBytes; max > 0 && int64(len(data)) > max {
		// Only an oversized body asks what it replaces: a card over the
		// limit from before there was one may be saved again as long as it
		// does not grow.
		var stored int64
		if existing, err := book.Child(r.Context(), name); err == nil {
			if c, isCard := existing.(*Card); isCard {
				stored = c.Size()
			}
		}
		if err := CheckCardSize(int64(len(data)), stored, max); err != nil {
			return nil, cardTooLarge(max)
		}
	}
	// The body becomes UTF-8 before it is read (dav.EnsureUTF8).
	data, err := dav.EnsureUTF8(data)
	if err != nil {
		return nil, dav.ErrUnsupportedMediaType(
			"This resource only supports valid vCard or jCard data. Parse error: %s", err)
	}
	if _, err := ValidateCard(data); err != nil {
		return nil, dav.ErrUnsupportedMediaType(
			"This resource only supports valid vCard or jCard data. Parse error: %s", err)
	}
	return data, nil
}

// cardTooLarge is the 403 for a vCard over the size limit, carrying the RFC
// 6352 {CARDDAV:}max-resource-size precondition.
func cardTooLarge(max int64) error {
	e := dav.ErrForbidden("The vCard exceeds the maximum resource size of %d bytes", max)
	e.Precondition = []xml.Name{{Space: NSCardDAV, Local: "max-resource-size"}}
	return e
}

// addressBookOf resolves the address book that path names a card of.
func (p *Plugin) addressBookOf(ctx context.Context, path string) (*AddressBook, string, bool) {
	parentPath, name := pathutil.Split(path)
	parent, err := p.server.Tree.NodeForPath(ctx, parentPath)
	if err != nil {
		return nil, "", false
	}
	book, isBook := parent.(*AddressBook)
	return book, name, isBook
}

// ValidateCopy implements dav.CopyValidator: a COPY or MOVE of a file into
// an address book stores a card there, and a PUT's limits must hold for it
// too. Both are asked here, before the destination is removed to make way:
// storage would refuse a copy over the quota just the same, but only after
// an overwritten card was gone.
//
// The size limit applies to a COPY, which makes a second card. A MOVE
// carries a card the server already holds, which does not grow by changing
// books, so one stored before the limit existed may still be moved; and
// between two books of one owner it leaves their total as it was, so the
// total is not held against it either (see quota.Transfer).
//
// The card's form is not checked again: the bytes are a card this server
// already stores, and its owner must be able to move it as it is.
func (p *Plugin) ValidateCopy(r *http.Request, destination string, data []byte) error {
	ctx := r.Context()
	book, name, isBook := p.addressBookOf(ctx, destination)
	if !isBook {
		return nil
	}
	size := int64(len(data))
	if r.Method != "MOVE" {
		if max := p.Quota.Limits().MaxContactBytes; CheckCardSize(size, 0, max) != nil {
			return cardTooLarge(max)
		}
	}
	if !p.Quota.Active() {
		return nil
	}
	// What the copy overwrites is gone by the time it is stored, and is
	// counted out of the total it is held to.
	var overwritten int64
	if existing, err := book.Child(ctx, name); err == nil {
		if c, isCard := existing.(*Card); isCard {
			overwritten = c.Size()
		}
	}
	var moved quota.Transfer
	if r.Method == "MOVE" {
		if source, err := p.server.Path(r); err == nil {
			if from, _, isBook := p.addressBookOf(ctx, source); isBook {
				owner, err := p.Quota.Owner(ctx, quota.Collection{Kind: quota.Contacts, ID: from.Info.ID})
				if err == nil && owner != "" {
					moved = quota.Transfer{Owner: owner, Bytes: size}
					dav.SetRequestValue(ctx, quota.TransferKey{}, moved)
				}
			}
		}
	}
	return p.Quota.CheckAddObject(ctx, quota.Collection{Kind: quota.Contacts, ID: book.Info.ID}, size, moved, overwritten)
}

// SupportedReports advertises the CardDAV reports.
func (p *Plugin) SupportedReports(node dav.Node, path string) []xml.Name {
	switch node.(type) {
	case *AddressBook, *Card:
		return []xml.Name{nameMultiget, nameQuery}
	}
	return nil
}

// Report implements dav.ReportHandler.
func (p *Plugin) Report(name xml.Name, body []byte, path string, w http.ResponseWriter, r *http.Request) (bool, error) {
	switch name {
	case nameQuery:
		return true, p.addressbookQueryReport(body, path, w, r)
	case nameMultiget:
		return true, p.multigetReport(body, w, r)
	}
	return false, nil
}

// HandleMethod serves the ?export VCF download (GET on an address book).
func (p *Plugin) Methods(ctx context.Context, path string) []string { return nil }

func (p *Plugin) HandleMethod(w http.ResponseWriter, r *http.Request) (bool, error) {
	if r.Method != "GET" || !r.URL.Query().Has("export") {
		return false, nil
	}
	path, err := p.server.Path(r)
	if err != nil {
		return false, nil
	}
	node, err := p.server.Tree.NodeForPath(r.Context(), path)
	if err != nil {
		return false, nil
	}
	book, isBook := node.(*AddressBook)
	if !isBook {
		return false, nil
	}
	cards, err := book.backend.Cards(r.Context(), book.Info.ID)
	if err != nil {
		return true, err
	}
	var out bytes.Buffer
	for _, c := range cards {
		out.Write(normalizeVCard(c.CardData))
		if !bytes.HasSuffix(c.CardData, []byte("\n")) {
			out.WriteString("\r\n")
		}
	}
	filename := exportFilenameRe.ReplaceAllString(book.Name(), "") + "-" + time.Now().Format("2006-01-02") + ".vcf"
	h := w.Header()
	h.Set("Content-Type", "text/directory")
	h.Set("Content-Disposition", `attachment; filename="`+filename+`"`)
	w.WriteHeader(http.StatusOK)
	_, err = w.Write(out.Bytes())
	return true, err
}

var exportFilenameRe = regexp.MustCompile(`[^a-zA-Z0-9-_ ]`)

// normalizeVCard ensures CRLF endings.
func normalizeVCard(data []byte) []byte {
	s := strings.ReplaceAll(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n", "\r\n")
	return []byte(s)
}

func (p *Plugin) addressbookQueryReport(body []byte, path string, w http.ResponseWriter, r *http.Request) error {
	query, err := parseAddressbookQuery(body)
	if err != nil {
		return dav.ErrBadRequest("%s", err)
	}
	node, err := p.server.Tree.NodeForPath(r.Context(), path)
	if err != nil {
		return err
	}

	var matches []string
	truncated := false
	switch n := node.(type) {
	case *AddressBook:
		cards, err := n.Children(r.Context())
		if err != nil {
			return err
		}
		for _, child := range cards {
			c, isCard := child.(*Card)
			if !isCard || !query.match(c.Data()) {
				continue
			}
			if query.limit > 0 && len(matches) == query.limit {
				truncated = true // a match past the limit exists
				break
			}
			matches = append(matches, path+"/"+c.Name())
		}
	case *Card:
		if query.match(n.Data()) {
			matches = append(matches, path)
		}
	}
	var extra []davxml.Response
	if truncated {
		// RFC 6352 §8.6.1: a result cut at the client's limit says so with
		// a 507 response for the request URI.
		extra = append(extra, davxml.Response{
			Href:   p.server.Href(path) + "/",
			Status: http.StatusInsufficientStorage,
			Error:  xml.Name{Space: davxml.NSDav, Local: "number-of-matches-within-limits"},
		})
	}
	return p.writeCardResponses(r.Context(), w, matches, query.props, query.addrData, extra...)
}

func (p *Plugin) multigetReport(body []byte, w http.ResponseWriter, r *http.Request) error {
	query, err := parseAddressbookMultiget(body)
	if err != nil {
		return dav.ErrBadRequest("%s", err)
	}
	var paths []string
	for _, href := range query.hrefs {
		// Normalize each href through the same base-stripping logic as the
		// request path (gopath.Clean + base-prefix enforcement + percent-
		// decoding) rather than a bare TrimPrefix, so encoded and absolute-URL
		// hrefs resolve and out-of-mount hrefs are rejected.
		path, err := p.server.ResolveHref(href)
		if err != nil {
			continue
		}
		paths = append(paths, path)
	}
	return p.writeCardResponses(r.Context(), w, paths, query.props, query.addrData)
}

// convertResponseAddressData rewrites the {CARDDAV:}address-data property of a
// response with its version-converted / property-filtered form.
func convertResponseAddressData(resp *davxml.Response, spec *addressDataSpec) error {
	for pi := range resp.Propstats {
		ps := &resp.Propstats[pi]
		if ps.Status != http.StatusOK {
			continue
		}
		for i, prop := range ps.Props {
			if prop.Name != nameAddressData {
				continue
			}
			text, isText := prop.Value.(davxml.Text)
			if !isText {
				continue
			}
			converted, err := convertCardData([]byte(text), spec)
			if err != nil {
				return dav.ErrBadRequest("The vCard object could not be converted: %s", err)
			}
			ps.Props[i].Value = davxml.Text(converted)
		}
	}
	return nil
}

func (p *Plugin) writeCardResponses(ctx context.Context, w http.ResponseWriter, paths []string, props []xml.Name, spec *addressDataSpec, extra ...davxml.Response) error {
	ms := &davxml.MultiStatus{}
	for _, cardPath := range paths {
		responses, err := p.server.PropertiesForPath(ctx, cardPath, props, 0)
		if err != nil {
			if dav.IsNotFound(err) {
				ms.Responses = append(ms.Responses, davxml.Response{
					Href:   p.server.Href(cardPath),
					Status: http.StatusNotFound,
				})
				continue
			}
			return err
		}
		for _, resp := range responses {
			if spec != nil {
				if err := convertResponseAddressData(&resp, spec); err != nil {
					return err
				}
			}
			ms.Responses = append(ms.Responses, resp)
		}
	}
	ms.Responses = append(ms.Responses, extra...)
	w.Header().Set("Vary", "Brief,Prefer")
	return p.server.WriteMultiStatus(w, ms)
}

// decodeVCard parses vCard bytes.
func decodeVCard(data []byte) (vcard.Card, error) {
	return vcard.NewDecoder(bytes.NewReader(data)).Decode()
}
