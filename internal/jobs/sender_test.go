package jobs

// The iMIP coalesce identity includes the sender, an older revision's retry
// or reclaim yields to a newer pending one instead of hitting
// jobs_coalesce_ix, and a principal's pending jobs are capped.

import (
	"context"
	"errors"
	"testing"
	"time"
)

// senderArgs is imipArgs for a named sender.
func senderArgs(principal, uid, recipient, seq string) map[string]any {
	a := imipArgs(uid, recipient, "REQUEST", seq, "20260101T000000Z")
	a["principal"] = principal
	a["envelope_from"] = "calendar@server.example" // the relay's, the same for everyone
	return a
}

func mustEnqueue(t *testing.T, q *Queue, args map[string]any, opts ...Opt) {
	t.Helper()
	if err := q.Enqueue(context.Background(), "imip_send", args, opts...); err != nil {
		t.Fatalf("Enqueue(%v): %v", args, err)
	}
}

// statesBySequence maps SEQUENCE to state for one principal's jobs for a UID.
func statesBySequence(t *testing.T, q *Queue, principal, uid string) map[string]string {
	t.Helper()
	rows, err := q.store.db.Query(`
SELECT args->>'sequence', state FROM jobs WHERE args->>'principal' = $1 AND args->>'uid' = $2`, principal, uid)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var seq, state string
		if err := rows.Scan(&seq, &state); err != nil {
			t.Fatal(err)
		}
		out[seq] = state
	}
	return out
}

// UID, recipient and SEQUENCE are the client's to choose. Another user's job
// for the same UID and recipient must neither replace a pending job (a higher
// SEQUENCE) nor be swallowed by one (a lower SEQUENCE).
func TestCoalesceIsPerSender(t *testing.T) {
	db := openScratchDB(t, "calserver_jobs_sender")
	q := newTestQueue(t, db)

	mustEnqueue(t, q, senderArgs("principals/alice", "u1", "bob@ext.example", "1"))
	mustEnqueue(t, q, senderArgs("principals/mallory", "u1", "bob@ext.example", "999999"))
	mustEnqueue(t, q, senderArgs("principals/carol", "u1", "bob@ext.example", "0"))

	for _, who := range []struct{ principal, seq string }{
		{"principals/alice", "1"}, {"principals/mallory", "999999"}, {"principals/carol", "0"},
	} {
		got := statesBySequence(t, q, who.principal, "u1")
		if len(got) != 1 || got[who.seq] != "available" {
			t.Errorf("%s: jobs = %v, want its own SEQUENCE %s pending", who.principal, got, who.seq)
		}
	}

	// Within one sender the revisions still coalesce, and two spellings of
	// the recipient are one mailbox.
	mustEnqueue(t, q, senderArgs("principals/alice", "u1", "Bob@Ext.Example", "2"))
	if got := statesBySequence(t, q, "principals/alice", "u1"); len(got) != 1 || got["2"] != "available" {
		t.Errorf("alice after a newer revision: jobs = %v, want only SEQUENCE 2 pending", got)
	}
}

// An older revision that fails transiently while a newer one is pending is
// discarded as superseded; it used to hit the unique index and stay
// 'executing'. The other way round, a newer revision returning from a failed
// attempt retires the older pending one.
func TestRevisionRetryYieldsToNewerPending(t *testing.T) {
	db := openScratchDB(t, "calserver_jobs_revretry")
	q := newTestQueue(t, db)
	ctx := context.Background()

	mustEnqueue(t, q, senderArgs("principals/alice", "u1", "bob@ext.example", "1"))
	c := claimOnly(t, q)
	mustEnqueue(t, q, senderArgs("principals/alice", "u1", "bob@ext.example", "2"))
	if err := q.store.reschedule(ctx, c, time.Now(), "451 try later"); err != nil {
		t.Fatalf("reschedule of the older revision: %v", err)
	}
	if got := statesBySequence(t, q, "principals/alice", "u1"); got["1"] != "discarded" || got["2"] != "available" {
		t.Fatalf("jobs = %v, want SEQUENCE 1 discarded and 2 pending", got)
	}

	mustEnqueue(t, q, senderArgs("principals/alice", "u2", "bob@ext.example", "5"))
	claimOnly(t, q) // u1's SEQUENCE 2 is the oldest due
	c = claimOnly(t, q)
	mustEnqueue(t, q, senderArgs("principals/alice", "u2", "bob@ext.example", "4"))
	if err := q.store.reschedule(ctx, c, time.Now(), "451 try later"); err != nil {
		t.Fatalf("reschedule of the newer revision: %v", err)
	}
	if got := statesBySequence(t, q, "principals/alice", "u2"); got["5"] != "available" || got["4"] != "discarded" {
		t.Fatalf("jobs = %v, want SEQUENCE 5 pending and 4 discarded", got)
	}
}

