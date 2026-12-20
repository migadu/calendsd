// Package jobs is a small durable, Postgres-backed work queue (docs/design/JOB-QUEUE-PLAN.md).
// It exists so background work — today only iMIP scheduling mail — survives a
// process restart, which the in-memory caldav.SendQueue could not.
//
// Shape: one general `jobs` table (Oban-shaped, so a future Elixir/Oban move is
// a column mapping), a claim-then-release worker loop, and periodic reclaim /
// credential-TTL / prune sweeps. A handler's return value decides the outcome:
// nil completes, Discard(err) fails terminally now, any other error reschedules
// with backoff until MaxAttempts.
//
// STANDING INVARIANT (D8): a job's Args is inspectable JSONB and MUST NOT carry
// a secret. The one secret the queue handles — a per-user submission password
// for metered send-as-user retries (D12) — travels only through WithCredential,
// is AEAD-encrypted into dedicated columns before it touches disk, is decrypted
// into Job.Credential only for the handler, and is zeroed right after. The next
// worker author must keep secrets out of Args.
package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/migadu/calendsd/internal/pgdial"
)

// notifyChannel is the LISTEN/NOTIFY channel an Enqueue pings so an idle worker
// (possibly on another node) wakes at once instead of waiting for the tick.
const notifyChannel = "jobs"

// Defaults chosen to match the in-memory SendQueue's feel; all overridable.
var defaultBackoff = []time.Duration{
	30 * time.Second, 2 * time.Minute, 5 * time.Minute, 15 * time.Minute, 30 * time.Minute,
}

const (
	defaultWorkers       = 4
	defaultReclaimAfter  = 5 * time.Minute  // must exceed the mailer timeout (D9)
	defaultCredentialTTL = time.Hour        // grace after give-up/abandonment (D12)
	defaultRetention     = 24 * time.Hour   // keep settled rows this long for ops
	defaultSweep         = time.Minute      // reclaim/purge/prune + future-due catch-up
	defaultIdle          = 30 * time.Second // max nap when no job is due and no wake arrives
)

// Job is one claimed unit of work handed to a Handler.
type Job struct {
	ID          int64
	Queue       string
	Worker      string
	Args        json.RawMessage
	Attempt     int // this attempt's number (1 on the first try)
	MaxAttempts int
	// Credential is the decrypted submission password for a per-user send, or
	// nil for a relay-identity job. It is valid only for the duration of the
	// handler call; the queue zeroes it as soon as the handler returns.
	Credential []byte
}

// Handler runs a job. Return nil to complete it, Discard(err) to fail it
// terminally now (a permanent error — e.g. a 5xx, D11), or any other error to
// reschedule it with backoff until MaxAttempts is reached. The handler owns any
// terminal side effect (the iMIP handler writes SCHEDULE-STATUS back).
type Handler func(ctx context.Context, j Job) error

// discardErr marks an error as terminal so the queue discards instead of
// retrying. Use Discard to construct it.
type discardErr struct{ err error }

func (d *discardErr) Error() string { return d.err.Error() }
func (d *discardErr) Unwrap() error { return d.err }

// Discard wraps err to tell the queue this failure is permanent: mark the job
// discarded now rather than retrying to exhaustion (D11).
func Discard(err error) error { return &discardErr{err: err} }

// IsDiscard reports whether err was produced by Discard — a terminal failure the
// queue will not retry. Handlers and their tests use it to tell a permanent
// rejection from a transient one.
func IsDiscard(err error) bool {
	var d *discardErr
	return errors.As(err, &d)
}

