package quota

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// Store is what the Enforcer reads from the database; storage.Quota
// implements it.
type Store interface {
	// Usage sums what principalURI stores in the collections it owns.
	Usage(ctx context.Context, principalURI string) (Usage, error)
	// Override returns the override row that applies to principalURI: its
	// own, else its email domain's. found is false when neither exists.
	Override(ctx context.Context, principalURI string) (limit Limit, found bool, err error)
	// Owner returns the principal that owns c, or "" when c does not exist.
	Owner(ctx context.Context, c Collection) (string, error)
}

const (
	// DefaultTTL is how long a principal's usage and limit are remembered
	// before they are read again.
	DefaultTTL = time.Minute
	// refreshAfter is the age from which a remembered usage is read again
	// before a write is refused on it. Another server process may have
	// deleted what this one still counts, and a user who has just made room
	// should not be told for a minute that they have not. It is not zero so
	// that an account hammering a full quota costs one sum every few
	// seconds, not one per request.
	refreshAfter = 5 * time.Second
	// maxAccounts and maxOwners bound the two maps. Past them the expired
	// accounts are dropped, and the owner map (which never goes stale: a
	// collection does not change hands) is simply started again.
	maxAccounts = 20000
	maxOwners   = 200000
)

// Enforcer decides whether a write fits its owner's limits and keeps the
// usage figures those decisions rest on.
//
// A principal's usage is summed from the database on first use and kept for
// TTL. While it is kept, every write this process makes adjusts it, at the
// moment the write is admitted and before it is stored, so a burst of
// writes neither runs the sum each time nor gets past the limit by racing
// one another: each is admitted against a figure that already includes the
// ones before it.
//
// What the figure cannot see is what other server processes write. Each
// process admits writes only up to the limit as it knows it, so with N
// processes a user spreading writes across all of them can, within one TTL,
// reach at most N times the room they had left when the figures were read;
// after that every process has read the true total and refuses. In the other
// direction a process may refuse a user for a few seconds after another
// process deleted for them (see refreshAfter). Both are acceptable for a
// ceiling that sits far above ordinary use and exists to bound abuse, and
// the alternative, a counter table every write path must keep exact, is
// not: there are too many paths, and a counter that has drifted is wrong
// until someone repairs it, while this corrects itself within a minute.
//
// A nil *Enforcer admits everything and reports the default limits, so
// code built without a database (in-memory tests) needs no special case.
type Enforcer struct {
	limits Limits
	store  Store
	ttl    time.Duration
	now    func() time.Time

	// cacheAccounts bounds the accounts remembered (SetCacheAccounts);
	// zero means maxAccounts.
	cacheAccounts int

	mu       sync.Mutex
	accounts map[string]*account
	limitsBy map[string]limitEntry
	owners   map[Collection]string
}

// account is one principal's remembered usage.
type account struct {
	// loaded is when usage was last summed; zero for an account that has
	// never been, or was told to forget.
	loaded time.Time
	usage  Usage
	// forgets counts the Forget calls: a sum that was running across one
	// must not stamp its answer current. stale says the figure is to be
	// summed again before it is relied on for an answer; until then it
	// stays in use for refusing, see Forget.
	forgets int
	stale   bool
	// limit is the limit the last prepare read for this account, kept here
	// so the decision that follows (admitPrepared, which may not query) is
	// made against the same one, whatever happens to the limit cache in
	// between. hasLimit is false until then and after a Forget.
	limit    Limit
	hasLimit bool
	// pending are the writes admitted but not yet known to be stored or
	// failed. A fresh sum may or may not include them, so they are added on
	// top of it: counting one twice until the next sum errs toward
	// refusing, which is the safe side.
	pending map[*Reservation]struct{}

	// summing serializes the sums of one account: of several requests that
	// find it missing or expired at once, one asks the database and the
	// others wait for its answer. sums counts the completed ones, which is
	// how a waiter sees that the answer arrived.
	summing sync.Mutex
	sums    int
	// querying is true while a sum is running, and settled collects the
	// writes that were stored meanwhile. The sum's snapshot may predate
	// them, and they are no longer pending, so without this the result
	// would silently drop them; like the pending ones they are added on
	// top of it.
	querying bool
	settled  []*Reservation
}

