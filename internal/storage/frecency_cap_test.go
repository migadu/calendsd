package storage_test

import (
	"fmt"
	"testing"

	"github.com/migadu/calendsd/internal/storage"
	"github.com/migadu/calendsd/internal/storage/storagetest"
)

// The frecency table is outside the quota, so one call counts at most 200
// distinct addresses and a principal keeps their 5000 most used. Before,
// one 2 MiB request inserted tens of thousands of rows, as often as it was
// sent (review-2026-12 A7).
func TestFrecencyIsBounded(t *testing.T) {
	db := storagetest.NewDB(t, "calserver_b_frecency_cap")
	f := &storage.Frecency{DB: db}
	const alice, bob = "principals/alice", "principals/bob"
	addresses := func(prefix string, n int) []storage.FrecencyEntry {
		out := make([]storage.FrecencyEntry, n)
		for i := range out {
			out[i] = storage.FrecencyEntry{Email: fmt.Sprintf("%s%05d@x.example", prefix, i)}
		}
		return out
	}
	rows := func(principal string) (n int) {
		if err := db.QueryRow(`SELECT count(*) FROM contact_frecency WHERE principal = $1`, principal).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	if n, err := f.Bump(t.Context(), alice, addresses("one-call", 10000)); err != nil || n != 200 {
		t.Fatalf("one call of 10000 addresses: %d, %v", n, err)
	}
	if got := rows(alice); got != 200 {
		t.Errorf("one call stored %d rows, want 200", got)
	}

	// Mailed often: kept however many others come after.
	often := []storage.FrecencyEntry{{Email: "often@x.example", Name: "Often"}}
	for range 3 {
		if _, err := f.Bump(t.Context(), alice, often); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.Bump(t.Context(), bob, often); err != nil {
		t.Fatal(err)
	}
	for i := range 30 {
		if _, err := f.Bump(t.Context(), alice, addresses(fmt.Sprintf("call%02d-", i), 200)); err != nil {
			t.Fatal(err)
		}
	}
	if got := rows(alice); got != 5000 {
		t.Errorf("alice has %d rows, want 5000", got)
	}
	if got := rows(bob); got != 1 {
		t.Errorf("trimming alice's rows left bob %d", got)
	}
	var kept bool
	if err := db.QueryRow(`SELECT EXISTS (SELECT 1 FROM contact_frecency WHERE principal = $1 AND email = 'often@x.example')`, alice).Scan(&kept); err != nil {
		t.Fatal(err)
	}
	if !kept {
		t.Error("the most used address was evicted")
	}
	// The newest of equally used addresses stay: the last call's.
	var newest int
	if err := db.QueryRow(`SELECT count(*) FROM contact_frecency WHERE principal = $1 AND email LIKE 'call29-%'`, alice).Scan(&newest); err != nil {
		t.Fatal(err)
	}
	if newest != 200 {
		t.Errorf("%d of the last call's 200 addresses kept", newest)
	}
}