// Config tunes a Queue. The zero value is usable (all fields default).
type Config struct {
	// DSN opens the dedicated LISTEN connection (pgx); empty disables
	// LISTEN/NOTIFY and the queue relies on the sweep tick alone (fine for
	// single-process tests).
	DSN string
	// Keyring encrypts/decrypts per-user credentials (D12). Nil means no key is
	// configured: Enqueue with WithCredential is refused and the per-user
	// durable path is off (D5b applies upstream).
	Keyring *Keyring
	// Queues the worker loops drain; empty means just "default".
	Queues       []string
	Workers      int             // claim loops per queue
	Backoff      []time.Duration // delay after failure n (n from 0); last entry repeats
	ReclaimAfter time.Duration   // 'executing' older than this is reclaimed (> mailer timeout)
	// CredentialTTL is the grace period a credential lingers after the job stops
	// needing it — after it gave up (discarded, for a manual resend) or went
	// overdue/abandoned. The active retry window needs no coverage here: a
	// retrying job keeps its credential automatically (its lifetime tracks the
	// backoff-lengthening schedule — D12), so this can be short.
	CredentialTTL time.Duration
	Retention     time.Duration // settled rows are pruned once older than this
	SweepInterval time.Duration // reclaim/purge/prune + future-due catch-up cadence
	Logger        *slog.Logger
}

// Queue is a durable work queue over one Postgres database. Register handlers,
// Start it with the server lifecycle, then Enqueue from request paths.
type Queue struct {
	store    *store
	cfg      Config
	registry map[string]Handler
	log      *slog.Logger
	wake     chan struct{}
	running  sync.WaitGroup // Start's goroutines, for Wait
}

// New builds a queue over db. Register handlers before Start.
func New(db *sql.DB, cfg Config) *Queue {
	if cfg.Workers <= 0 {
		cfg.Workers = defaultWorkers
	}
	if len(cfg.Backoff) == 0 {
		cfg.Backoff = defaultBackoff
	}
	if cfg.ReclaimAfter <= 0 {
		cfg.ReclaimAfter = defaultReclaimAfter
	}
	if cfg.CredentialTTL <= 0 {
		cfg.CredentialTTL = defaultCredentialTTL
	}
	if cfg.Retention <= 0 {
		cfg.Retention = defaultRetention
	}
	if cfg.SweepInterval <= 0 {
		cfg.SweepInterval = defaultSweep
	}
	if len(cfg.Queues) == 0 {
		cfg.Queues = []string{"default"}
	}
	log := cfg.Logger
	if log == nil {
		log = slog.Default()
	}
	return &Queue{
		store:    &store{db: db},
		cfg:      cfg,
		registry: map[string]Handler{},
		log:      log,
		wake:     make(chan struct{}, cfg.Workers*len(cfg.Queues)),
	}
}

// Register wires a handler for a worker name. Call before Start; not safe to
// call concurrently with a running queue.
func (q *Queue) Register(worker string, h Handler) { q.registry[worker] = h }

// workers lists the workers this queue has handlers for, the jobs it claims.
func (q *Queue) workers() []string {
	out := make([]string, 0, len(q.registry))
	for w := range q.registry {
		out = append(out, w)
	}
	return out
}

// EncryptsCredentials reports whether a keyring is configured, i.e. whether
// Enqueue can accept a WithCredential job (the per-user durable path — D12).
// Callers fall back to a synchronous send / D5b when it returns false.
func (q *Queue) EncryptsCredentials() bool { return q.cfg.Keyring != nil }

// Opt configures one Enqueue.
type Opt func(*enqueueOpts)

type enqueueOpts struct {
	queue       string
	maxAttempts int
	scheduledAt time.Time
	credential  []byte
	// pendingOwner / pendingMax come from WithPendingLimit; zero means no cap.
	pendingOwner string
	pendingMax   int
}

// ErrPendingLimit is returned by Enqueue when WithPendingLimit's cap is
// reached. Nothing was queued.
var ErrPendingLimit = errors.New("jobs: too many pending jobs for this principal")

// WithPendingLimit refuses the enqueue (ErrPendingLimit) when the worker
// already has max pending jobs whose args.principal is principal, so one
// account cannot fill the table: an iMIP job's args hold a whole framed
// message. The args must carry that same principal for the job to count
// against later enqueues. The count is taken just before the insert, not
// under a lock, so concurrent enqueues can overshoot by their number; a job
// that would only supersede a pending one is refused too once the cap is hit.
func WithPendingLimit(principal string, max int) Opt {
	return func(o *enqueueOpts) { o.pendingOwner, o.pendingMax = principal, max }
}

