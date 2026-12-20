package storage_test

import (
	"fmt"
	"sync"
	"testing"

	"github.com/migadu/calendsd/internal/storage"
	"github.com/migadu/calendsd/internal/storage/storagetest"
)

func frecencyAddresses(prefix string, n int) []storage.FrecencyEntry {
	out := make([]storage.FrecencyEntry, n)
	for i := range out {
		out[i] = storage.FrecencyEntry{Email: fmt.Sprintf("%s%05d@x.example", prefix, i)}
	}
	return out
}

// The frecency table is outside the quota, so one call counts at most 200
// distinct addresses and a principal keeps their MaxRows ([limits]
// max_contact_suggestions; 5000 here) most recently used.
// Before, one 2 MiB request inserted tens of thousands of rows, as often as
// it was sent (review-2026-12 A7).
func TestFrecencyIsBounded(t *testing.T) {
	db := storagetest.NewDB(t, "calserver_b_frecency_cap")
	f := &storage.Frecency{DB: db, MaxRows: 5000}
	const alice, bob = "principals/alice", "principals/bob"
	rows := func(principal, like string) (n int) {
		if err := db.QueryRow(`SELECT count(*) FROM contact_frecency WHERE principal = $1 AND email LIKE $2`, principal, like).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	if n, err := f.Bump(t.Context(), alice, frecencyAddresses("one-call", 10000)); err != nil || n != 200 {
		t.Fatalf("one call of 10000 addresses: %d, %v", n, err)
	}
	if got := rows(alice, "%"); got != 200 {
		t.Errorf("one call stored %d rows, want 200", got)
	}

	// A full table: 4900 frequent addresses used a while ago, 200 seeded
	// ones (imported, never used here) of higher counts.
	mustExec(t, db, `DELETE FROM contact_frecency`)
	mustExec(t, db, `
INSERT INTO contact_frecency (principal, email, frec, seed_frec, last_used)
SELECT 'principals/alice', 'old' || g || '@x.example', 50, 0, now() - interval '30 days' + g * interval '1 second'
  FROM generate_series(1, 4900) g
UNION ALL
SELECT 'principals/alice', 'seed' || g || '@x.example', 0, 100, NULL
  FROM generate_series(1, 200) g`)
	if _, err := f.Bump(t.Context(), bob, frecencyAddresses("bob", 1)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Bump(t.Context(), alice, frecencyAddresses("new", 150)); err != nil {
		t.Fatal(err)
	}
	if got := rows(alice, "%"); got != 5000 {
		t.Errorf("alice has %d rows, want 5000", got)
	}
	if got := rows(alice, "new%"); got != 150 {
		t.Errorf("%d of 150 new addresses kept in a full table", got)
	}
	if got := rows(alice, "seed%"); got != 0 {
		t.Errorf("%d seeded rows kept before used ones", got)
	}
	if got := rows(alice, "old%"); got != 4850 {
		t.Errorf("%d used rows kept, want 4850 (the 50 least recently used go)", got)
	}
	if got := rows(alice, "old1@%"); got != 0 {
		t.Errorf("the least recently used address was kept")
	}
	if got := rows(bob, "%"); got != 1 {
		t.Errorf("trimming alice's rows left bob %d", got)
	}
}

// Concurrent Bumps of one principal's full table neither deadlock nor fail.
func TestConcurrentFrecencyBumps(t *testing.T) {
	db := storagetest.NewDB(t, "calserver_b_frecency_concurrent")
	f := &storage.Frecency{DB: db, MaxRows: 5000}
	mustExec(t, db, `
INSERT INTO contact_frecency (principal, email, frec, last_used)
SELECT 'principals/alice', 'old' || g || '@x.example', 1, now() - g * interval '1 second'
  FROM generate_series(1, 5000) g`)
	var wg sync.WaitGroup
	errs := make(chan error, 8*10)
	for w := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 10 {
				// Each call reuses tail rows the others are about to evict.
				batch := append(frecencyAddresses(fmt.Sprintf("w%d-%d-", w, i), 20),
					storage.FrecencyEntry{Email: fmt.Sprintf("old%d@x.example", 4990+i)})
				if _, err := f.Bump(t.Context(), "principals/alice", batch); err != nil {
					errs <- err
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

// MaxRows zero ([limits] max_contact_suggestions = 0) keeps every address.
func TestFrecencyWithoutRowLimit(t *testing.T) {
	db := storagetest.NewDB(t, "calserver_b_frecency_unlimited")
	f := &storage.Frecency{DB: db}
	for i := range 3 {
		if _, err := f.Bump(t.Context(), "principals/alice", frecencyAddresses(fmt.Sprintf("c%d-", i), 200)); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM contact_frecency`).Scan(&n); err != nil || n != 600 {
		t.Errorf("%d rows (%v), want all 600", n, err)
	}
}
