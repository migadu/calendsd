package storage_test

// Storage quotas through the full server over real Postgres: every DAV
// method that adds bytes, what each refusal looks like to a client, the
// quota properties, and scheduling for accounts at their limit. On the
// quotaDB fixture (quota_test.go). Each request gets a freshly composed
// server, so nothing is remembered between them and every answer is what
// the database says; what the Enforcer remembers within one process is
// covered in internal/quota and quota_test.go. Skips when the dev DB is
// absent.

import (
	"database/sql"
	"fmt"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/migadu/calendsd/internal/quota"
	"github.com/migadu/calendsd/internal/server"
)

// davAs sends one request as principal to a server composed with limits,
// in which principals/admin is an administrator.
func davAs(t *testing.T, db *sql.DB, limits quota.Limits, principal, method, path, body string, header ...string) *httptest.ResponseRecorder {
	t.Helper()
	srv := server.NewLoggedIn(db, server.Config{BaseURI: "/", Limits: &limits,
		AdminPrincipals: []string{"principals/admin"}}, principal)
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	return w
}

// wantStatus fails unless w has the status; for a refusal it also checks
// that the body carries the precondition a client recognises it by.
func wantStatus(t *testing.T, what string, w *httptest.ResponseRecorder, status int, precondition string) {
	t.Helper()
	if w.Code != status {
		t.Errorf("%s = %d, want %d:\n%.600s", what, w.Code, status, w.Body.String())
		return
	}
	if precondition != "" && !strings.Contains(w.Body.String(), precondition) {
		t.Errorf("%s: body lacks %s:\n%.600s", what, precondition, w.Body.String())
	}
}

const (
	quotaNotExceeded = "quota-not-exceeded"
	maxResourceSize  = "max-resource-size"
)