// WithCredential attaches a submission password to a per-user job; the queue
// encrypts it before insert (D12). Requires a Keyring — Enqueue errors without
// one, so callers must fall back to a synchronous send / D5b when no key is set.
func WithCredential(pw []byte) Opt { return func(o *enqueueOpts) { o.credential = pw } }

// HasCredential reports whether opts include WithCredential. A stand-in for
// the queue (a test double behind a narrow interface) cannot otherwise tell a
// per-user enqueue from a relay one, since options are opaque.
func HasCredential(opts ...Opt) bool { return applyOpts(opts).credential != nil }

// WithQueue routes the job to a named queue (default "default").
func WithQueue(name string) Opt { return func(o *enqueueOpts) { o.queue = name } }

// WithMaxAttempts overrides the retry ceiling for this job.
func WithMaxAttempts(n int) Opt { return func(o *enqueueOpts) { o.maxAttempts = n } }

// WithDelay makes the job first eligible after d (backoff/scheduling).
func WithDelay(d time.Duration) Opt {
	return func(o *enqueueOpts) { o.scheduledAt = time.Now().Add(d) }
}

// Enqueue persists a job for worker with the given args (marshalled to JSONB;
// it MUST NOT contain a secret — D8). A per-user job passes WithCredential; the
// password is AEAD-encrypted into dedicated columns, never into args. Enqueue
// coalesces per (uid, recipient, method, sender): a newer revision supersedes a
// pending job, an older/equal re-issue is a no-op (D10).
func (q *Queue) Enqueue(ctx context.Context, worker string, args any, opts ...Opt) error {
	o := applyOpts(opts)
	raw, err := json.Marshal(args)
	if err != nil {
		return fmt.Errorf("jobs: marshal args: %w", err)
	}
	if o.pendingMax > 0 {
		n, err := q.store.pendingFor(ctx, worker, o.pendingOwner, o.pendingMax)
		if err != nil {
			return fmt.Errorf("jobs: count pending: %w", err)
		}
		if n >= o.pendingMax {
			return ErrPendingLimit
		}
	}
	var cred *encCredential
	if o.credential != nil {
		ct, nonce, keyID, err := q.cfg.Keyring.Encrypt(o.credential, credentialAAD(worker, raw))
		if err != nil {
			return fmt.Errorf("jobs: encrypt credential: %w", err)
		}
		cred = &encCredential{ciphertext: ct, nonce: nonce, keyID: keyID}
	}
	if err := q.store.enqueue(ctx, o.queue, worker, raw, o.maxAttempts, o.scheduledAt, cred); err != nil {
		return fmt.Errorf("jobs: enqueue: %w", err)
	}
	q.wakeAll(ctx)
	return nil
}

// applyOpts resolves an Enqueue's options over the defaults.
func applyOpts(opts []Opt) enqueueOpts {
	o := enqueueOpts{queue: "default", maxAttempts: 6}
	for _, fn := range opts {
		fn(&o)
	}
	if o.scheduledAt.IsZero() {
		o.scheduledAt = time.Now()
	}
	return o
}

// wakeAll wakes this process's idle workers and, through NOTIFY, other
// nodes'. The NOTIFY is best-effort; a failure just means peers rely on their
// tick.
func (q *Queue) wakeAll(ctx context.Context) {
	q.signalWake()
	if _, err := q.store.db.ExecContext(ctx, `SELECT pg_notify($1, '')`, notifyChannel); err != nil {
		q.log.Debug("jobs: pg_notify failed", "err", err)
	}
}

