package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// store is the jobs-table persistence layer. It owns every SQL statement the
// queue runs (like internal/push owns its own queries) over the shared
// database/sql pool. Each method is a single autocommit statement — the claim
// commits before the handler runs, so no row lock is ever held across an SMTP
// send (D9).
type store struct{ db *sql.DB }

// encCredential bundles the three at-rest credential columns so a nil means
// "relay job, no credential" without three parallel nullable params.
type encCredential struct {
	ciphertext []byte
	nonce      []byte
	keyID      int16
}

// enqueue inserts a job, or — when a pending job already exists for the same
// (uid, recipient, method, sender) — supersedes it iff the incoming revision is
// newer by (SEQUENCE, DTSTAMP), else no-ops (D10). A missing SEQUENCE sorts as 0
// and a missing DTSTAMP as the empty string, so a re-issued PUT with identical
// args is an older-or-equal no-op. Rows whose args lack uid, recipient or method
// never collide (a NULL in the index tuple), so a non-iMIP worker just always
// inserts.
//
// The sender (args.principal, args.envelope_from) is part of the identity
// because UID, recipient and SEQUENCE are all chosen by the client: without it
// one user's job for the same UID and recipient replaced another user's pending
// mail, or made their enqueue a silent no-op. The recipient is compared
// lower-cased so two spellings of one mailbox coalesce. The conflict target
// must stay in step with jobs_coalesce_ix (migration 0006) and with
// reconcileRevision below.
func (s *store) enqueue(ctx context.Context, queue, worker string, args json.RawMessage, maxAttempts int, scheduledAt time.Time, cred *encCredential) error {
	var ct, nonce []byte
	var keyID any
	if cred != nil {
		ct, nonce, keyID = cred.ciphertext, cred.nonce, cred.keyID
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO jobs (queue, worker, args, state, max_attempts, scheduled_at,
                  enc_credential, enc_nonce, key_id)
VALUES ($1, $2, $3::jsonb || jsonb_build_object('enqueued', `+enqueuedStamp+`),
        'available', $4, $5, $6, $7, $8)
ON CONFLICT ((args->>'uid'), lower(args->>'recipient'), (args->>'method'),
             COALESCE(args->>'principal', ''), COALESCE(args->>'envelope_from', ''))
    WHERE state = 'available'
DO UPDATE SET
    args           = EXCLUDED.args,
    enc_credential = EXCLUDED.enc_credential,
    enc_nonce      = EXCLUDED.enc_nonce,
    key_id         = EXCLUDED.key_id,
    max_attempts   = EXCLUDED.max_attempts,
    -- A newer revision starts its retries afresh. The same revision again
    -- (equal SEQUENCE and DTSTAMP, later only by enqueued) takes the later
    -- body but keeps the retry accounting, so a client re-PUTting an
    -- unchanged event cannot keep a failing send from its backoff and its
    -- max_attempts.
    attempt        = CASE WHEN `+newerRevision+` THEN 0 ELSE jobs.attempt END,
    scheduled_at   = CASE WHEN `+newerRevision+` THEN EXCLUDED.scheduled_at ELSE jobs.scheduled_at END,
    -- Restart the credential TTL clock: the supersede wrote a fresh credential,
    -- so its purge window runs from now, not from the original insert.
    inserted_at    = now(),
    last_error     = CASE WHEN `+newerRevision+` THEN NULL ELSE jobs.last_error END
WHERE `+revisionOf("EXCLUDED")+` > `+revisionOf("jobs"),
		queue, worker, []byte(args), maxAttempts, scheduledAt, ct, nonce, keyID)
	return err
}

// revisionOf is the order in which iMIP jobs of one identity supersede each
// other: (SEQUENCE, DTSTAMP, enqueued). DTSTAMP has one-second resolution
// and a REPLY keeps the organizer's SEQUENCE, so an Accept then a Decline in
// the same second tied, and the Decline, not strictly newer, was dropped
// without a word (review-2026-12 S5). enqueued, the database's clock at the
// enqueue, breaks the tie in favour of the later one; rows queued before it
// existed compare as the earliest.
func revisionOf(row string) string {
	return "(COALESCE((" + row + ".args->>'sequence')::bigint, 0), COALESCE(" + row + ".args->>'dtstamp', ''), COALESCE(" + row + ".args->>'enqueued', ''))"
}

// newerRevision compares an upsert's incoming row with the pending one by
// (SEQUENCE, DTSTAMP) alone: true for a newer revision, false for the same
// one enqueued again.
var newerRevision = "(COALESCE((EXCLUDED.args->>'sequence')::bigint, 0), COALESCE(EXCLUDED.args->>'dtstamp', '')) > " +
	"(COALESCE((jobs.args->>'sequence')::bigint, 0), COALESCE(jobs.args->>'dtstamp', ''))"

// enqueuedStamp is the database clock as a string that sorts as it ticks,
// to the microsecond.
const enqueuedStamp = `to_char(clock_timestamp() AT TIME ZONE 'UTC', 'YYYYMMDDHH24MISSUS')`

// enqueueLatest inserts a latest-wins job (Queue.EnqueueLatest), stamping the
// coalesce key and generation into args. A pending job for the same (worker,
// key) is replaced only by a strictly newer generation; the replacement resets
// retry accounting exactly as the iMIP supersede does. Arbitrated by
// jobs_latest_ix; these rows never carry the iMIP keys, so jobs_coalesce_ix is
// unaffected.
func (s *store) enqueueLatest(ctx context.Context, queue, worker, key string, generation int64, args json.RawMessage, maxAttempts int, scheduledAt time.Time) error {
	_, err := s.db.ExecContext(ctx, `
INSERT INTO jobs (queue, worker, args, state, max_attempts, scheduled_at)
VALUES ($1, $2, $3::jsonb || jsonb_build_object('coalesce_key', $4::text, 'generation', $5::bigint),
        'available', $6, $7)
ON CONFLICT (worker, (args->>'coalesce_key')) WHERE state = 'available' AND args ? 'coalesce_key'
DO UPDATE SET
    queue        = EXCLUDED.queue,
    args         = EXCLUDED.args,
    max_attempts = EXCLUDED.max_attempts,
    attempt      = 0,
    scheduled_at = EXCLUDED.scheduled_at,
    inserted_at  = now(),
    last_error   = NULL
WHERE (EXCLUDED.args->>'generation')::bigint > (jobs.args->>'generation')::bigint`,
		queue, worker, []byte(args), key, generation, maxAttempts, scheduledAt)
	return err
}

// pendingFor counts worker's pending jobs enqueued for principal
// (args.principal), stopping at limit: the caller only needs to know whether
// the limit is reached. The predicate repeats jobs_pending_principal_ix's so
// the count is answered from that index and never reads a job's args, which
// hold a whole framed message each.
func (s *store) pendingFor(ctx context.Context, worker, principal string, limit int) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `
SELECT count(*) FROM (
    SELECT 1 FROM jobs
     WHERE worker = $1 AND args->>'principal' = $2
       AND state = 'available' AND args ? 'principal'
     LIMIT $3) pending`, worker, principal, limit).Scan(&n)
	return n, err
}

// isUniqueViolation reports a Postgres unique_violation (23505).
func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

// claimed is a row the claim loop handed to a worker: identity, payload, retry
// accounting, and the (still-encrypted) credential columns.
type claimed struct {
	id          int64
	queue       string
	worker      string
	args        json.RawMessage
	attempt     int
	maxAttempts int
	cred        *encCredential
}

// claim atomically flips the oldest due, available job in queue to 'executing'
// (incrementing attempt, stamping attempted_at) and returns it, or nil when
// none is due. FOR UPDATE SKIP LOCKED distributes across workers and nodes; the
// UPDATE commits immediately, so the row lock is held for microseconds (D9).
//
// Only jobs of the given workers, those this node has handlers for, are
// claimed: in a rolling deploy, or with configs that differ, a node without
// a handler claimed and discarded the others' jobs (review-2026-12 A6).
func (s *store) claim(ctx context.Context, queue string, workers []string) (*claimed, error) {
	if len(workers) == 0 {
		return nil, nil
	}
	row := s.db.QueryRowContext(ctx, `
UPDATE jobs SET state = 'executing', attempt = attempt + 1, attempted_at = now()
WHERE id = (
    SELECT id FROM jobs
    WHERE queue = $1 AND state = 'available' AND scheduled_at <= now()
      AND worker = ANY($2)
    ORDER BY scheduled_at
    FOR UPDATE SKIP LOCKED
    LIMIT 1
)
RETURNING id, queue, worker, args, attempt, max_attempts, enc_credential, enc_nonce, key_id`,
		queue, workers)
	var (
		c        claimed
		rawArgs  []byte
		ct, nnce []byte
		keyID    sql.NullInt16
	)
	if err := row.Scan(&c.id, &c.queue, &c.worker, &rawArgs, &c.attempt, &c.maxAttempts, &ct, &nnce, &keyID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	c.args = rawArgs
	if ct != nil {
		c.cred = &encCredential{ciphertext: ct, nonce: nnce, keyID: keyID.Int16}
	}
	return &c, nil
}

// errStaleClaim reports a settle that found the row no longer executing the
// claimed attempt — reclaimed (and perhaps claimed again), cancelled or
// re-queued while the handler ran. Nothing was written.
var errStaleClaim = errors.New("jobs: claim is stale")

// settled maps a guarded settle UPDATE that matched no row to errStaleClaim.
func settled(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return errStaleClaim
	}
	return nil
}

// complete marks a successful job terminal and NULLs its credential — a
// delivered send never needs it again (D12 lifecycle).
func (s *store) complete(ctx context.Context, c *claimed) error {
	return settled(s.db.ExecContext(ctx, `
UPDATE jobs SET state = 'completed', completed_at = now(), last_error = NULL,
    enc_credential = NULL, enc_nonce = NULL, key_id = NULL
WHERE id = $1 AND state = 'executing' AND attempt = $2`, c.id, c.attempt))
}

// reschedule returns a transiently-failed job to the queue, due after backoff,
// keeping its credential for the next attempt.
//
// The job may meet a pending sibling that was enqueued while it executed, and
// only one may be 'available' per coalesce identity (jobs_latest_ix for a
// latest-wins job, jobs_coalesce_ix for an iMIP revision). The newer of the two
// survives — a pending sibling wins a tie, being the fresher enqueue — and the
// other is discarded as superseded (reconcilePending). A sibling inserted
// between the check and the update surfaces as a unique violation; the whole
// decision is simply retried.
func (s *store) reschedule(ctx context.Context, c *claimed, runAt time.Time, lastErr string) error {
	var err error
	for try := 0; try < 3; try++ {
		if err = s.rescheduleOnce(ctx, c, runAt, lastErr); !isUniqueViolation(err) {
			return err
		}
	}
	return err
}

func (s *store) rescheduleOnce(ctx context.Context, c *claimed, runAt time.Time, lastErr string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	id := c.id
	var locked int64
	err = tx.QueryRowContext(ctx, `
SELECT id FROM jobs WHERE id = $1 AND state = 'executing' AND attempt = $2 FOR UPDATE`,
		id, c.attempt).Scan(&locked)
	if errors.Is(err, sql.ErrNoRows) {
		return errStaleClaim
	}
	if err != nil {
		return err
	}
	superseded, err := reconcilePending(ctx, tx, id, "superseded by a newer generation awaiting retry")
	if err != nil {
		return err
	}
	if superseded {
		if _, err := tx.ExecContext(ctx, `
UPDATE jobs SET state = 'discarded', completed_at = now(), last_error = $2
WHERE id = $1`, id, "superseded by a newer pending job; last error: "+lastErr); err != nil {
			return err
		}
		return tx.Commit()
	}
	if _, err := tx.ExecContext(ctx, `
UPDATE jobs SET state = 'available', scheduled_at = $2, last_error = $3
WHERE id = $1`, id, runAt, lastErr); err != nil {
		return err
	}
	return tx.Commit()
}

// reconcilePending settles job id, which is about to become pending, against
// the pending job that shares its coalesce identity, if any. It reports
// superseded when that sibling is the same revision or newer: the caller must
// then discard id instead of requeueing it. An older sibling is discarded
// here, with siblingErr as its last_error. Run in tx with id locked.
//
// A latest-wins job (args.coalesce_key) is compared by generation; any other
// job by its iMIP revision. A job with neither identity has no sibling.
func reconcilePending(ctx context.Context, tx *sql.Tx, id int64, siblingErr string) (superseded bool, err error) {
	var worker string
	var key sql.NullString
	var gen sql.NullInt64
	err = tx.QueryRowContext(ctx, `
SELECT worker, args->>'coalesce_key', (args->>'generation')::bigint FROM jobs WHERE id = $1`,
		id).Scan(&worker, &key, &gen)
	if err != nil {
		return false, err
	}
	if key.Valid {
		return reconcileSibling(ctx, tx, worker, key.String, id, gen.Int64, siblingErr)
	}
	return reconcileRevision(ctx, tx, id, siblingErr)
}

// reconcileRevision is reconcilePending for an iMIP job: the sibling is the
// pending job with the same (uid, recipient, method, sender), the identity
// jobs_coalesce_ix keeps unique, and the order is (SEQUENCE, DTSTAMP) as in
// enqueue. Without this an older revision that failed transiently could not
// return to 'available' while a newer one was pending: the update hit the
// unique index, the job stayed 'executing', and every reclaim pass failed on
// it again.
func reconcileRevision(ctx context.Context, tx *sql.Tx, id int64, siblingErr string) (superseded bool, err error) {
	var otherID int64
	var otherWins bool
	err = tx.QueryRowContext(ctx, `
SELECT o.id, `+revisionOf("o")+` >= `+revisionOf("j")+`
  FROM jobs j
  JOIN jobs o
    ON o.id <> j.id AND o.state = 'available'
   AND o.args->>'uid' = j.args->>'uid'
   AND lower(o.args->>'recipient') = lower(j.args->>'recipient')
   AND o.args->>'method' = j.args->>'method'
   AND COALESCE(o.args->>'principal', '') = COALESCE(j.args->>'principal', '')
   AND COALESCE(o.args->>'envelope_from', '') = COALESCE(j.args->>'envelope_from', '')
 WHERE j.id = $1
   FOR UPDATE OF o`, id).Scan(&otherID, &otherWins)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return false, nil
	case err != nil:
		return false, err
	case otherWins:
		return true, nil
	}
	_, err = tx.ExecContext(ctx, `
UPDATE jobs SET state = 'discarded', completed_at = now(), last_error = $2
WHERE id = $1`, otherID, siblingErr)
	return false, err
}

// reconcileSibling settles a latest-wins job (id, generation gen) that is about
// to become pending against its key's pending sibling, if any, since only one
// may be pending (jobs_latest_ix). A sibling of the same or a newer
// generation wins — the caller must then not requeue id — and an older one is
// discarded with siblingErr as its last_error. Run in tx with id locked.
func reconcileSibling(ctx context.Context, tx *sql.Tx, worker, key string, id, gen int64, siblingErr string) (superseded bool, err error) {
	var otherID, otherGen int64
	err = tx.QueryRowContext(ctx, `
SELECT id, (args->>'generation')::bigint FROM jobs
 WHERE worker = $1 AND args ? 'coalesce_key' AND args->>'coalesce_key' = $2
   AND state = 'available' AND id <> $3
   FOR UPDATE`, worker, key, id).Scan(&otherID, &otherGen)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return false, nil
	case err != nil:
		return false, err
	case otherGen >= gen:
		return true, nil
	}
	_, err = tx.ExecContext(ctx, `
UPDATE jobs SET state = 'discarded', completed_at = now(), last_error = $2
WHERE id = $1`, otherID, siblingErr)
	return false, err
}

// discard marks a job terminally failed but KEEPS enc_credential: a given-up
// per-user send can still be resent manually via calctl until the TTL sweep
// clears the credential (D5b/D12). completed_at doubles as the settled-at time
// for pruning.
func (s *store) discard(ctx context.Context, c *claimed, lastErr string) error {
	return settled(s.db.ExecContext(ctx, `
UPDATE jobs SET state = 'discarded', completed_at = now(), last_error = $3
WHERE id = $1 AND state = 'executing' AND attempt = $2`, c.id, c.attempt, lastErr))
}

// reclaimOrphans resets 'executing' rows whose claim is older than the cutoff —
// a worker that died mid-send — back to 'available', or to 'discarded' when
// they are out of attempts. Without this the durability goal half-fails for the
// jobs a crash was meant to save (D9). Returns the number reclaimed.
//
// Each orphan is reclaimed in its own transaction, oldest first. One that
// returns to 'available' is first settled against the pending job with its
// coalesce identity, exactly as a reschedule is (reconcilePending), so only
// the newest stays pending: an orphan outranked by a pending sibling is
// discarded as superseded, and a pending sibling older than the orphan yields
// to it. A single statement over all orphans failed as a whole when one row
// collided with a unique index, and then no orphan on the node was reclaimed
// on any pass; here a row that cannot be reclaimed is reported in the returned
// error and the others still are.
func (s *store) reclaimOrphans(ctx context.Context, cutoff time.Time) (int64, error) {
	ids, err := s.orphanIDs(ctx, cutoff)
	if err != nil {
		return 0, err
	}
	var n int64
	var failed []error
	for _, id := range ids {
		reclaimed, err := s.reclaimOrphan(ctx, id, cutoff)
		if err != nil {
			failed = append(failed, fmt.Errorf("job %d: %w", id, err))
			continue
		}
		if reclaimed {
			n++
		}
	}
	return n, errors.Join(failed...)
}

func (s *store) orphanIDs(ctx context.Context, cutoff time.Time) ([]int64, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT id FROM jobs WHERE state = 'executing' AND attempted_at < $1 ORDER BY id`, cutoff)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// reclaimOrphan reclaims one orphan, retrying when a sibling enqueued between
// the check and the update turns up as a unique violation (as reschedule does).
func (s *store) reclaimOrphan(ctx context.Context, id int64, cutoff time.Time) (bool, error) {
	var err error
	for try := 0; try < 3; try++ {
		var reclaimed bool
		if reclaimed, err = s.reclaimOrphanOnce(ctx, id, cutoff); !isUniqueViolation(err) {
			return reclaimed, err
		}
	}
	return false, err
}

func (s *store) reclaimOrphanOnce(ctx context.Context, id int64, cutoff time.Time) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	var exhausted bool
	err = tx.QueryRowContext(ctx, `
SELECT attempt >= max_attempts FROM jobs
 WHERE id = $1 AND state = 'executing' AND attempted_at < $2 FOR UPDATE`, id, cutoff).Scan(&exhausted)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil // settled, or claimed again, since it was listed
	}
	if err != nil {
		return false, err
	}
	lastErr := "reclaimed: worker vanished mid-send"
	superseded := false
	if !exhausted {
		superseded, err = reconcilePending(ctx, tx, id, "superseded by a newer generation reclaimed for retry")
		if err != nil {
			return false, err
		}
		if superseded {
			lastErr = "reclaimed: superseded by a newer job for the same key"
		}
	}
	if exhausted || superseded {
		_, err = tx.ExecContext(ctx, `
UPDATE jobs SET state = 'discarded', completed_at = now(), last_error = $2 WHERE id = $1`, id, lastErr)
	} else {
		// A reclaimed job is due now (retry promptly); a fresh scheduled_at also
		// keeps its credential from being immediately purge-eligible.
		_, err = tx.ExecContext(ctx, `
UPDATE jobs SET state = 'available', scheduled_at = now(), last_error = $2 WHERE id = $1`, id, lastErr)
	}
	if err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// purgeCredentials clears a stored credential once the job no longer needs it —