// One orphan colliding with a pending newer revision used to fail the whole
// reclaim statement, so no orphan was reclaimed on any pass.
func TestReclaimYieldsToNewerRevision(t *testing.T) {
	db := openScratchDB(t, "calserver_jobs_revreclaim")
	q := newTestQueue(t, db)
	ctx := context.Background()

	mustEnqueue(t, q, senderArgs("principals/alice", "u1", "bob@ext.example", "1"))
	mustEnqueue(t, q, senderArgs("principals/alice", "other", "bob@ext.example", "1"))
	claimOnly(t, q)
	claimOnly(t, q)
	mustEnqueue(t, q, senderArgs("principals/alice", "u1", "bob@ext.example", "2"))
	if _, err := db.Exec(`UPDATE jobs SET attempted_at = now() - interval '1 hour' WHERE state = 'executing'`); err != nil {
		t.Fatal(err)
	}

	n, err := q.store.reclaimOrphans(ctx, time.Now().Add(-time.Minute))
	if err != nil || n != 2 {
		t.Fatalf("reclaimOrphans = %d, %v; want both orphans settled", n, err)
	}
	if got := statesBySequence(t, q, "principals/alice", "u1"); got["1"] != "discarded" || got["2"] != "available" {
		t.Errorf("u1 jobs = %v, want the orphaned SEQUENCE 1 discarded and 2 pending", got)
	}
	if got := statesBySequence(t, q, "principals/alice", "other"); got["1"] != "available" {
		t.Errorf("the unrelated orphan = %v, want it reclaimed", got)
	}
}

// A row the reclaim cannot settle is reported and does not stop the others.
// A SEQUENCE that is not a number makes the revision comparison fail for
// that row alone.
func TestReclaimToleratesOneBadRow(t *testing.T) {
	db := openScratchDB(t, "calserver_jobs_reclaimbad")
	q := newTestQueue(t, db)
	ctx := context.Background()

	mustEnqueue(t, q, senderArgs("principals/alice", "bad", "bob@ext.example", "1"))
	mustEnqueue(t, q, senderArgs("principals/alice", "good", "bob@ext.example", "1"))
	claimOnly(t, q)
	claimOnly(t, q)
	mustEnqueue(t, q, senderArgs("principals/alice", "bad", "bob@ext.example", "2"))
	if _, err := db.Exec(`
UPDATE jobs SET attempted_at = now() - interval '1 hour',
       args = CASE WHEN args->>'uid' = 'bad' THEN args || '{"sequence":"x"}'::jsonb ELSE args END
 WHERE state = 'executing'`); err != nil {
		t.Fatal(err)
	}

	n, err := q.store.reclaimOrphans(ctx, time.Now().Add(-time.Minute))
	if err == nil || n != 1 {
		t.Fatalf("reclaimOrphans = %d, %v; want one reclaimed and the bad row reported", n, err)
	}
	if got := statesBySequence(t, q, "principals/alice", "good"); got["1"] != "available" {
		t.Errorf("the good orphan = %v, want it reclaimed", got)
	}
}

// A discarded revision re-queued from calctl while a newer one is pending is
// refused, like a latest-wins job, instead of failing on the unique index.
func TestOpsRequeueRespectsRevision(t *testing.T) {
	db := openScratchDB(t, "calserver_jobs_revrequeue")
	q := newTestQueue(t, db)
	ops := &Ops{DB: db}

	mustEnqueue(t, q, senderArgs("principals/alice", "u1", "bob@ext.example", "1"))
	c := claimOnly(t, q)
	if err := q.store.discard(t.Context(), c, "550 no"); err != nil {
		t.Fatal(err)
	}
	mustEnqueue(t, q, senderArgs("principals/alice", "u1", "bob@ext.example", "2"))
	if err := ops.Retry(t.Context(), c.id); !errors.Is(err, ErrNewerPending) {
		t.Fatalf("Retry of the older revision: %v, want ErrNewerPending", err)
	}
}

// WithPendingLimit refuses a principal's enqueue once they have that many
// pending jobs, and counts nobody else's.
func TestPendingLimit(t *testing.T) {
	db := openScratchDB(t, "calserver_jobs_pendinglimit")
	q := newTestQueue(t, db)
	limit := WithPendingLimit("principals/alice", 2)

	mustEnqueue(t, q, senderArgs("principals/alice", "u1", "bob@ext.example", "1"), limit)
	mustEnqueue(t, q, senderArgs("principals/alice", "u2", "bob@ext.example", "1"), limit)
	err := q.Enqueue(t.Context(), "imip_send", senderArgs("principals/alice", "u3", "bob@ext.example", "1"), limit)
	if !errors.Is(err, ErrPendingLimit) {
		t.Fatalf("third enqueue: %v, want ErrPendingLimit", err)
	}
	if n := countJobs(t, db); n != 2 {
		t.Fatalf("%d jobs stored, want 2", n)
	}
	mustEnqueue(t, q, senderArgs("principals/carol", "u3", "bob@ext.example", "1"),
		WithPendingLimit("principals/carol", 2))

	// A job that left the pending state frees its place.
	claimOnly(t, q)
	mustEnqueue(t, q, senderArgs("principals/alice", "u3", "bob@ext.example", "1"), limit)
}