// EnqueueLatest persists a relay-identity job that coalesces latest-wins per
// (worker, key): while a job for the same key is still pending ('available'), a
// higher generation replaces its args and resets its retry state, and an equal
// or lower generation is a no-op. The queue stamps args.coalesce_key and
// args.generation, so args must marshal to a JSON object. generation must be
// monotonic per key (share_notify uses the sharee's instance id).
//
// Coalescing only covers pending jobs: one already executing may still send,
// and a retry or reclaim of it yields to a newer pending generation (see
// store.reschedule and store.reclaimOrphans) rather than violating the index.
// WithCredential is refused — these jobs never carry a secret.
func (q *Queue) EnqueueLatest(ctx context.Context, worker, key string, generation int64, args any, opts ...Opt) error {
	o := applyOpts(opts)
	if o.credential != nil {
		return errors.New("jobs: EnqueueLatest does not take a credential")
	}
	if key == "" {
		return errors.New("jobs: EnqueueLatest needs a coalesce key")
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return fmt.Errorf("jobs: marshal args: %w", err)
	}
	if len(raw) == 0 || raw[0] != '{' {
		return errors.New("jobs: EnqueueLatest args must be a JSON object")
	}
	if err := q.store.enqueueLatest(ctx, o.queue, worker, key, generation, raw, o.maxAttempts, o.scheduledAt); err != nil {
		return fmt.Errorf("jobs: enqueue: %w", err)
	}
	q.wakeAll(ctx)
	return nil
}

// Start runs the claim loops, the LISTEN wake, and the sweep tick until ctx is
// cancelled. It spawns its goroutines and returns; it never returns an error
// the caller must act on. Register all handlers first, and call Wait after
// cancelling ctx so in-flight jobs settle before the process exits.
func (q *Queue) Start(ctx context.Context) {
	for _, queue := range q.cfg.Queues {
		for i := 0; i < q.cfg.Workers; i++ {
			q.goRun(ctx, "worker "+queue, func() { q.workerLoop(ctx, queue) })
		}
	}
	q.goRun(ctx, "sweep", func() { q.sweepLoop(ctx) })
	if q.cfg.DSN != "" {
		q.goRun(ctx, "listen", func() { q.listenLoop(ctx) })
	}
}

// Wait blocks until every goroutine Start spawned has returned: after ctx is
// cancelled, once each running job's handler has returned and its outcome is
// recorded.
func (q *Queue) Wait() { q.running.Wait() }

// goRun runs loop on its own goroutine until it returns. A panic outside a
// handler (claiming, settling, sweeping) is logged and the loop restarted
// after a pause, so the queue keeps running instead of taking the process
// down; a job claimed when it hit is reclaimed by the sweep.
func (q *Queue) goRun(ctx context.Context, name string, loop func()) {
	q.running.Add(1)
	go func() {
		defer q.running.Done()
		for !q.runLoop(name, loop) {
			t := time.NewTimer(loopRestartDelay)
			select {
			case <-ctx.Done():
				t.Stop()
				return
			case <-t.C:
			}
		}
	}()
}

// loopRestartDelay is the pause before a panicked loop is restarted, so a
// panic that recurs on every pass does not spin.
var loopRestartDelay = 5 * time.Second

// runLoop runs loop, reporting false if it panicked.
func (q *Queue) runLoop(name string, loop func()) (ok bool) {
	defer func() {
		if r := recover(); r != nil {
			q.log.Error("jobs: loop panic; restarting", "loop", name, "panic", r, "stack", string(debug.Stack()))
		}
	}()
	loop()
	return true
}

// workerLoop claims and processes jobs for one queue until ctx is cancelled,
// napping on the wake channel (or a bounded idle timeout) when nothing is due.
func (q *Queue) workerLoop(ctx context.Context, queue string) {
	for {
		if ctx.Err() != nil {
			return
		}
		c, err := q.store.claim(ctx, queue, q.workers())
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			q.log.Warn("jobs: claim failed", "queue", queue, "err", err)
			if q.sleep(ctx, time.Second) {
				return
			}
			continue
		}
		if c == nil {
			if q.sleep(ctx, defaultIdle) {
				return
			}
			continue
		}
		q.process(ctx, c)
	}
}