type limitEntry struct {
	limit   Limit
	expires time.Time
}

// New builds an Enforcer over store with the server-wide limits.
func New(limits Limits, store Store) *Enforcer {
	return &Enforcer{limits: limits, store: store, ttl: DefaultTTL, now: time.Now}
}

// SetCacheAccounts sets how many accounts' usage the Enforcer remembers
// ([server] quota_cache_accounts); past it idle ones are dropped and read
// again when next needed. Zero or less keeps the default, 20,000. Call it
// before the Enforcer is used.
func (e *Enforcer) SetCacheAccounts(n int) *Enforcer {
	e.cacheAccounts = n
	return e
}

func (e *Enforcer) maxAccounts() int {
	if e.cacheAccounts > 0 {
		return e.cacheAccounts
	}
	return maxAccounts
}

// SetClock replaces the clock and the TTL (zero keeps DefaultTTL). For
// tests, which move time instead of sleeping.
func (e *Enforcer) SetClock(now func() time.Time, ttl time.Duration) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.now = now
	if ttl > 0 {
		e.ttl = ttl
	}
}

// Active reports whether the Enforcer has a database behind it, and so
// usage figures to give. False for nil.
func (e *Enforcer) Active() bool { return e != nil && e.store != nil }

// Limits returns the server-wide limits; the defaults for a nil Enforcer.
func (e *Enforcer) Limits() Limits {
	if e == nil {
		return DefaultLimits()
	}
	return e.limits
}

// Limit returns the limit on principalURI's total: their own override, else
// their email domain's, else the configured default. The answer is kept for
// TTL, so an override set with calctl takes effect within a minute without
// a restart, and a write does not pay a query for it.
func (e *Enforcer) Limit(ctx context.Context, principalURI string) (Limit, error) {
	if e == nil {
		return Limit{MaxBytes: DefaultMaxUserBytes}, nil
	}
	fallback := Limit{MaxBytes: e.limits.MaxUserBytes, Source: FromDefault}
	if e.store == nil {
		return fallback, nil
	}
	e.mu.Lock()
	now := e.now()
	if entry, ok := e.limitsBy[principalURI]; ok && now.Before(entry.expires) {
		e.mu.Unlock()
		return entry.limit, nil
	}
	e.mu.Unlock()

	limit, found, err := e.store.Override(ctx, principalURI)
	if err != nil {
		return Limit{}, err // not remembered: the next lookup retries
	}
	if !found {
		limit = fallback
	}
	e.mu.Lock()
	if e.limitsBy == nil || len(e.limitsBy) >= e.maxAccounts() {
		e.limitsBy = map[string]limitEntry{}
	}
	e.limitsBy[principalURI] = limitEntry{limit: limit, expires: now.Add(e.ttl)}
	e.mu.Unlock()
	return limit, nil
}

