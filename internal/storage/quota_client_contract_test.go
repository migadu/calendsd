package storage_test

import (
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/migadu/calendsd/internal/quota"
)

// The web client's storage page (cmd/calclient/web/shared/store/quota.js,
// storage.js, core.js) is written against these answers. It cannot be run
// here, so the answers it depends on are pinned from the server's side.
func TestStorageAnswersTheWebClientReliesOn(t *testing.T) {
	f := quotaDB(t, "calserver_quota_client_contract")
	limits := quota.Limits{MaxUserBytes: 4000, MaxEventBytes: 3000, MaxContactBytes: 3000}
	ics, vcf := []string{"Content-Type", "text/calendar"}, []string{"Content-Type", "text/vcard"}
	card := cardOfSize("c1", 800)
	wantStatus(t, "card", davAs(t, f.db, limits, qAlice, "PUT", "/addressbooks/alice/contacts/c1.vcf", string(card), vcf...), 201, "")
	wantStatus(t, "event", davAs(t, f.db, limits, qAlice, "PUT", "/calendars/alice/default/e1.ics", string(eventOfSize("e1", 1200)), ics...), 201, "")

	// The contact listing asks for getcontentlength next to a FILTERED
	// address-data, and needs the stored size, not the filtered one.
	list := davAs(t, f.db, limits, qAlice, "REPORT", "/addressbooks/alice/contacts/",
		`<?xml version="1.0"?><card:addressbook-query xmlns:d="DAV:" xmlns:card="urn:ietf:params:xml:ns:carddav">`+
			`<d:prop><d:getetag/><d:getcontentlength/><card:address-data><card:prop name="FN"/></card:address-data></d:prop>`+
			`</card:addressbook-query>`, "Depth", "1", "Content-Type", "application/xml")
	if list.Code != 207 {
		t.Fatalf("addressbook-query = %d:\n%s", list.Code, list.Body.String())
	}
	m := regexp.MustCompile(`getcontentlength>(\d+)<`).FindStringSubmatch(list.Body.String())
	if m == nil || m[1] != strconv.Itoa(len(card)) {
		t.Errorf("getcontentlength in the listing = %v, want the stored %d:\n%s", m, len(card), list.Body.String())
	}

	// A Depth:1 PROPFIND for getcontentlength alone sizes a collection.
	sizes := davAs(t, f.db, limits, qAlice, "PROPFIND", "/calendars/alice/default/",
		`<?xml version="1.0"?><d:propfind xmlns:d="DAV:"><d:prop><d:getcontentlength/></d:prop></d:propfind>`,
		"Depth", "1", "Content-Type", "application/xml")
	if sizes.Code != 207 || !regexp.MustCompile(`e1\.ics</d:href>[\s\S]*getcontentlength>\d+<`).MatchString(sizes.Body.String()) {
		t.Errorf("Depth:1 sizing PROPFIND = %d:\n%s", sizes.Code, sizes.Body.String())
	}

	// Ownership is told by {DAV:}share in current-user-privilege-set: on
	// the owner's calendar, not on one shared to the requester.
	privs := func(principal, path string) string {
		return davAs(t, f.db, limits, principal, "PROPFIND", path,
			`<?xml version="1.0"?><d:propfind xmlns:d="DAV:"><d:prop><d:current-user-privilege-set/></d:prop></d:propfind>`,
			"Depth", "0", "Content-Type", "application/xml").Body.String()
	}
	if out := privs(qAlice, "/calendars/alice/default/"); !strings.Contains(out, "share") {
		t.Errorf("the owner's privilege set has no share:\n%s", out)
	}
	if out := privs(qBob, "/calendars/bob/alice-shared/"); strings.Contains(out, ":share") || strings.Contains(out, "<share") {
		t.Errorf("a sharee's privilege set names share:\n%s", out)
	}

	// The two refusals the client turns into specific messages.
	full := davAs(t, f.db, limits, qAlice, "PUT", "/calendars/alice/default/e2.ics", string(eventOfSize("e2", 2900)), ics...)
	if full.Code != 507 || !strings.Contains(full.Body.String(), "quota-not-exceeded") {
		t.Errorf("over the total = %d, want 507 naming quota-not-exceeded:\n%s", full.Code, full.Body.String())
	}
	big := davAs(t, f.db, limits, qAlice, "PUT", "/calendars/alice/default/e3.ics", string(eventOfSize("e3", 3500)), ics...)
	if big.Code != 403 || !strings.Contains(big.Body.String(), "max-resource-size") {
		t.Errorf("over the object size = %d, want 403 naming max-resource-size:\n%s", big.Code, big.Body.String())
	}
	bigCard := davAs(t, f.db, limits, qAlice, "PUT", "/addressbooks/alice/contacts/c2.vcf", string(cardOfSize("c2", 3500)), vcf...)
	if bigCard.Code != 403 || !strings.Contains(bigCard.Body.String(), "max-resource-size") {
		t.Errorf("contact over the object size = %d, want 403 naming max-resource-size:\n%s", bigCard.Code, bigCard.Body.String())
	}
}