// a backstop that must never fire on a job still working through its retry
// schedule. Because each transient failure pushes scheduled_at forward by the
// (increasing) backoff, a live job's credential lifetime grows with its schedule
// instead of expiring at a fixed age from insert (D12). A credential is dropped
// only when:
//   - the send GAVE UP (discarded) more than `grace` ago — the manual-resend
//     window closes (D5b); or
//   - an 'available' job is overdue by more than `grace` (scheduled_at long
//     past, never claimed — a stuck/abandoned row, not the normal cadence where
//     scheduled_at sits at or ahead of now).
//
// 'executing' rows are left to reclaimOrphans (which keys off attempted_at and
// resets scheduled_at to now on the reclaim, so a reclaimed job is never
// immediately purge-eligible). Touches only the secret columns, leaving the row
// for ops visibility.
//
// The two counts are reported separately: a purge of an 'available' row means
// a per-user send will now be discarded by its handler instead of delivered
// (audit 3.5), i.e. the queue is not keeping up, which an operator must see.
func (s *store) purgeCredentials(ctx context.Context, grace time.Time) (discarded, available int64, err error) {
	rows, err := s.db.QueryContext(ctx, `
UPDATE jobs SET enc_credential = NULL, enc_nonce = NULL, key_id = NULL
WHERE enc_credential IS NOT NULL AND (
    (state = 'discarded' AND completed_at < $1) OR
    (state = 'available' AND scheduled_at < $1)
)
RETURNING state`, grace)
	if err != nil {
		return 0, 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var state string
		if err := rows.Scan(&state); err != nil {
			return discarded, available, err
		}
		if state == "available" {
			available++
		} else {
			discarded++
		}
	}
	return discarded, available, rows.Err()
}

// pruneTerminal deletes settled rows past the retention window (multi-KB bodies
// live in args, so this is not optional — step 7). Credentials on discarded rows
// are already gone via purgeCredentials by the time retention elapses.
func (s *store) pruneTerminal(ctx context.Context, cutoff time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, `
DELETE FROM jobs WHERE state IN ('completed', 'discarded') AND completed_at < $1`, cutoff)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// discardUnhandled discards the available jobs of workers not in handled
// that have been due since before cutoff, and counts them by worker.
func (s *store) discardUnhandled(ctx context.Context, handled []string, cutoff time.Time) (map[string]int, error) {
	if len(handled) == 0 {
		return nil, nil // a node that runs no workers does not judge
	}
	rows, err := s.db.QueryContext(ctx, `
UPDATE jobs SET state = 'discarded', completed_at = now(),
       last_error = 'no node had a handler for worker ' || worker
 WHERE state = 'available' AND scheduled_at < $1 AND NOT (worker = ANY($2))
RETURNING worker`, cutoff, handled)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var worker string
		if err := rows.Scan(&worker); err != nil {
			return nil, err
		}
		out[worker]++
	}
	return out, rows.Err()
}
