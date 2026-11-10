package storage_test

import (
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/migadu/calendsd/internal/quota"
	"github.com/migadu/calendsd/internal/storage"
)

// importCard is an ImportCard of exactly size bytes.
func importCard(uid string, size int) storage.ImportCard {
	return storage.ImportCard{URI: uid + ".vcf", Data: cardOfSize(uid, size), LastModified: 1700000000}
}

// The contacts import (`calctl contacts import`) is held to the limits a
// client's writes are held to: a principal whose bundle would take them
// past one is refused whole, with the limit in the reason, and nothing of
// theirs is written. A re-run that adds nothing is never refused, however
// far over a limit the account is.
func TestContactImportHeldToLimits(t *testing.T) {
	db := openContactsScratchDB(t, "calserver_quota_import")
	limits := quota.Limits{MaxUserBytes: 3000, MaxContactBytes: 1500, MaxCollectionObjects: 4, MaxAddressBooks: 2}
	imp := &storage.ContactImport{DB: db, Limits: &limits}
	refused := func(what string, req storage.ImportRequest, mentions string) {
		t.Helper()
		res := mustImport(t, imp, req)
		if res.Action != storage.ActionRefused || !strings.Contains(res.Reason, mentions) {
			t.Errorf("%s: action %q, reason %q; want a refusal mentioning %q", what, res.Action, res.Reason, mentions)
		}
	}
	cardsOf := func(principal string) (n int) {
		t.Helper()
		if err := db.QueryRow(`SELECT count(*) FROM cards c JOIN addressbooks ab ON ab.id = c.addressbookid
			WHERE ab.principaluri = $1`, "principals/"+principal).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// First imports.
	refused("a card over the size limit",
		baseRequest("big@example.org", []storage.ImportCard{importCard("a", 500), importCard("b", 1501)}), "max_contact_bytes")
	refused("more bytes than the total",
		baseRequest("heavy@example.org", []storage.ImportCard{importCard("a", 1400), importCard("b", 1400), importCard("c", 300)}), "quota of 3000 bytes")
	refused("more cards than a collection holds",
		baseRequest("many@example.org", []storage.ImportCard{importCard("a", 100), importCard("b", 100), importCard("c", 100), importCard("d", 100), importCard("e", 100)}), "max_collection_objects")
	for _, p := range []string{"big@example.org", "heavy@example.org", "many@example.org"} {
		if n := cardsOf(p); n != 0 {
			t.Errorf("%s has %d cards after a refused import, want none", p, n)
		}
		if n := countWhere(t, db, fmt.Sprintf(`principals WHERE uri = 'principals/%s'`, p)); n != 0 {
			t.Errorf("a refused import left a principal row for %s", p)
		}
	}

	// One that fits, exactly.
	cards := []storage.ImportCard{importCard("a", 1500), importCard("b", 1000), importCard("c", 500)}
	first := mustImport(t, imp, baseRequest("alice@example.org", cards))
	if first.Action != storage.ActionImported || first.CardsCreated != 3 {
		t.Fatalf("import to exactly the limits = %q (%s), %d created", first.Action, first.Reason, first.CardsCreated)
	}

	// Re-runs: unchanged is a no-op, a shrinking change goes through, a
	// growing one past the total does not, nor a new card past the count.
	if res := mustImport(t, imp, baseRequest("alice@example.org", cards)); res.Action != storage.ActionSkipped {
		t.Errorf("unchanged re-run = %q (%s), want skipped", res.Action, res.Reason)
	}
	smaller := []storage.ImportCard{importCard("a", 1400), importCard("b", 1000), importCard("c", 500)}
	if res := mustImport(t, imp, baseRequest("alice@example.org", smaller)); res.Action != storage.ActionDiffed || res.CardsUpdated != 1 {
		t.Errorf("shrinking re-run = %q (%s), %d updated", res.Action, res.Reason, res.CardsUpdated)
	}
	refused("a re-run growing past the total",
		baseRequest("alice@example.org", []storage.ImportCard{importCard("a", 1400), importCard("b", 1000), importCard("c", 601)}), "quota of 3000 bytes")
	withFourth := append(append([]storage.ImportCard{}, smaller...), importCard("d", 100))
	if res := mustImport(t, imp, baseRequest("alice@example.org", withFourth)); res.Action != storage.ActionDiffed || res.CardsCreated != 1 {
		t.Errorf("re-run adding a fourth card within the limits = %q (%s)", res.Action, res.Reason)
	}
	refused("a re-run adding a fifth card",
		baseRequest("alice@example.org", append(append([]storage.ImportCard{}, withFourth...), importCard("e", 100))), "max_collection_objects")
	if n := cardsOf("alice@example.org"); n != 4 {
		t.Errorf("alice has %d cards, want 4", n)
	}

	// The limits arrive after the data: an account over all of them can
	// still be re-run, and only what makes it larger is refused.
	tight := quota.Limits{MaxUserBytes: 1000, MaxContactBytes: 1200, MaxCollectionObjects: 2}
	imp.Limits = &tight
	reverify := baseRequest("alice@example.org", withFourth)
	reverify.Reverify = true
	if res := mustImport(t, imp, reverify); res.Action != storage.ActionDiffed || res.CardsUpdated != 0 {
		t.Errorf("re-verifying an account over every limit = %q (%s)", res.Action, res.Reason)
	}
	shrunk := []storage.ImportCard{importCard("a", 1300), importCard("b", 1000), importCard("c", 500), importCard("d", 100)}
	if res := mustImport(t, imp, baseRequest("alice@example.org", shrunk)); res.Action != storage.ActionDiffed || res.CardsUpdated != 1 {
		t.Errorf("shrinking an oversized card of an over-quota account = %q (%s)", res.Action, res.Reason)
	}
	refused("growing an oversized card",
		baseRequest("alice@example.org", []storage.ImportCard{importCard("a", 1301), importCard("b", 1000), importCard("c", 500), importCard("d", 100)}), "max_contact_bytes")

	// An override is what the import is held to, as the server is.
	if err := (&storage.Quota{DB: db}).SetOverride(t.Context(), storage.QuotaScopeDomain, "example.org", 0); err != nil {
		t.Fatal(err)
	}
	imp.Limits = &quota.Limits{MaxUserBytes: 1000}
	grown := []storage.ImportCard{importCard("a", 5000), importCard("b", 1000), importCard("c", 500), importCard("d", 100)}
	if res := mustImport(t, imp, baseRequest("alice@example.org", grown)); res.Action != storage.ActionDiffed {
		t.Errorf("growing import for a domain made unlimited = %q (%s)", res.Action, res.Reason)
	}

	// A principal with as many address books as allowed gets no webmail one.
	imp.Limits = &quota.Limits{MaxAddressBooks: 2}
	mustExec(t, db, `
INSERT INTO principals (uri, email) VALUES ('principals/full@example.org', 'full@example.org');
INSERT INTO addressbooks (principaluri, uri, synctoken) VALUES
  ('principals/full@example.org', 'one', 1), ('principals/full@example.org', 'two', 1);`)
	refused("an import needing a third address book",
		baseRequest("full@example.org", []storage.ImportCard{importCard("a", 100)}), "max_address_books")

	// Without limits the import takes what it is given, as before.
	imp.Limits = nil
	if res := mustImport(t, imp, baseRequest("free@example.org", []storage.ImportCard{importCard("a", 900000)})); res.Action != storage.ActionImported {
		t.Errorf("import without limits = %q (%s)", res.Action, res.Reason)
	}
}

// Concurrent creates through storage, sharing one Enforcer as the requests
// of one server do, cannot get past the total between them.
func TestConcurrentCreatesStayWithinQuota(t *testing.T) {
	f := quotaDB(t, "calserver_quota_concurrent")
	cals, cards, _, _ := f.backends(quota.Limits{MaxUserBytes: 5000})
	ctx := t.Context()

	var wg sync.WaitGroup
	var mu sync.Mutex
	stored, refused := 0, 0
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			uid := fmt.Sprintf("p%02d", i)
			var err error
			if i%2 == 0 {
				_, err = cals.CreateCalendarObject(ctx, f.aliceCal, uid+".ics", eventOfSize(uid, 500))
			} else {
				_, err = cards.CreateCard(ctx, f.aliceBook, uid+".vcf", cardOfSize(uid, 500))
			}
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				stored++
			case quota.IsExceeded(err):
				refused++
			default:
				t.Errorf("create %s: %v", uid, err)
			}
		}()
	}
	wg.Wait()
	if stored != 10 || refused != 30 {
		t.Errorf("%d creates of 500 bytes stored and %d refused under a 5000-byte total, want 10 and 30", stored, refused)
	}
	if u := usageOf(t, f.db, qAlice); u.Bytes != 5000 || u.Objects != 10 {
		t.Errorf("alice stores %d bytes in %d objects, want exactly 5000 in 10", u.Bytes, u.Objects)
	}
}