// process decrypts any credential, runs the handler, zeroes the credential, and
// settles the outcome. A panic in a handler is recovered and treated as a
// transient error so one bad job can't take down a worker.
func (q *Queue) process(ctx context.Context, c *claimed) {
	h := q.registry[c.worker]
	if h == nil {
		q.log.Error("jobs: no handler registered; discarding", "worker", c.worker, "id", c.id)
		q.settleDiscard(c, "no handler for worker "+c.worker)
		return
	}

	j := Job{ID: c.id, Queue: c.queue, Worker: c.worker, Args: c.args, Attempt: c.attempt, MaxAttempts: c.maxAttempts}
	if c.cred != nil {
		pt, err := q.cfg.Keyring.Decrypt(c.cred.ciphertext, c.cred.nonce, credentialAAD(c.worker, c.args), c.cred.keyID)
		if err != nil {
			// Fail-safe (D12): a rotated-out or tampered credential is never
			// worked around via an unmetered relay — discard and let D5b surface.
			q.log.Warn("jobs: credential undecryptable; discarding", "id", c.id, "key_id", c.cred.keyID, "err", err)
			q.settleDiscard(c, "credential undecryptable")
			return
		}
		j.Credential = pt
		defer clear(pt)
	}

	err := runHandler(ctx, h, j)

	switch {
	case err == nil:
		q.settle(c, q.store.complete)
	case IsDiscard(err):
		q.settleDiscard(c, err.Error())
	case c.attempt >= c.maxAttempts:
		q.log.Warn("jobs: giving up (attempts exhausted)", "id", c.id, "worker", c.worker, "attempts", c.attempt, "err", err)
		q.settleDiscard(c, err.Error())
	default:
		delay := q.backoff(c.attempt)
		q.log.Warn("jobs: rescheduling after transient failure", "id", c.id, "worker", c.worker, "attempt", c.attempt, "next_in", delay, "err", err)
		q.settle(c, func(sctx context.Context, c *claimed) error {
			return q.store.reschedule(sctx, c, time.Now().Add(delay), err.Error())
		})
	}
}

// runHandler invokes h, converting a panic into a (retryable) error.
func runHandler(ctx context.Context, h Handler, j Job) (err error) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("jobs: handler panic", "worker", j.Worker, "id", j.ID, "panic", r, "stack", string(debug.Stack()))
			err = fmt.Errorf("jobs: handler panic: %v", r)
		}
	}()
	return h(ctx, j)
}

// backoff returns the delay before retry after failure number attempt (1-based).
func (q *Queue) backoff(attempt int) time.Duration {
	b := q.cfg.Backoff
	i := attempt - 1
	if i >= len(b) {
		i = len(b) - 1
	}
	if i < 0 {
		i = 0
	}
	return b[i]
}

// settle runs a terminal/reschedule write on a detached, time-bounded context
// so a job that finished during shutdown still records its outcome (rather than
// being left 'executing' for the reclaim sweep). The write applies only while
// the row is still this claim's: a job reclaimed (and perhaps claimed again),
// cancelled or re-queued while its handler ran is left alone.
func (q *Queue) settle(c *claimed, write func(context.Context, *claimed) error) {
	sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	switch err := write(sctx, c); {
	case errors.Is(err, errStaleClaim):
		q.log.Warn("jobs: settle skipped; job changed while executing", "id", c.id, "attempt", c.attempt)
	case err != nil:
		q.log.Warn("jobs: settle failed (row stays executing; reclaim will recover)", "id", c.id, "err", err)
	}
}

func (q *Queue) settleDiscard(c *claimed, lastErr string) {
	q.settle(c, func(ctx context.Context, c *claimed) error { return q.store.discard(ctx, c, lastErr) })
}

