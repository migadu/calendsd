-- The iMIP coalesce identity gains the sender, and a principal's pending jobs
-- become countable.
--
-- jobs_coalesce_ix (0002) allowed one pending job per (uid, recipient,
-- method). All three, and the SEQUENCE that orders revisions, are chosen by
-- the client, and the index spanned every user of the server: a job for the
-- same UID and recipient with a higher SEQUENCE replaced another user's
-- pending mail, and a pending job with a huge SEQUENCE made the other user's
-- enqueue a no-op. The identity now includes who the job was enqueued for:
-- args.principal (the authenticated principal, on jobs enqueued from this
-- version on) and args.envelope_from (which already separates per-user jobs
-- enqueued before it). Both are COALESCEd because a unique index treats NULL
-- as distinct from everything, which would switch coalescing off for any job
-- lacking one of them. The recipient is lower-cased so two spellings of one
-- mailbox coalesce. internal/jobs/store.go (enqueue's ON CONFLICT target and
-- reconcileRevision) repeats these expressions and must change with them.
--
-- The new key is the old one plus two columns, so rows that were unique
-- before still are and the build cannot fail on existing data. DROP INDEX
-- takes an ACCESS EXCLUSIVE lock on jobs and CREATE UNIQUE INDEX a SHARE lock,
-- both held until this migration's transaction ends: enqueues, claims and
-- settles wait for the length of one index build over a table whose settled
-- rows are pruned after a day. CONCURRENTLY is not available inside the
-- migration transaction. A server binary older than this migration names the
-- old three-column conflict target, which no longer matches an index, so its
-- enqueues fail and its sends fall back to synchronous delivery until it is
-- replaced; apply this together with the binary.
DROP INDEX IF EXISTS jobs_coalesce_ix;
CREATE UNIQUE INDEX IF NOT EXISTS jobs_coalesce_ix ON jobs (
    (args->>'uid'), lower(args->>'recipient'), (args->>'method'),
    COALESCE(args->>'principal', ''), COALESCE(args->>'envelope_from', '')
) WHERE state = 'available';

-- Counting a principal's pending jobs (jobs.WithPendingLimit) from this index
-- answers the cap check without reading any job's args, which hold a whole
-- framed message each.
CREATE INDEX IF NOT EXISTS jobs_pending_principal_ix ON jobs (
    worker, (args->>'principal')
) WHERE state = 'available' AND args ? 'principal';