// Every DAV path that adds bytes is held to the owner's total: PUT, the
// Add-Member POST, COPY, MOVE into another owner's calendar, for calendars
// and for address books; and to the collection counts: MKCALENDAR and
// extended MKCOL. Each refusal is a 507 carrying {DAV:}quota-not-exceeded
// and a message naming the limit. A refused request changes nothing.
func TestDAVWritesHeldToQuota(t *testing.T) {
	f := quotaDB(t, "calserver_quota_dav")
	limits := quota.Limits{MaxUserBytes: 3000, MaxCalendars: 2, MaxAddressBooks: 2}
	as := func(principal, method, path, body string, header ...string) *httptest.ResponseRecorder {
		t.Helper()
		return davAs(t, f.db, limits, principal, method, path, body, header...)
	}
	alice := func(method, path, body string, header ...string) *httptest.ResponseRecorder {
		t.Helper()
		return as(qAlice, method, path, body, header...)
	}
	ics, vcf := []string{"Content-Type", "text/calendar"}, []string{"Content-Type", "text/vcard"}

	// Collections first, so the tests below have a second calendar.
	wantStatus(t, "second calendar", alice("MKCALENDAR", "/calendars/alice/second", ""), 201, "")
	w := alice("MKCALENDAR", "/calendars/alice/third", "")
	wantStatus(t, "third calendar", w, 507, quotaNotExceeded)
	if !strings.Contains(w.Body.String(), "2 calendars") {
		t.Errorf("the refusal does not say which limit:\n%s", w.Body.String())
	}
	mkcol := func(name string) *httptest.ResponseRecorder {
		return alice("MKCOL", "/addressbooks/alice/"+name,
			`<?xml version="1.0"?><d:mkcol xmlns:d="DAV:" xmlns:card="urn:ietf:params:xml:ns:carddav"><d:set><d:prop>`+
				`<d:resourcetype><d:collection/><card:addressbook/></d:resourcetype></d:prop></d:set></d:mkcol>`,
			"Content-Type", "application/xml")
	}
	wantStatus(t, "second address book", mkcol("second"), 201, "")
	wantStatus(t, "third address book (extended MKCOL)", mkcol("third"), 507, quotaNotExceeded)
	wantStatus(t, "third address book (plain MKCOL)", alice("MKCOL", "/addressbooks/alice/plain", ""), 507, quotaNotExceeded)
	if n := countWhere(t, f.db, `addressbooks WHERE principaluri = 'principals/alice'`); n != 2 {
		t.Errorf("alice has %d address books after the refusals, want 2", n)
	}

	// Objects. 1200 + 400 + 400 of events and 600 of contacts: 2600 of 3000.
	wantStatus(t, "PUT e1", alice("PUT", "/calendars/alice/default/e1.ics", string(eventOfSize("e1", 1200)), ics...), 201, "")
	wantStatus(t, "PUT e2", alice("PUT", "/calendars/alice/default/e2.ics", string(eventOfSize("e2", 400)), ics...), 201, "")
	wantStatus(t, "PUT x", alice("PUT", "/calendars/alice/second/x.ics", string(eventOfSize("x", 400)), ics...), 201, "")
	wantStatus(t, "PUT c1", alice("PUT", "/addressbooks/alice/contacts/c1.vcf", string(cardOfSize("c1", 600)), vcf...), 201, "")

	w = alice("PUT", "/calendars/alice/default/e3.ics", string(eventOfSize("e3", 401)), ics...)
	wantStatus(t, "PUT of an event past the total", w, 507, quotaNotExceeded)
	for _, want := range []string{"InsufficientStorage", "2600 bytes of the 3000 bytes", "Delete events or contacts to free space"} {
		if !strings.Contains(w.Body.String(), want) {
			t.Errorf("507 body lacks %q:\n%s", want, w.Body.String())
		}
	}
	wantStatus(t, "PUT of a card past the total",
		alice("PUT", "/addressbooks/alice/contacts/c2.vcf", string(cardOfSize("c2", 401)), vcf...), 507, quotaNotExceeded)
	wantStatus(t, "Add-Member POST past the total",
		alice("POST", "/calendars/alice/default/;add-member", string(eventOfSize("e4", 401)), ics...), 507, quotaNotExceeded)
	// Bob may write into alice's calendar; the bytes would be hers.
	wantStatus(t, "sharee's PUT into the owner's full account",
		as(qBob, "PUT", "/calendars/bob/alice-shared/b1.ics", string(eventOfSize("b1", 401)), ics...), 507, quotaNotExceeded)

	// Updates: not growing is fine, growing past the total is not.
	wantStatus(t, "same-size update", alice("PUT", "/calendars/alice/default/e1.ics", string(eventOfSize("e1", 1200)), ics...), 204, "")
	wantStatus(t, "growing update within the total", alice("PUT", "/calendars/alice/default/e1.ics", string(eventOfSize("e1", 1600)), ics...), 204, "")
	wantStatus(t, "growing update past the total", alice("PUT", "/calendars/alice/default/e1.ics", string(eventOfSize("e1", 1601)), ics...), 507, quotaNotExceeded)
	wantStatus(t, "growing card update past the total",
		alice("PUT", "/addressbooks/alice/contacts/c1.vcf", string(cardOfSize("c1", 601)), vcf...), 507, quotaNotExceeded)
	if u := usageOf(t, f.db, qAlice); u.Bytes != 3000 || u.Objects != 4 {
		t.Fatalf("alice stores %d bytes in %d objects after the refusals, want exactly 3000 in 4", u.Bytes, u.Objects)
	}

	// COPY makes a second object: refused, with PUT's own answer, before
	// anything at the destination is touched.
	wantStatus(t, "COPY at the total", alice("COPY", "/calendars/alice/default/e2.ics", "",
		"Destination", "/calendars/alice/second/e2-copy.ics"), 507, quotaNotExceeded)
	wantStatus(t, "COPY of a card at the total", alice("COPY", "/addressbooks/alice/contacts/c1.vcf", "",
		"Destination", "/addressbooks/alice/second/c1-copy.vcf"), 507, quotaNotExceeded)
	// Even one that overwrites, when what it stores is larger than what it
	// replaces: the overwritten object stays.
	wantStatus(t, "COPY of a larger object over a smaller one at the total", alice("COPY", "/calendars/alice/default/e1.ics", "",
		"Destination", "/calendars/alice/second/x.ics", "Overwrite", "T"), 507, quotaNotExceeded)
	if got := alice("GET", "/calendars/alice/second/x.ics", "").Body.String(); got != string(eventOfSize("x", 400)) {
		t.Errorf("the destination of a refused COPY was changed or removed:\n%.200s", got)
	}
	// One that replaces an object with one no larger does not make the
	// total larger, and goes through.
	wantStatus(t, "COPY over an object of the same size at the total", alice("COPY", "/calendars/alice/second/x.ics", "",
		"Destination", "/calendars/alice/default/e2.ics", "Overwrite", "T"), 204, "")
	if got := alice("GET", "/calendars/alice/default/e2.ics", "").Body.String(); got != string(eventOfSize("x", 400)) {
		t.Errorf("the overwriting COPY did not store its source:\n%.200s", got)
	}

	// MOVE between two calendars of one owner does not make their total
	// larger, so it works at the limit.
	wantStatus(t, "MOVE between own calendars at the total", alice("MOVE", "/calendars/alice/default/e1.ics", "",
		"Destination", "/calendars/alice/second/e1.ics"), 201, "")
	wantStatus(t, "MOVE of a card between own address books at the total", alice("MOVE", "/addressbooks/alice/contacts/c1.vcf", "",
		"Destination", "/addressbooks/alice/second/c1.vcf"), 201, "")
	if u := usageOf(t, f.db, qAlice); u.Bytes != 3000 || u.Objects != 4 {
		t.Errorf("alice stores %d bytes in %d objects after the moves, want the same 3000 in 4", u.Bytes, u.Objects)
	}
	// MOVE into another owner's calendar adds to that owner: bob moves an
	// event of his own into alice's.
	wantStatus(t, "bob's PUT", as(qBob, "PUT", "/calendars/bob/default/mine.ics", string(eventOfSize("mine", 500)), ics...), 201, "")
	wantStatus(t, "MOVE into the full owner's calendar", as(qBob, "MOVE", "/calendars/bob/default/mine.ics", "",
		"Destination", "/calendars/bob/alice-shared/mine.ics"), 507, quotaNotExceeded)
	if w := as(qBob, "GET", "/calendars/bob/default/mine.ics", ""); w.Code != 200 {
		t.Errorf("the source of a refused MOVE is gone: GET = %d", w.Code)
	}

	// Deleting makes room, at once.
	wantStatus(t, "DELETE", alice("DELETE", "/calendars/alice/second/e1.ics", ""), 204, "")
	wantStatus(t, "PUT into freed room", alice("PUT", "/calendars/alice/default/e3.ics", string(eventOfSize("e3", 800)), ics...), 201, "")
	// And deleting a collection makes room for another.
	wantStatus(t, "DELETE of a calendar", alice("DELETE", "/calendars/alice/second/", ""), 204, "")
	wantStatus(t, "MKCALENDAR after the delete", alice("MKCALENDAR", "/calendars/alice/third", ""), 201, "")

	// A collection limited in objects: alice's default calendar holds two.
	full := quota.Limits{MaxCollectionObjects: 2}
	w = davAs(t, f.db, full, qAlice, "PUT", "/calendars/alice/default/e9.ics", string(eventOfSize("e9", 300)), ics...)
	wantStatus(t, "PUT into a calendar at its object limit", w, 507, quotaNotExceeded)
	if !strings.Contains(w.Body.String(), "calendar holds 2 objects") {
		t.Errorf("the refusal does not say which limit:\n%s", w.Body.String())
	}
	wantStatus(t, "update in a calendar at its object limit",
		davAs(t, f.db, full, qAlice, "PUT", "/calendars/alice/default/e3.ics", string(eventOfSize("e3", 5000)), ics...), 204, "")
	wantStatus(t, "PUT into another calendar", davAs(t, f.db, full, qAlice, "PUT", "/calendars/alice/third/t1.ics", string(eventOfSize("t1", 300)), ics...), 201, "")
	wantStatus(t, "MOVE into a calendar at its object limit", davAs(t, f.db, full, qAlice, "MOVE", "/calendars/alice/third/t1.ics", "",
		"Destination", "/calendars/alice/default/t1.ics"), 507, quotaNotExceeded)
	wantStatus(t, "MOVE over an object in a calendar at its object limit", davAs(t, f.db, full, qAlice, "MOVE", "/calendars/alice/third/t1.ics", "",
		"Destination", "/calendars/alice/default/e3.ics", "Overwrite", "T"), 204, "")

	// No limits configured: nothing is refused.
	none := quota.Limits{}
	wantStatus(t, "PUT with no limits", davAs(t, f.db, none, qAlice, "PUT", "/calendars/alice/default/big.ics", string(eventOfSize("big", 200000)), ics...), 201, "")
}