// Usage returns what principalURI stores, from the remembered figure when
// there is a current one.
func (e *Enforcer) Usage(ctx context.Context, principalURI string) (Usage, error) {
	if e == nil || e.store == nil {
		return Usage{}, nil
	}
	acc, err := e.load(ctx, principalURI, false)
	if err != nil {
		return Usage{}, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	u := acc.usage
	u.PerCollection = make(map[Collection]int64, len(acc.usage.PerCollection))
	for c, n := range acc.usage.PerCollection {
		u.PerCollection[c] = n
	}
	return u, nil
}

// Status is Usage and Limit together, for the quota properties and the
// operator's view.
func (e *Enforcer) Status(ctx context.Context, principalURI string) (Usage, Limit, error) {
	u, err := e.Usage(ctx, principalURI)
	if err != nil {
		return Usage{}, Limit{}, err
	}
	limit, err := e.Limit(ctx, principalURI)
	return u, limit, err
}

// load returns principalURI's account, summing its usage when none is
// remembered, the remembered one has expired, or force asks for it.
func (e *Enforcer) load(ctx context.Context, principalURI string, force bool) (*account, error) {
	e.mu.Lock()
	now := e.now()
	if e.accounts == nil {
		e.accounts = map[string]*account{}
	}
	acc := e.accounts[principalURI]
	if acc == nil {
		if len(e.accounts) >= e.maxAccounts() {
			e.sweep(now)
		}
		acc = &account{pending: map[*Reservation]struct{}{}}
		acc.usage.PerCollection = map[Collection]int64{}
		e.accounts[principalURI] = acc
	}
	if acc.fresh(now, e.ttl) && !force {
		e.mu.Unlock()
		return acc, nil
	}
	seen := acc.sums
	e.mu.Unlock()

	acc.summing.Lock()
	defer acc.summing.Unlock()
	e.mu.Lock()
	if acc.sums != seen {
		// Another request summed while this one waited; its answer is as
		// current as one asked for now would be.
		e.mu.Unlock()
		return acc, nil
	}
	acc.querying = true
	forgets := acc.forgets
	e.mu.Unlock()

	u, err := e.store.Usage(ctx, principalURI)

	e.mu.Lock()
	defer e.mu.Unlock()
	settled := acc.settled
	acc.querying, acc.settled = false, nil
	if err != nil {
		return nil, err
	}
	if u.PerCollection == nil {
		u.PerCollection = map[Collection]int64{}
	}
	if e.accounts[principalURI] == nil {
		// Swept while this request waited its turn to sum.
		e.accounts[principalURI] = acc
	}
	acc.usage, acc.loaded = u, e.now()
	// Forgotten while the query ran: the figures may predate what the
	// Forget was about (a calendar deleted with everything in it). They
	// serve this request, and the next one sums again.
	acc.stale = acc.forgets != forgets
	acc.sums++
	for r := range acc.pending {
		acc.apply(r, 1)
	}
	for _, r := range settled {
		acc.apply(r, 1)
	}
	// Every collection just summed is this principal's, which saves the
	// owner lookup for the writes that follow.
	for c := range u.PerCollection {
		e.rememberOwner(c, principalURI)
	}
	return acc, nil
}

// fresh reports whether the account's usage has been summed and is still
// within ttl.
func (a *account) fresh(now time.Time, ttl time.Duration) bool {
	return !a.stale && !a.loaded.IsZero() && now.Before(a.loaded.Add(ttl))
}

// sweep makes room in a full accounts map: it drops the accounts that have
// expired and have nothing in flight and, if that frees too little, a tenth
// of the idle ones whether expired or not. Without the second step a server
// with more active users than the map holds would scan all of it, under the
// lock, on every request of a user not in it. A dropped account only costs
// its next request a sum. Called with the lock held.
func (e *Enforcer) sweep(now time.Time) {
	idle := func(acc *account) bool { return len(acc.pending) == 0 && !acc.querying }
	for principal, acc := range e.accounts {
		if idle(acc) && !acc.fresh(now, e.ttl) {
			delete(e.accounts, principal)
		}
	}
	room := e.maxAccounts() - e.maxAccounts()/10
	for principal, acc := range e.accounts {
		if len(e.accounts) <= room {
			break
		}
		if idle(acc) {
			delete(e.accounts, principal)
		}
	}
}

// rememberOwner records who owns c. Called with the lock held.
func (e *Enforcer) rememberOwner(c Collection, principalURI string) {
	if e.owners == nil {
		e.owners = map[Collection]string{}
	}
	// A full map is thinned, not emptied: a write that looked its owner up
	// a moment ago relies on finding it again inside its transaction.
	if len(e.owners) >= maxOwners {
		drop := maxOwners / 10
		for k := range e.owners {
			if drop == 0 {
				break
			}
			delete(e.owners, k)
			drop--
		}
	}
	e.owners[c] = principalURI
}

// owner returns the principal whose usage c counts toward, "" when the
// collection does not exist.
func (e *Enforcer) owner(ctx context.Context, c Collection) (string, error) {
	e.mu.Lock()
	owner, known := e.owners[c]
	e.mu.Unlock()
	if known {
		return owner, nil
	}
	owner, err := e.store.Owner(ctx, c)
	if err != nil || owner == "" {
		return "", err
	}
	e.mu.Lock()
	e.rememberOwner(c, owner)
	e.mu.Unlock()
	return owner, nil
}

// Owner returns the principal that owns c, "" when it does not exist or no
// database is behind the Enforcer.
func (e *Enforcer) Owner(ctx context.Context, c Collection) (string, error) {
	if e == nil || e.store == nil {
		return "", nil
	}
	return e.owner(ctx, c)
}

// Reservation is a write that has been admitted and counted. Its caller
// reports with Done whether the write was then stored.
type Reservation struct {
	e         *Enforcer
	principal string
	coll      Collection
	bytes     int64
	objects   int64
	calendars int
	books     int
}

// Done settles the reservation: a stored write stays counted, a failed one
// is taken out again. Safe on a nil Reservation, which is what an Enforcer
// without a database hands out.
func (r *Reservation) Done(stored bool) {
	if r == nil {
		return
	}
	e := r.e
	e.mu.Lock()
	defer e.mu.Unlock()
	acc := e.accounts[r.principal]
	if acc == nil {
		return
	}
	if _, pending := acc.pending[r]; !pending {
		return
	}
	delete(acc.pending, r)
	switch {
	case !stored:
		acc.apply(r, -1)
	case acc.querying:
		acc.settled = append(acc.settled, r)
	}
}

// apply adds (sign 1) or removes (sign -1) a reservation's figures.
func (a *account) apply(r *Reservation, sign int64) {
	a.usage.Bytes += sign * r.bytes
	a.usage.Objects += sign * r.objects
	if r.objects != 0 {
		a.usage.PerCollection[r.coll] += sign * r.objects
	}
	a.usage.Calendars += int(sign) * r.calendars
	a.usage.AddressBooks += int(sign) * r.books
}

// admit counts r against principalURI's usage if check allows it. check
// sees the usage as it stands and the limit on the total, and returns the
// refusal or nil.
//
// An exempt write (see Exempt) is not checked. It is counted when a usage
// figure is being kept, and otherwise left for the next sum to find: it
// must not cost the delivery a query.
func (e *Enforcer) admit(ctx context.Context, principalURI string, r *Reservation, check func(Usage, Limit) error) (*Reservation, error) {
	exempt := IsExempt(ctx)
	if !exempt {
		if err := e.prepare(ctx, principalURI, check); err != nil {
			return nil, err
		}
	}
	return e.admitPrepared(principalURI, r, check, exempt)
}

// prepare reads what a decision about principalURI needs, the limit and the
// usage, unless both are remembered. When check would refuse on a figure
// old enough that another process may have made room since, the usage is
// summed again, so the refusal that follows rests on a current figure.
func (e *Enforcer) prepare(ctx context.Context, principalURI string, check func(Usage, Limit) error) error {
	limit, err := e.Limit(ctx, principalURI)
	if err != nil {
		return err
	}
	acc, err := e.load(ctx, principalURI, false)
	if err != nil {
		return err
	}
	e.mu.Lock()
	acc.limit, acc.hasLimit = limit, true
	stale := check(acc.usage, limit) != nil && !e.now().Before(acc.loaded.Add(refreshAfter))
	e.mu.Unlock()
	if stale {
		_, err = e.load(ctx, principalURI, true)
	}
	return err
}

// admitPrepared decides on what is remembered and never reads the
// database, so it can be called with a transaction open. A principal
// nothing is remembered about (prepare was not called, or the figure was
// dropped in between) is admitted uncounted: there is nothing to hold the
// write to, and the next sum will include it.
func (e *Enforcer) admitPrepared(principalURI string, r *Reservation, check func(Usage, Limit) error, exempt bool) (*Reservation, error) {
	r.e, r.principal = e, principalURI
	e.mu.Lock()
	defer e.mu.Unlock()
	acc := e.accounts[principalURI]
	if acc == nil || acc.loaded.IsZero() {
		return nil, nil
	}
	if exempt {
		if !acc.fresh(e.now(), e.ttl) {
			return nil, nil
		}
	} else {
		// The limit prepare read, not the limit cache: that one is
		// emptied when it fills up, and falling back to the default here
		// would hold a user with an override to the wrong limit.
		limit := Limit{MaxBytes: e.limits.MaxUserBytes, Source: FromDefault}
		if acc.hasLimit {
			limit = acc.limit
		} else if entry, ok := e.limitsBy[principalURI]; ok {
			limit = entry.limit
		}
		if refusal := check(acc.usage, limit); refusal != nil {
			return nil, refusal
		}
	}
	acc.apply(r, 1)
	acc.pending[r] = struct{}{}
	return r, nil
}

// totalRefusal is the refusal for a write that would take a user's total to
// used+delta, past limit; nil when it fits or no total applies.
func totalRefusal(used, delta int64, limit Limit) error {
	if limit.Unlimited() || used+delta <= limit.MaxBytes {
		return nil
	}
	return &Error{Message: fmt.Sprintf(
		"The storage quota of this account is exceeded: it holds %d bytes of the %d bytes (%s) allowed for calendars and contacts together, and this would add %d bytes. Delete events or contacts to free space.",
		used, limit.MaxBytes, FormatBytes(limit.MaxBytes), delta)}
}

// AddObject admits a new object of size bytes in c. It is refused when c
// already holds as many objects as a collection may, or when it would take
// the owner's total past their limit. moved, when it names the owner and
// covers the size, is the object a MOVE is taking out of another of their
// collections in the same request: the total does not grow, so only the
// object count is checked.
func (e *Enforcer) AddObject(ctx context.Context, c Collection, size int64, moved Transfer) (*Reservation, error) {
	return e.addObject(ctx, c, size, moved, 0)
}

// addObject is AddObject for an object that takes the place of one of
// overwritten bytes in c (zero: of none), which is removed first.
func (e *Enforcer) addObject(ctx context.Context, c Collection, size int64, moved Transfer, overwritten int64) (*Reservation, error) {
	if e == nil || e.store == nil {
		return nil, nil
	}
	owner, err := e.owner(ctx, c)
	if err != nil || owner == "" {
		return nil, err
	}
	netZero := moved.Owner == owner && size <= moved.Bytes
	return e.admit(ctx, owner, &Reservation{coll: c, bytes: size, objects: 1}, func(u Usage, limit Limit) error {
		held := u.PerCollection[c]
		if overwritten > 0 {
			held--
		}
		if max := int64(e.limits.MaxCollectionObjects); max > 0 && held >= max {
			return &Error{Message: fmt.Sprintf(
				"This %s holds %d objects, and a %s may hold at most %d. Delete some of them, or use another %s.",
				c.noun(), held, c.noun(), max, c.noun())}
		}
		if netZero {
			return nil
		}
		// Held to the total as it will stand once what it overwrites is
		// gone, exactly as the write that follows the removal is. There is
		// no shortcut for a copy no larger than what it replaces: for an
		// account over its limit that write would still be refused, after
		// the destination had been removed for it.
		return totalRefusal(u.Bytes-overwritten, size, limit)
	})
}

// CheckAddObject answers what AddObject would, without counting anything.
// A COPY or MOVE asks before it removes what it overwrites, so that a copy
// the quota will refuse does not first cost the user the destination.
// overwritten is the size of the object at the destination that the copy
// replaces, zero when there is none: it is gone by the time the copy is
// stored, so the copy is held to the total without it, and one no larger
// than what it replaces always fits.
func (e *Enforcer) CheckAddObject(ctx context.Context, c Collection, size int64, moved Transfer, overwritten int64) error {
	if IsExempt(ctx) {
		return nil
	}
	r, err := e.addObject(ctx, c, size, moved, overwritten)
	r.Done(false)
	return err
}

// resizeCheck is the check of an update that changes an object's size by
// delta. Only growth can be refused: an account over its limit may still
// rewrite what it has, as long as the total does not get larger.
func resizeCheck(delta int64) func(Usage, Limit) error {
	return func(u Usage, limit Limit) error {
		if delta <= 0 {
			return nil
		}
		return totalRefusal(u.Bytes, delta, limit)
	}
}

// PrepareResize readies the decision about an update of an object of c to
// newSize bytes: it does the reading ResizeObject must not do. The size
// being replaced is only known once the update has run, inside its
// transaction, and a query from in there would need a second connection
// while holding the first, which under load is how a pool deadlocks. So the
// reading happens here, before the transaction, against the most the
// update could add.
func (e *Enforcer) PrepareResize(ctx context.Context, c Collection, newSize int64) error {
	if e == nil || e.store == nil || IsExempt(ctx) {
		return nil
	}
	owner, err := e.owner(ctx, c)
	if err != nil || owner == "" {
		return err
	}
	return e.prepare(ctx, owner, resizeCheck(newSize))
}

// ResizeObject admits an update of an object of c from oldSize to newSize
// bytes. It reads nothing from the database (see PrepareResize), so it may
// be called with the update's transaction open.
func (e *Enforcer) ResizeObject(ctx context.Context, c Collection, oldSize, newSize int64) (*Reservation, error) {
	if e == nil || e.store == nil {
		return nil, nil
	}
	e.mu.Lock()
	owner, known := e.owners[c]
	e.mu.Unlock()
	if !known {
		return nil, nil
	}
	delta := newSize - oldSize
	return e.admitPrepared(owner, &Reservation{coll: c, bytes: delta}, resizeCheck(delta), IsExempt(ctx))
}

// RemoveObject takes a deleted object of size bytes out of the remembered
// usage, so the room it frees is there for the user's next write and not a
// minute later. It never reads the database: an owner nobody has asked
// about has no figure to correct.
func (e *Enforcer) RemoveObject(c Collection, size int64) {
	if e == nil || e.store == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	acc := e.accounts[e.owners[c]]
	if acc == nil || acc.loaded.IsZero() {
		return
	}
	acc.apply(&Reservation{coll: c, bytes: size, objects: 1}, -1)
}

// AddCollection admits a new calendar or address book for principalURI,
// refused when they already own as many as a user may.
func (e *Enforcer) AddCollection(ctx context.Context, kind Kind, principalURI string) (*Reservation, error) {
	if e == nil || e.store == nil {
		return nil, nil
	}
	r := &Reservation{calendars: 1}
	if kind == Contacts {
		r = &Reservation{books: 1}
	}
	return e.admit(ctx, principalURI, r, func(u Usage, _ Limit) error {
		have, max, noun := u.Calendars, e.limits.MaxCalendars, "calendars"
		if kind == Contacts {
			have, max, noun = u.AddressBooks, e.limits.MaxAddressBooks, "address books"
		}
		if max > 0 && have >= max {
			return &Error{Message: fmt.Sprintf(
				"This account has %d %s, and an account may have at most %d. Delete one before creating another.",
				have, noun, max)}
		}
		return nil
	})
}

// CollectionCreated records that c, just created, is principalURI's. The
// owner of a collection is otherwise learned from a sum or a lookup, and
// neither has seen this one yet; without it, deleting the collection again
// would not find whose count to correct.
func (e *Enforcer) CollectionCreated(c Collection, principalURI string) {
	if e == nil || e.store == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.rememberOwner(c, principalURI)
}

// Forget drops what is remembered about principalURI, usage and limit, so
// the next question about them is answered from the database. Called after
// a change too large to follow figure by figure (a collection deleted with
// everything in it) and after an override is set in this process.
func (e *Enforcer) Forget(principalURI string) {
	if e == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.limitsBy, principalURI)
	if acc := e.accounts[principalURI]; acc != nil {
		// Not removed: writes in flight settle against it, and a sum in
		// flight is about to fill it. Marked stale instead, so the next
		// read sums again; the count tells a sum that is running now not to
		// call its answer current.
		//
		// The figure itself is kept. What is forgotten is a removal, so
		// the remembered usage is at worst too high, and a write decided on
		// it before the next sum can only be refused wrongly, never let
		// through wrongly. Dropping it instead left a window in which a
		// write found nothing to be held to and was admitted unchecked, and
		// a user could open that window at will by deleting a collection.
		acc.stale = true
		acc.forgets++
	}
}

// ForgetOwnerOf is Forget for whoever owns c, when the caller knows only
// the collection. Like RemoveObject it never reads the database.
func (e *Enforcer) ForgetOwnerOf(c Collection) {
	if e == nil {
		return
	}
	e.mu.Lock()
	owner, known := e.owners[c]
	delete(e.owners, c)
	e.mu.Unlock()
	if known {
		e.Forget(owner)
	}
}