// sweepLoop periodically reclaims orphaned jobs, purges aged credentials, prunes
// settled rows, and wakes workers for jobs whose scheduled_at has since passed.
func (q *Queue) sweepLoop(ctx context.Context) {
	t := time.NewTicker(q.cfg.SweepInterval)
	defer t.Stop()
	q.sweep(ctx) // once at startup
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			q.sweep(ctx)
		}
	}
}

// unhandledAfter is how long a due job of a worker this node has no
// handler for waits for a node that has one: far longer than a rolling
// deploy, and than any backlog a node with the handler would leave.
const unhandledAfter = 6 * time.Hour

func (q *Queue) sweep(ctx context.Context) {
	now := time.Now()
	// Not either/or: the reclaim goes row by row, so some orphans can be
	// reclaimed on a pass that could not reclaim others.
	n, err := q.store.reclaimOrphans(ctx, now.Add(-q.cfg.ReclaimAfter))
	if err != nil {
		q.log.Warn("jobs: reclaim sweep failed", "err", err)
	}
	if n > 0 {
		q.log.Info("jobs: reclaimed orphaned jobs", "count", n)
	}
	// Order matters: reclaimOrphans runs first so a job that was executing at
	// a crash is reset with scheduled_at = now and is not purge-eligible.
	if discarded, available, err := q.store.purgeCredentials(ctx, now.Add(-q.cfg.CredentialTTL)); err != nil {
		q.log.Warn("jobs: credential purge failed", "err", err)
	} else if available > 0 {
		q.log.Warn("jobs: purged credentials from overdue available jobs; their per-user sends will be discarded (queue not keeping up)",
			"available", available, "discarded", discarded)
	} else if discarded > 0 {
		q.log.Info("jobs: purged aged credentials", "discarded", discarded)
	}
	// Jobs no node has taken for unhandledAfter: their worker is gone (a
	// rollback, a feature switched off), and they would sit due for ever,
	// the health check Degraded with them (review of review-2026-12 A6).
	if dropped, err := q.store.discardUnhandled(ctx, q.workers(), now.Add(-unhandledAfter)); err != nil {
		q.log.Warn("jobs: discarding unhandled jobs failed", "err", err)
	} else {
		for worker, n := range dropped {
			q.log.Warn("jobs: discarded jobs no node has a handler for", "worker", worker, "count", n, "due_for", unhandledAfter)
		}
	}
	if _, err := q.store.pruneTerminal(ctx, now.Add(-q.cfg.Retention)); err != nil {
		q.log.Warn("jobs: prune failed", "err", err)
	}
	q.signalWake() // future-scheduled rows may now be due; reclaim may have freed rows
}

// listenLoop holds a dedicated pgx connection LISTENing for NOTIFY jobs and
// wakes the workers on each notification, reconnecting on drop. Mirrors
// internal/push's worker.listen.
func (q *Queue) listenLoop(ctx context.Context) {
	for ctx.Err() == nil {
		if err := q.listen(ctx); err != nil && ctx.Err() == nil {
			q.log.Warn("jobs: listen connection dropped; retrying", "err", err)
			if q.sleep(ctx, 5*time.Second) {
				return
			}
		}
	}
}

func (q *Queue) listen(ctx context.Context) error {
	cfg, err := pgdial.Config(q.cfg.DSN)
	if err != nil {
		return err
	}
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	if _, err := conn.Exec(ctx, "LISTEN "+notifyChannel); err != nil {
		return err
	}
	for {
		if _, err := conn.WaitForNotification(ctx); err != nil {
			return err
		}
		q.signalWake()
	}
}

// signalWake nudges every idle worker to poll (best-effort; a full buffer means
// enough wakeups are already pending).
func (q *Queue) signalWake() {
	for i := 0; i < cap(q.wake); i++ {
		select {
		case q.wake <- struct{}{}:
		default:
			return
		}
	}
}

// sleep waits for a wake, the timeout, or cancellation; it reports whether ctx
// was cancelled (the caller should return).
func (q *Queue) sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return true
	case <-q.wake:
		return false
	case <-t.C:
		return false
	}
}