// The size of one object: over the limit is a 403 with the protocol's own
// max-resource-size precondition, on PUT, Add-Member and COPY; an object
// stored before the limit can be saved again as long as it does not grow,
// and moved; the advertised max-resource-size follows the setting.
func TestDAVObjectSizeLimit(t *testing.T) {
	f := quotaDB(t, "calserver_quota_dav_size")
	limits := quota.Limits{MaxEventBytes: 2000, MaxContactBytes: 1500}
	alice := func(method, path, body string, header ...string) *httptest.ResponseRecorder {
		t.Helper()
		return davAs(t, f.db, limits, qAlice, method, path, body, header...)
	}
	ics, vcf := []string{"Content-Type", "text/calendar"}, []string{"Content-Type", "text/vcard"}
	const calNS, cardNS = "urn:ietf:params:xml:ns:caldav", "urn:ietf:params:xml:ns:carddav"
	// wantTooLarge is a 403 whose max-resource-size is in ns.
	wantTooLarge := func(what string, w *httptest.ResponseRecorder, ns string) {
		t.Helper()
		wantStatus(t, what, w, 403, maxResourceSize)
		if !strings.Contains(w.Body.String(), ns) {
			t.Errorf("%s: max-resource-size is not in %s:\n%s", what, ns, w.Body.String())
		}
	}

	wantStatus(t, "event at the limit", alice("PUT", "/calendars/alice/default/at.ics", string(eventOfSize("at", 2000)), ics...), 201, "")
	wantTooLarge("event over the limit", alice("PUT", "/calendars/alice/default/over.ics", string(eventOfSize("over", 2001)), ics...), calNS)
	wantTooLarge("Add-Member over the limit", alice("POST", "/calendars/alice/default/;add-member", string(eventOfSize("over", 2001)), ics...), calNS)
	wantTooLarge("update growing past the limit", alice("PUT", "/calendars/alice/default/at.ics", string(eventOfSize("at", 2001)), ics...), calNS)
	wantStatus(t, "card at the limit", alice("PUT", "/addressbooks/alice/contacts/at.vcf", string(cardOfSize("at", 1500)), vcf...), 201, "")
	wantTooLarge("card over the limit", alice("PUT", "/addressbooks/alice/contacts/over.vcf", string(cardOfSize("over", 1501)), vcf...), cardNS)
	wantTooLarge("card update growing past the limit", alice("PUT", "/addressbooks/alice/contacts/at.vcf", string(cardOfSize("at", 1501)), vcf...), cardNS)

	// Stored before the limit: 5000 bytes each.
	oldEvent, oldCard := eventOfSize("old", 5000), cardOfSize("old", 5000)
	if _, err := f.db.Exec(`INSERT INTO calendarobjects (calendarid, uri, calendardata, lastmodified, etag, size, componenttype, uid)
		VALUES ($1, 'old.ics', $2::bytea, 0, md5($2::bytea), 5000, 'VEVENT', 'old')`, f.aliceCal.Calendar, oldEvent); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(`INSERT INTO cards (addressbookid, uri, carddata, lastmodified, etag, size)
		VALUES ($1, 'old.vcf', $2::bytea, 0, md5($2::bytea), 5000)`, f.aliceBook, oldCard); err != nil {
		t.Fatal(err)
	}
	wantStatus(t, "saving an oversized event again, same size", alice("PUT", "/calendars/alice/default/old.ics", string(oldEvent), ics...), 204, "")
	wantStatus(t, "saving an oversized event smaller, still over", alice("PUT", "/calendars/alice/default/old.ics", string(eventOfSize("old", 4000)), ics...), 204, "")
	wantTooLarge("growing an oversized event", alice("PUT", "/calendars/alice/default/old.ics", string(eventOfSize("old", 4001)), ics...), calNS)
	wantStatus(t, "saving an oversized card again, same size", alice("PUT", "/addressbooks/alice/contacts/old.vcf", string(oldCard), vcf...), 204, "")
	wantStatus(t, "saving an oversized card smaller, still over", alice("PUT", "/addressbooks/alice/contacts/old.vcf", string(cardOfSize("old", 4000)), vcf...), 204, "")
	wantTooLarge("growing an oversized card", alice("PUT", "/addressbooks/alice/contacts/old.vcf", string(cardOfSize("old", 4001)), vcf...), cardNS)

	// A copy would be a second oversized object; a move is the same one.
	wantStatus(t, "MKCALENDAR", alice("MKCALENDAR", "/calendars/alice/second", ""), 201, "")
	wantStatus(t, "MKCOL", alice("MKCOL", "/addressbooks/alice/second", ""), 201, "")
	wantTooLarge("COPY of an oversized event", alice("COPY", "/calendars/alice/default/old.ics", "",
		"Destination", "/calendars/alice/second/old.ics"), calNS)
	wantTooLarge("COPY of an oversized card", alice("COPY", "/addressbooks/alice/contacts/old.vcf", "",
		"Destination", "/addressbooks/alice/second/old.vcf"), cardNS)
	wantStatus(t, "MOVE of an oversized event", alice("MOVE", "/calendars/alice/default/old.ics", "",
		"Destination", "/calendars/alice/second/old.ics"), 201, "")
	wantStatus(t, "MOVE of an oversized card", alice("MOVE", "/addressbooks/alice/contacts/old.vcf", "",
		"Destination", "/addressbooks/alice/second/old.vcf"), 201, "")

	// What a collection advertises is the setting; nothing when unlimited.
	propfind := func(limits quota.Limits, path, prop string) string {
		t.Helper()
		w := davAs(t, f.db, limits, qAlice, "PROPFIND", path,
			`<?xml version="1.0"?><d:propfind xmlns:d="DAV:" xmlns:c="`+calNS+`" xmlns:card="`+cardNS+`"><d:prop><`+prop+`/></d:prop></d:propfind>`,
			"Depth", "0", "Content-Type", "application/xml")
		if w.Code != 207 {
			t.Fatalf("PROPFIND %s = %d:\n%s", path, w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	if out := propfind(limits, "/calendars/alice/second/", "c:max-resource-size"); !strings.Contains(out, ">2000<") {
		t.Errorf("calendar max-resource-size does not follow max_event_bytes:\n%s", out)
	}
	if out := propfind(limits, "/addressbooks/alice/contacts/", "card:max-resource-size"); !strings.Contains(out, ">1500<") {
		t.Errorf("address book max-resource-size does not follow max_contact_bytes:\n%s", out)
	}
	if out := propfind(quota.DefaultLimits(), "/calendars/alice/second/", "c:max-resource-size"); !strings.Contains(out, ">1048576<") {
		t.Errorf("calendar max-resource-size by default:\n%s", out)
	}
	for path, prop := range map[string]string{"/calendars/alice/second/": "c:max-resource-size", "/addressbooks/alice/contacts/": "card:max-resource-size"} {
		if out := propfind(quota.Limits{}, path, prop); !strings.Contains(out, "404") || strings.Contains(out, "200 OK") {
			t.Errorf("%s advertises a max-resource-size with no limit set:\n%s", path, out)
		}
	}
}

var (
	usedRe      = regexp.MustCompile(`quota-used-bytes>(\d+)<`)
	availableRe = regexp.MustCompile(`quota-available-bytes>(\d+)<`)
)

// quotaProps reads the two RFC 4331 properties off path as principal:
// each value, or -1 when it was not served.
func quotaProps(t *testing.T, db *sql.DB, limits quota.Limits, principal, path string) (used, available int64) {
	t.Helper()
	w := davAs(t, db, limits, principal, "PROPFIND", path,
		`<?xml version="1.0"?><d:propfind xmlns:d="DAV:"><d:prop><d:quota-used-bytes/><d:quota-available-bytes/></d:prop></d:propfind>`,
		"Depth", "0", "Content-Type", "application/xml")
	used, available = -1, -1
	if m := usedRe.FindStringSubmatch(w.Body.String()); m != nil {
		used, _ = strconv.ParseInt(m[1], 10, 64)
	}
	if m := availableRe.FindStringSubmatch(w.Body.String()); m != nil {
		available, _ = strconv.ParseInt(m[1], 10, 64)
	}
	return used, available
}

// {DAV:}quota-used-bytes and {DAV:}quota-available-bytes are served on the
// calendar home, the address-book home and each collection the requester
// owns, all with the user's combined usage and what is left under their
// limit; to the owner, their delegates and administrators only.
func TestQuotaProperties(t *testing.T) {
	f := quotaDB(t, "calserver_quota_props")
	limits := quota.Limits{MaxUserBytes: 5000}
	ics, vcf := []string{"Content-Type", "text/calendar"}, []string{"Content-Type", "text/vcard"}
	for what, w := range map[string]*httptest.ResponseRecorder{
		"alice event":           davAs(t, f.db, limits, qAlice, "PUT", "/calendars/alice/default/e1.ics", string(eventOfSize("e1", 1200)), ics...),
		"alice card":            davAs(t, f.db, limits, qAlice, "PUT", "/addressbooks/alice/contacts/c1.vcf", string(cardOfSize("c1", 800)), vcf...),
		"bob in alice calendar": davAs(t, f.db, limits, qBob, "PUT", "/calendars/bob/alice-shared/b1.ics", string(eventOfSize("b1", 500)), ics...),
		"bob own event":         davAs(t, f.db, limits, qBob, "PUT", "/calendars/bob/default/own.ics", string(eventOfSize("own", 300)), ics...),
	} {
		wantStatus(t, what, w, 201, "")
	}

	// Alice: 2500 used (the event bob wrote into her calendar is hers),
	// 2500 left, the same on all four.
	for _, path := range []string{"/calendars/alice/", "/calendars/alice/default/", "/addressbooks/alice/", "/addressbooks/alice/contacts/"} {
		if used, available := quotaProps(t, f.db, limits, qAlice, path); used != 2500 || available != 2500 {
			t.Errorf("alice on %s: used %d, available %d; want 2500 and 2500", path, used, available)
		}
	}
	// The limit is served next to them when asked for, so a client can
	// still show it once nothing is available.
	stated := davAs(t, f.db, limits, qAlice, "PROPFIND", "/calendars/alice/",
		`<?xml version="1.0"?><d:propfind xmlns:d="DAV:" xmlns:q="urn:calendsd"><d:prop><q:quota-limit-bytes/></d:prop></d:propfind>`,
		"Depth", "0", "Content-Type", "application/xml")
	if !regexp.MustCompile(`quota-limit-bytes[^>]*>5000<`).MatchString(stated.Body.String()) {
		t.Errorf("alice's limit was not served as 5000:\n%s", stated.Body.String())
	}
	// Not under the name it had before urn:calendsd.
	old := davAs(t, f.db, limits, qAlice, "PROPFIND", "/calendars/alice/",
		`<?xml version="1.0"?><d:propfind xmlns:d="DAV:" xmlns:q="urn:x-calserver"><d:prop><q:quota-limit-bytes/></d:prop></d:propfind>`,
		"Depth", "0", "Content-Type", "application/xml")
	if strings.Contains(old.Body.String(), ">5000<") || !strings.Contains(old.Body.String(), "404") {
		t.Errorf("the limit is still served under urn:x-calserver:\n%s", old.Body.String())
	}
	// Bob: his own 300 on his home and his calendar; nothing on the
	// calendar alice shares with him, which counts for her.
	for _, path := range []string{"/calendars/bob/", "/calendars/bob/default/"} {
		if used, available := quotaProps(t, f.db, limits, qBob, path); used != 300 || available != 4700 {
			t.Errorf("bob on %s: used %d, available %d; want 300 and 4700", path, used, available)
		}
	}
	if used, available := quotaProps(t, f.db, limits, qBob, "/calendars/bob/alice-shared/"); used != -1 || available != -1 {
		t.Errorf("bob on the calendar shared with him: used %d, available %d; want neither property", used, available)
	}

	// They are part of allprop, on a whole home listing: twice for bob
	// (home and own calendar), not on the shared one.
	w := davAs(t, f.db, limits, qBob, "PROPFIND", "/calendars/bob/", "", "Depth", "1")
	if n := len(usedRe.FindAllString(w.Body.String(), -1)); w.Code != 207 || n != 2 {
		t.Errorf("allprop of bob's home serves quota-used-bytes %d times (status %d), want 2", n, w.Code)
	}

	// Not to other users: bob (same domain), carol (another), on any of
	// alice's nodes.
	for _, who := range []string{qBob, qCarol} {
		for _, path := range []string{"/calendars/alice/", "/calendars/alice/default/", "/addressbooks/alice/", "/addressbooks/alice/contacts/"} {
			if used, available := quotaProps(t, f.db, limits, who, path); used != -1 || available != -1 {
				t.Errorf("%s reads alice's quota on %s: used %d, available %d", who, path, used, available)
			}
		}
	}
	// To an administrator, and to a delegate (on the calendar side, where
	// delegation applies).
	if used, available := quotaProps(t, f.db, limits, "principals/admin", "/calendars/alice/"); used != 2500 || available != 2500 {
		t.Errorf("admin on alice's home: used %d, available %d; want 2500 and 2500", used, available)
	}
	if used, _ := quotaProps(t, f.db, limits, "principals/admin", "/addressbooks/alice/contacts/"); used != 2500 {
		t.Errorf("admin on alice's address book: used %d, want 2500", used)
	}
	// Asked for by name, that is. An allprop listing reports only the
	// requester's own, or an administrator listing every home would cost
	// one usage sum per home.
	w = davAs(t, f.db, limits, "principals/admin", "PROPFIND", "/calendars/alice/", "", "Depth", "1")
	if n := len(usedRe.FindAllString(w.Body.String(), -1)); w.Code != 207 || n != 0 {
		t.Errorf("admin's allprop of alice's home serves quota-used-bytes %d times (status %d), want 0", n, w.Code)
	}
	mustExec(t, f.db, `
INSERT INTO principals (uri) VALUES ('principals/alice/calendar-proxy-read'), ('principals/alice/calendar-proxy-write');
INSERT INTO groupmembers (principal_id, member_id)
  SELECT g.id, m.id FROM principals g, principals m
   WHERE g.uri = 'principals/alice/calendar-proxy-read' AND m.uri = 'principals/carol';`)
	for _, path := range []string{"/calendars/alice/", "/calendars/alice/default/"} {
		if used, available := quotaProps(t, f.db, limits, qCarol, path); used != 2500 || available != 2500 {
			t.Errorf("alice's delegate on %s: used %d, available %d; want 2500 and 2500", path, used, available)
		}
	}

	// At or over the limit nothing is available: 0, not a negative number.
	tight := quota.Limits{MaxUserBytes: 2000}
	if used, available := quotaProps(t, f.db, tight, qAlice, "/calendars/alice/"); used != 2500 || available != 0 {
		t.Errorf("alice over her limit: used %d, available %d; want 2500 and 0", used, available)
	}
	// An override is what is reported against.
	q := &quotaOverrides{t: t, db: f.db}
	q.set("domain", "example.org", 10000)
	if _, available := quotaProps(t, f.db, limits, qAlice, "/addressbooks/alice/"); available != 7500 {
		t.Errorf("alice under a domain override of 10000: available %d, want 7500", available)
	}
	// Unlimited, by an override of 0 or by having no limit configured:
	// usage is still reported, quota-available-bytes is left out.
	q.set("user", qAlice, 0)
	if used, available := quotaProps(t, f.db, limits, qAlice, "/calendars/alice/default/"); used != 2500 || available != -1 {
		t.Errorf("alice unlimited by override: used %d, available %d; want 2500 and no quota-available-bytes", used, available)
	}
	if used, available := quotaProps(t, f.db, limits, qBob, "/calendars/bob/"); used != 300 || available != 9700 {
		t.Errorf("bob under the domain override: used %d, available %d; want 300 and 9700", used, available)
	}
	mustExec(t, f.db, `DELETE FROM quota_overrides`)
	if used, available := quotaProps(t, f.db, quota.Limits{}, qBob, "/calendars/bob/"); used != 300 || available != -1 {
		t.Errorf("bob with no limit configured: used %d, available %d; want 300 and no quota-available-bytes", used, available)
	}

	// getcontentlength is served as before.
	w = davAs(t, f.db, limits, qAlice, "PROPFIND", "/calendars/alice/default/e1.ics",
		`<?xml version="1.0"?><d:propfind xmlns:d="DAV:"><d:prop><d:getcontentlength/></d:prop></d:propfind>`, "Depth", "0")
	if !strings.Contains(w.Body.String(), "getcontentlength>1200<") {
		t.Errorf("getcontentlength of a 1200-byte event:\n%s", w.Body.String())
	}
}

// quotaOverrides sets override rows the way calctl does.
type quotaOverrides struct {
	t  *testing.T
	db *sql.DB
}

func (q *quotaOverrides) set(scope, name string, max int64) {
	q.t.Helper()
	if _, err := q.db.Exec(`INSERT INTO quota_overrides (scope, name, max_bytes) VALUES ($1, $2, $3)
		ON CONFLICT (scope, name) DO UPDATE SET max_bytes = $3`, scope, name, max); err != nil {
		q.t.Fatal(err)
	}
}

// meeting is an event alice organizes and invites bob to, padded to about
// size bytes when size is larger than the bare event.
func meeting(uid, start string, size int) string {
	head := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//test//EN\r\nBEGIN:VEVENT\r\nUID:" + uid +
		"\r\nDTSTAMP:20260101T000000Z\r\nDTSTART:" + start + "\r\nDTEND:20270101T130000Z\r\nSUMMARY:Meeting\r\n" +
		"ORGANIZER:mailto:alice@example.org\r\n" +
		"ATTENDEE;PARTSTAT=ACCEPTED:mailto:alice@example.org\r\n" +
		"ATTENDEE;PARTSTAT=NEEDS-ACTION;RSVP=TRUE:mailto:bob@example.org\r\nDESCRIPTION:"
	tail := "\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	pad := size - len(head) - len(tail)
	if pad < 0 {
		pad = 0
	}
	return head + strings.Repeat("x", pad) + tail
}

// An invitation is delivered into the calendar of an attendee who is over
// their quota: a full account must go on receiving invitations. The copy
// counts toward the attendee's usage afterwards, and their own writes stay
// refused.
func TestInvitationDeliveredToAttendeeOverQuota(t *testing.T) {
	f := quotaDB(t, "calserver_quota_delivery")
	limits := quota.Limits{MaxUserBytes: 3000, MaxCollectionObjects: 1}
	ics := []string{"Content-Type", "text/calendar"}
	// Bob is over his total, and his calendar is at its object limit.
	big := eventOfSize("bobs", 5000)
	if _, err := f.db.Exec(`INSERT INTO calendarobjects (calendarid, uri, calendardata, lastmodified, etag, size, componenttype, uid)
		VALUES ($1, 'bobs.ics', $2::bytea, 0, md5($2::bytea), 5000, 'VEVENT', 'bobs')`, f.bobCal.Calendar, big); err != nil {
		t.Fatal(err)
	}
	wantStatus(t, "bob's own PUT while over quota",
		davAs(t, f.db, limits, qBob, "PUT", "/calendars/bob/default/new.ics", string(eventOfSize("new", 300)), ics...), 507, quotaNotExceeded)

	wantStatus(t, "alice's invitation",
		davAs(t, f.db, limits, qAlice, "PUT", "/calendars/alice/default/meet.ics", meeting("meet", "20270101T120000Z", 0), ics...), 201, "")

	var copies int
	var copySize int64
	if err := f.db.QueryRow(`SELECT count(*), coalesce(sum(size), 0) FROM calendarobjects WHERE calendarid = $1 AND uid = 'meet'`,
		f.bobCal.Calendar).Scan(&copies, &copySize); err != nil {
		t.Fatal(err)
	}
	if copies != 1 {
		t.Fatalf("bob's calendar holds %d copies of the invitation, want 1: an over-quota attendee must still be invited", copies)
	}
	if n := countWhere(t, f.db, `schedulingobjects WHERE principaluri = 'principals/bob'`); n != 1 {
		t.Errorf("bob's inbox holds %d items, want the invitation", n)
	}
	organizer := davAs(t, f.db, limits, qAlice, "GET", "/calendars/alice/default/meet.ics", "").Body.String()
	if !strings.Contains(organizer, "SCHEDULE-STATUS=1.2") {
		t.Errorf("the organizer's copy does not record the delivery:\n%s", organizer)
	}

	// It counts toward bob now, and he is still refused his own writes.
	if u := usageOf(t, f.db, qBob); u.Bytes != 5000+copySize || u.Objects != 2 {
		t.Errorf("bob stores %d bytes in %d objects, want %d in 2", u.Bytes, u.Objects, 5000+copySize)
	}
	if used, _ := quotaProps(t, f.db, limits, qBob, "/calendars/bob/"); used != 5000+copySize {
		t.Errorf("bob's quota-used-bytes = %d, want %d", used, 5000+copySize)
	}
	wantStatus(t, "bob's own PUT after the delivery",
		davAs(t, f.db, limits, qBob, "PUT", "/calendars/bob/default/new.ics", string(eventOfSize("new", 300)), ics...), 507, quotaNotExceeded)

	// A change to the meeting reaches him too, into the copy he has.
	wantStatus(t, "alice's rescheduling",
		davAs(t, f.db, limits, qAlice, "PUT", "/calendars/alice/default/meet.ics", meeting("meet", "20270101T110000Z", 1500), ics...), 204, "")
	var data string
	if err := f.db.QueryRow(`SELECT convert_from(calendardata, 'UTF8') FROM calendarobjects WHERE calendarid = $1 AND uid = 'meet'`,
		f.bobCal.Calendar).Scan(&data); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(data, "20270101T110000Z") {
		t.Errorf("bob's copy was not updated with the new time:\n%.400s", data)
	}
}

// An event larger than a scheduling message may be (it can only be one
// stored before the size limit) is saved for its organizer but not sent:
// the attendee gets no copy and no inbox item, and the organizer's copy
// says so with SCHEDULE-STATUS 5.3.
func TestOversizedEventIsStoredNotSent(t *testing.T) {
	f := quotaDB(t, "calserver_quota_oversized_itip")
	limits := quota.DefaultLimits()
	const size = 1<<20 + 200000
	old := meeting("huge", "20270101T120000Z", size)
	if _, err := f.db.Exec(`INSERT INTO calendarobjects (calendarid, uri, calendardata, lastmodified, etag, size, componenttype, uid)
		VALUES ($1, 'huge.ics', $2::bytea, 0, md5($2::bytea), $3, 'VEVENT', 'huge')`, f.aliceCal.Calendar, []byte(old), len(old)); err != nil {
		t.Fatal(err)
	}
	// The organizer moves it by an hour: same size, a significant change.
	w := davAs(t, f.db, limits, qAlice, "PUT", "/calendars/alice/default/huge.ics",
		meeting("huge", "20270101T110000Z", size), "Content-Type", "text/calendar")
	wantStatus(t, "saving the oversized meeting again", w, 204, "")

	if n := countWhere(t, f.db, fmt.Sprintf(`calendarobjects WHERE calendarid = %s`, f.bobCal.Calendar)); n != 0 {
		t.Errorf("bob's calendar holds %d objects, want none: the event is too large to send", n)
	}
	if n := countWhere(t, f.db, `schedulingobjects`); n != 0 {
		t.Errorf("%d inbox items were delivered for an event too large to send", n)
	}
	var data string
	if err := f.db.QueryRow(`SELECT convert_from(calendardata, 'UTF8') FROM calendarobjects WHERE calendarid = $1 AND uri = 'huge.ics'`,
		f.aliceCal.Calendar).Scan(&data); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(data, "20270101T110000Z") {
		t.Error("the organizer's change was not stored")
	}
	bobLine := ""
	for _, line := range strings.Split(strings.ReplaceAll(data, "\r\n ", ""), "\r\n") {
		if strings.HasPrefix(line, "ATTENDEE") && strings.Contains(line, "bob@example.org") {
			bobLine = line
		}
	}
	if !strings.Contains(bobLine, "SCHEDULE-STATUS=5.3") {
		t.Errorf("bob's ATTENDEE line does not carry SCHEDULE-STATUS=5.3: %q", bobLine)
	}

	// The same meeting at an ordinary size is delivered.
	wantStatus(t, "an ordinary meeting", davAs(t, f.db, limits, qAlice, "PUT", "/calendars/alice/default/small.ics",
		meeting("small", "20270102T120000Z", 2000), "Content-Type", "text/calendar"), 201, "")
	if n := countWhere(t, f.db, fmt.Sprintf(`calendarobjects WHERE calendarid = %s AND uid = 'small'`, f.bobCal.Calendar)); n != 1 {
		t.Errorf("bob's calendar holds %d copies of an ordinary invitation, want 1", n)
	}
}

// Deliveries keep a user's scheduling inbox at max_inbox_items by dropping
// the oldest; the invitations themselves are all in the calendar.
func TestDeliveriesTrimTheInbox(t *testing.T) {
	f := quotaDB(t, "calserver_quota_inbox_dav")
	limits := quota.Limits{MaxInboxItems: 2}
	for i := 1; i <= 4; i++ {
		uid := "m" + strconv.Itoa(i)
		wantStatus(t, "invitation "+uid, davAs(t, f.db, limits, qAlice, "PUT", "/calendars/alice/default/"+uid+".ics",
			meeting(uid, "20270101T120000Z", 0), "Content-Type", "text/calendar"), 201, "")
	}
	if n := countWhere(t, f.db, `schedulingobjects WHERE principaluri = 'principals/bob'`); n != 2 {
		t.Errorf("bob's inbox holds %d items after four invitations, want the cap of 2", n)
	}
	rows, err := f.db.Query(`SELECT convert_from(calendardata, 'UTF8') FROM schedulingobjects WHERE principaluri = 'principals/bob' ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var kept []string
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			t.Fatal(err)
		}
		kept = append(kept, regexp.MustCompile(`UID:(\w+)`).FindStringSubmatch(data)[1])
	}
	if strings.Join(kept, " ") != "m3 m4" {
		t.Errorf("the inbox kept %v, want the two newest", kept)
	}
	if n := countWhere(t, f.db, fmt.Sprintf(`calendarobjects WHERE calendarid = %s`, f.bobCal.Calendar)); n != 4 {
		t.Errorf("bob's calendar holds %d invitations, want all 4", n)
	}
}
