package quota_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/migadu/calendsd/internal/quota"
)

// fakeStore is a database of one or two principals: what each stores per
// collection, and the override rows. It counts the reads, so a test can say
// when the Enforcer went to the database and when it did not.
type fakeStore struct {
	mu        sync.Mutex
	objects   map[quota.Collection][]int64 // sizes of each collection's objects
	owners    map[quota.Collection]string
	overrides map[string]quota.Limit
	usageErr  error

	usageReads, overrideReads, ownerReads int
}

func newStore() *fakeStore {
	return &fakeStore{
		objects:   map[quota.Collection][]int64{},
		owners:    map[quota.Collection]string{},
		overrides: map[string]quota.Limit{},
	}
}

func (s *fakeStore) collection(owner string, c quota.Collection, sizes ...int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.owners[c] = owner
	s.objects[c] = append(s.objects[c], sizes...)
}

func (s *fakeStore) Usage(_ context.Context, principal string) (quota.Usage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.usageReads++
	if s.usageErr != nil {
		return quota.Usage{}, s.usageErr
	}
	u := quota.Usage{PerCollection: map[quota.Collection]int64{}}
	for c, owner := range s.owners {
		if owner != principal {
			continue
		}
		if c.Kind == quota.Contacts {
			u.AddressBooks++
		} else {
			u.Calendars++
		}
		u.PerCollection[c] = int64(len(s.objects[c]))
		u.Objects += int64(len(s.objects[c]))
		for _, size := range s.objects[c] {
			u.Bytes += size
		}
	}
	return u, nil
}

func (s *fakeStore) Override(_ context.Context, principal string) (quota.Limit, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.overrideReads++
	l, found := s.overrides[principal]
	return l, found, nil
}

func (s *fakeStore) Owner(_ context.Context, c quota.Collection) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ownerReads++
	return s.owners[c], nil
}

func (s *fakeStore) reads() (usage, override int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.usageReads, s.overrideReads
}

// clock is the injected time source: tests move it instead of sleeping.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

const alice, bob = "principals/alice", "principals/bob"

var (
	cal   = quota.Collection{Kind: quota.Calendars, ID: "1"}
	cal2  = quota.Collection{Kind: quota.Calendars, ID: "2"}
	book  = quota.Collection{Kind: quota.Contacts, ID: "1"}
	bobs  = quota.Collection{Kind: quota.Calendars, ID: "9"}
	noMov = quota.Transfer{}
)

// enforcer is an Enforcer with a 1000-byte total over store and a clock the
// test holds.
func enforcer(store *fakeStore, limits quota.Limits) (*quota.Enforcer, *clock) {
	c := &clock{now: time.Unix(1_800_000_000, 0)}
	e := quota.New(limits, store)
	e.SetClock(c.Now, 0)
	return e, c
}

func wantRefused(t *testing.T, what string, err error, mentions string) {
	t.Helper()
	var qe *quota.Error
	if !errors.As(err, &qe) {
		t.Fatalf("%s: err = %v, want a quota refusal", what, err)
	}
	if !strings.Contains(qe.Message, mentions) {
		t.Errorf("%s: message %q does not mention %q", what, qe.Message, mentions)
	}
}

// The total: a create is refused when it would take the user past the
// limit, an account at or over it can still update without growing and
// delete, and a refusal names the limit and how to make room.
func TestTotalAndGrandfathering(t *testing.T) {
	ctx := context.Background()
	store := newStore()
	store.collection(alice, cal, 400, 300)
	e, _ := enforcer(store, quota.Limits{MaxUserBytes: 1000})

	// Under the limit: fits exactly, then nothing more.
	r, err := e.AddObject(ctx, cal, 300, noMov)
	if err != nil {
		t.Fatalf("create to exactly the limit: %v", err)
	}
	r.Done(true)
	if _, err := e.AddObject(ctx, cal, 1, noMov); err == nil {
		t.Fatal("create at the limit was admitted")
	} else {
		wantRefused(t, "create at the limit", err, "Delete events or contacts to free space")
	}
	// A create that takes a user from under to over is refused too.
	store2 := newStore()
	store2.collection(alice, cal, 900)
	e2, _ := enforcer(store2, quota.Limits{MaxUserBytes: 1000})
	if _, err := e2.AddObject(ctx, cal, 101, noMov); err == nil {
		t.Fatal("a create from under to over the limit was admitted")
	}

	// Grandfathered: the account already holds more than the limit allows.
	over := newStore()
	over.collection(alice, cal, 800, 700)
	eo, _ := enforcer(over, quota.Limits{MaxUserBytes: 1000})
	update := func(oldSize, newSize int64) error {
		if err := eo.PrepareResize(ctx, cal, newSize); err != nil {
			return err
		}
		r, err := eo.ResizeObject(ctx, cal, oldSize, newSize)
		r.Done(err == nil)
		return err
	}
	if err := update(800, 800); err != nil {
		t.Errorf("same-size update while over the limit: %v", err)
	}
	if err := update(800, 500); err != nil {
		t.Errorf("shrinking update while over the limit: %v", err)
	}
	if err := update(500, 501); err == nil {
		t.Error("growing update while over the limit was admitted")
	}
	if _, err := eo.AddObject(ctx, cal, 1, noMov); err == nil {
		t.Error("create while over the limit was admitted")
	}
	// Deleting makes room at once, with no read of the database.
	usageBefore, _ := over.reads()
	eo.RemoveObject(cal, 700)
	u, _ := eo.Usage(ctx, alice)
	if u.Bytes != 500 || u.Objects != 1 {
		t.Errorf("usage after a delete = %+v, want 500 bytes in 1 object", u)
	}
	if r, err := eo.AddObject(ctx, cal, 400, noMov); err != nil {
		t.Errorf("create after deleting below the limit: %v", err)
	} else {
		r.Done(true)
	}
	if usageAfter, _ := over.reads(); usageAfter != usageBefore {
		t.Errorf("the delete and the create after it read usage %d times, want 0", usageAfter-usageBefore)
	}

	// Zero is "no limit".
	free := newStore()
	free.collection(alice, cal, 1<<40)
	ef, _ := enforcer(free, quota.Limits{})
	if _, err := ef.AddObject(ctx, cal, 1<<40, noMov); err != nil {
		t.Errorf("create with no total configured: %v", err)
	}
}

// A burst of writes runs the sum once, and cannot get past the limit by
// racing: each is admitted against a figure that includes the ones before.
func TestBurstIsCountedWithoutSumming(t *testing.T) {
	ctx := context.Background()
	store := newStore()
	store.collection(alice, cal)
	e, _ := enforcer(store, quota.Limits{MaxUserBytes: 1000})

	var wg sync.WaitGroup
	var mu sync.Mutex
	admitted := 0
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := e.AddObject(ctx, cal, 100, noMov)
			if err == nil {
				mu.Lock()
				admitted++
				mu.Unlock()
				r.Done(true)
			}
		}()
	}
	wg.Wait()
	if admitted != 10 {
		t.Errorf("%d writes of 100 bytes admitted under a 1000-byte limit, want exactly 10", admitted)
	}
	if u, _ := e.Usage(ctx, alice); u.Bytes != 1000 || u.Objects != 10 || u.PerCollection[cal] != 10 {
		t.Errorf("usage after the burst = %+v", u)
	}

	// One more sequential burst reads nothing.
	before, _ := store.reads()
	for i := 0; i < 20; i++ {
		_, _ = e.AddObject(ctx, cal, 100, noMov)
	}
	if after, _ := store.reads(); after != before {
		t.Errorf("20 refused writes within a few seconds summed %d times, want 0", after-before)
	}
}

// A write that was admitted and then failed to store gives its room back.
func TestFailedWriteIsNotCounted(t *testing.T) {
	ctx := context.Background()
	store := newStore()
	store.collection(alice, cal, 500)
	e, _ := enforcer(store, quota.Limits{MaxUserBytes: 1000})

	r, err := e.AddObject(ctx, cal, 500, noMov)
	if err != nil {
		t.Fatal(err)
	}
	// While it is in flight the room is taken.
	if _, err := e.AddObject(ctx, cal, 1, noMov); err == nil {
		t.Error("a second write was admitted into room a first one had reserved")
	}
	r.Done(false)
	r.Done(false) // settling twice changes nothing
	if u, _ := e.Usage(ctx, alice); u.Bytes != 500 || u.Objects != 1 {
		t.Errorf("usage after a failed write = %+v, want the 500 bytes there were", u)
	}
	if r, err := e.AddObject(ctx, cal, 500, noMov); err != nil {
		t.Errorf("create after the failed one: %v", err)
	} else {
		r.Done(true)
	}
}

// Usage is remembered for the TTL and summed again after it; a refusal on
// a figure a few seconds old sums again first, since another process may
// have made room.
func TestUsageCacheAndRefresh(t *testing.T) {
	ctx := context.Background()
	store := newStore()
	store.collection(alice, cal, 1000)
	e, clk := enforcer(store, quota.Limits{MaxUserBytes: 1000})

	if _, err := e.AddObject(ctx, cal, 10, noMov); err == nil {
		t.Fatal("create at the limit was admitted")
	}
	reads, _ := store.reads()
	if reads != 1 {
		t.Fatalf("first decision summed %d times, want 1", reads)
	}

	// Another process deletes everything. Within a few seconds this one
	// still refuses from memory.
	store.mu.Lock()
	store.objects[cal] = nil
	store.mu.Unlock()
	clk.Advance(2 * time.Second)
	if _, err := e.AddObject(ctx, cal, 10, noMov); err == nil {
		t.Error("the remembered figure was dropped after 2 seconds")
	}
	if reads, _ := store.reads(); reads != 1 {
		t.Errorf("a refusal 2 seconds after the sum summed again (%d reads)", reads)
	}
	// Past that, a refusal is checked against the database first.
	clk.Advance(4 * time.Second)
	r, err := e.AddObject(ctx, cal, 10, noMov)
	if err != nil {
		t.Fatalf("create after another process made room: %v", err)
	}
	r.Done(true)
	if reads, _ := store.reads(); reads != 2 {
		t.Errorf("reads = %d, want 2", reads)
	}

	// Admitted writes do not sum again until the TTL has passed.
	clk.Advance(50 * time.Second)
	if r, err := e.AddObject(ctx, cal, 10, noMov); err != nil {
		t.Fatal(err)
	} else {
		r.Done(true)
	}
	if reads, _ := store.reads(); reads != 2 {
		t.Errorf("an admitted write inside the TTL summed again (%d reads)", reads)
	}
	clk.Advance(11 * time.Second)
	if _, err := e.Usage(ctx, alice); err != nil {
		t.Fatal(err)
	}
	if reads, _ := store.reads(); reads != 3 {
		t.Errorf("reads after the TTL = %d, want 3", reads)
	}

	// A failing sum fails the write; it is not taken for "nothing stored".
	store.mu.Lock()
	store.usageErr = errors.New("connection refused")
	store.mu.Unlock()
	clk.Advance(2 * time.Minute)
	if _, err := e.AddObject(ctx, cal, 10, noMov); err == nil || quota.IsExceeded(err) {
		t.Errorf("create with the sum failing = %v, want the storage error", err)
	}
}

// The limit on a user's total is their override when they have one, read
// through a cache: a changed override takes effect once the TTL has passed,
// without a restart, and writes in between cost no query.
func TestLimitOverrideIsCachedForTTL(t *testing.T) {
	ctx := context.Background()
	store := newStore()
	store.collection(alice, cal, 900)
	e, clk := enforcer(store, quota.Limits{MaxUserBytes: 1000})

	if l, _ := e.Limit(ctx, alice); l.MaxBytes != 1000 || l.Source != quota.FromDefault {
		t.Fatalf("limit = %+v, want the configured default", l)
	}
	if _, err := e.AddObject(ctx, cal, 200, noMov); err == nil {
		t.Fatal("create past the default limit was admitted")
	}

	// The operator raises alice's limit.
	store.mu.Lock()
	store.overrides[alice] = quota.Limit{MaxBytes: 5000, Source: quota.FromUser}
	store.mu.Unlock()
	clk.Advance(59 * time.Second)
	if l, _ := e.Limit(ctx, alice); l.MaxBytes != 1000 {
		t.Errorf("limit 59 s after the change = %+v, want the remembered 1000", l)
	}
	if _, overrides := store.reads(); overrides != 1 {
		t.Errorf("override read %d times inside the TTL, want 1", overrides)
	}
	clk.Advance(2 * time.Second)
	if l, _ := e.Limit(ctx, alice); l.MaxBytes != 5000 || l.Source != quota.FromUser {
		t.Errorf("limit after the TTL = %+v, want the user override of 5000", l)
	}
	if r, err := e.AddObject(ctx, cal, 200, noMov); err != nil {
		t.Errorf("create under the raised limit: %v", err)
	} else {
		r.Done(true)
	}

	// An override of 0 is unlimited, and an unset one falls back.
	store.mu.Lock()
	store.overrides[alice] = quota.Limit{MaxBytes: 0, Source: quota.FromDomain}
	store.mu.Unlock()
	clk.Advance(61 * time.Second)
	if l, _ := e.Limit(ctx, alice); !l.Unlimited() || l.Source != quota.FromDomain {
		t.Errorf("limit = %+v, want unlimited from the domain", l)
	}
	if r, err := e.AddObject(ctx, cal, 1<<30, noMov); err != nil {
		t.Errorf("create for an unlimited user: %v", err)
	} else {
		r.Done(false)
	}
	store.mu.Lock()
	delete(store.overrides, alice)
	store.mu.Unlock()
	e.Forget(alice) // what setting an override in this process does
	if l, _ := e.Limit(ctx, alice); l.MaxBytes != 1000 || l.Source != quota.FromDefault {
		t.Errorf("limit after Forget = %+v, want the default again", l)
	}
}

// The per-collection and per-user counts: a full collection takes no more
// objects, a user with the most collections allowed creates no more, and
// both leave everything else possible.
func TestCountLimits(t *testing.T) {
	ctx := context.Background()
	store := newStore()
	store.collection(alice, cal, 1, 1, 1) // grandfathered: three objects, limit two
	store.collection(alice, cal2, 1)
	store.collection(alice, book)
	e, _ := enforcer(store, quota.Limits{MaxCollectionObjects: 2, MaxCalendars: 2, MaxAddressBooks: 2})

	if _, err := e.AddObject(ctx, cal, 1, noMov); err == nil {
		t.Error("an object was added to a calendar over its object limit")
	} else {
		wantRefused(t, "full calendar", err, "calendar holds 3 objects")
	}
	// Updating in the full calendar is fine, and so is removing.
	if err := e.PrepareResize(ctx, cal, 500); err != nil {
		t.Fatal(err)
	}
	if r, err := e.ResizeObject(ctx, cal, 1, 500); err != nil {
		t.Errorf("update in a full calendar: %v", err)
	} else {
		r.Done(true)
	}
	e.RemoveObject(cal, 1)
	e.RemoveObject(cal, 1)
	if r, err := e.AddObject(ctx, cal, 1, noMov); err != nil {
		t.Errorf("create after deleting below the object limit: %v", err)
	} else {
		r.Done(true)
	}
	// The other calendar has room for one.
	if r, err := e.AddObject(ctx, cal2, 1, noMov); err != nil {
		t.Errorf("create in a calendar under the limit: %v", err)
	} else {
		r.Done(true)
	}
	if _, err := e.AddObject(ctx, cal2, 1, noMov); err == nil {
		t.Error("a third object was added to a calendar limited to two")
	}

	if _, err := e.AddCollection(ctx, quota.Calendars, alice); err == nil {
		t.Error("a third calendar was admitted with a limit of two")
	} else {
		wantRefused(t, "calendar count", err, "2 calendars")
	}
	r, err := e.AddCollection(ctx, quota.Contacts, alice)
	if err != nil {
		t.Fatalf("second address book: %v", err)
	}
	r.Done(true)
	if _, err := e.AddCollection(ctx, quota.Contacts, alice); err == nil {
		t.Error("a third address book was admitted with a limit of two")
	} else {
		wantRefused(t, "address book count", err, "2 address books")
	}
}

// A server-made write is never refused, and counts toward what the user's
// own writes are then held to.
func TestExemptWritesAreCountedNotRefused(t *testing.T) {
	ctx := context.Background()
	exempt := quota.Exempt(ctx)
	store := newStore()
	store.collection(alice, cal, 1000)
	e, _ := enforcer(store, quota.Limits{MaxUserBytes: 1000, MaxCollectionObjects: 1})

	// Nothing remembered yet: admitted without a read.
	r, err := e.AddObject(exempt, cal, 300, noMov)
	if err != nil {
		t.Fatalf("exempt create for a full user: %v", err)
	}
	r.Done(true)
	if reads, _ := store.reads(); reads != 0 {
		t.Errorf("an exempt write summed usage %d times, want 0", reads)
	}
	if err := e.CheckAddObject(exempt, cal, 300, noMov, 0); err != nil {
		t.Errorf("exempt check: %v", err)
	}

	// With a figure remembered, the delivery is added to it.
	if u, _ := e.Usage(ctx, alice); u.Bytes != 1000 {
		t.Fatalf("usage = %+v", u)
	}
	r, err = e.AddObject(exempt, cal, 300, noMov)
	if err != nil {
		t.Fatalf("exempt create for a full user: %v", err)
	}
	r.Done(true)
	if r, err := e.ResizeObject(exempt, cal, 300, 350); err != nil {
		t.Errorf("exempt growth for a full user: %v", err)
	} else {
		r.Done(true)
	}
	if u, _ := e.Usage(ctx, alice); u.Bytes != 1350 || u.Objects != 2 {
		t.Errorf("usage after the delivery = %+v, want 1350 bytes in 2 objects", u)
	}
	if _, err := e.AddObject(ctx, cal, 1, noMov); err == nil {
		t.Error("the user's own write was admitted after a delivery filled the account")
	}
}

// A MOVE between two collections of one owner does not make their total
// larger, so the total is not held against it; the object count of the
// destination still is, and a move to someone else's collection is an
// ordinary create for them.
func TestTransferWithinOneOwner(t *testing.T) {
	ctx := context.Background()
	store := newStore()
	store.collection(alice, cal, 600, 600) // over the limit
	store.collection(alice, cal2)
	store.collection(bob, bobs, 950)
	e, _ := enforcer(store, quota.Limits{MaxUserBytes: 1000, MaxCollectionObjects: 2})

	moved := quota.Transfer{Owner: alice, Bytes: 600}
	if err := e.CheckAddObject(ctx, cal2, 600, moved, 0); err != nil {
		t.Errorf("check of a move within one owner while over the limit: %v", err)
	}
	if _, err := e.AddObject(ctx, cal2, 600, noMov); err == nil {
		t.Error("a create of the same size was admitted without the transfer")
	}
	r, err := e.AddObject(ctx, cal2, 600, moved)
	if err != nil {
		t.Fatalf("move within one owner while over the limit: %v", err)
	}
	r.Done(true)
	e.RemoveObject(cal, 600) // the source goes
	if u, _ := e.Usage(ctx, alice); u.Bytes != 1200 || u.PerCollection[cal] != 1 || u.PerCollection[cal2] != 1 {
		t.Errorf("usage after the move = %+v, want the 1200 bytes there were", u)
	}

	// A transfer covers no more than the object it carries.
	if _, err := e.AddObject(ctx, cal2, 601, moved); err == nil {
		t.Error("a move was admitted for more bytes than its source holds")
	}
	// Into a full collection: refused on the count.
	if r, err := e.AddObject(ctx, cal2, 1, quota.Transfer{Owner: alice, Bytes: 1}); err != nil {
		t.Fatal(err)
	} else {
		r.Done(true)
	}
	if _, err := e.AddObject(ctx, cal2, 1, quota.Transfer{Owner: alice, Bytes: 1}); err == nil {
		t.Error("a move into a full calendar was admitted")
	}
	// Into bob's calendar: bob's total decides.
	if _, err := e.AddObject(ctx, bobs, 600, moved); err == nil {
		t.Error("a move into another owner's calendar ignored that owner's quota")
	}
}

// A COPY or MOVE that overwrites asks before the overwritten object is
// removed, and is held to the total without it: replacing an object with
// one no larger always fits, a larger one only if the difference does.
func TestCheckCreditsWhatIsOverwritten(t *testing.T) {
	ctx := context.Background()
	store := newStore()
	store.collection(alice, cal, 600, 400) // at the limit, and at the object limit
	e, _ := enforcer(store, quota.Limits{MaxUserBytes: 1000, MaxCollectionObjects: 2})

	if err := e.CheckAddObject(ctx, cal, 400, noMov, 0); err == nil {
		t.Error("a copy that overwrites nothing was admitted at the limit")
	}
	if err := e.CheckAddObject(ctx, cal, 400, noMov, 400); err != nil {
		t.Errorf("a copy over an object of its own size: %v", err)
	}
	if err := e.CheckAddObject(ctx, cal, 300, noMov, 400); err != nil {
		t.Errorf("a copy over a larger object: %v", err)
	}
	if err := e.CheckAddObject(ctx, cal, 401, noMov, 400); err == nil {
		t.Error("a copy over a smaller object was admitted at the limit")
	}
	// A check counts nothing.
	if u, _ := e.Usage(ctx, alice); u.Bytes != 1000 || u.Objects != 2 {
		t.Errorf("usage after the checks = %+v, want it untouched", u)
	}
}

// A nil Enforcer, and one without a database, admit everything; the nil
// one reports the default limits.
func TestNilEnforcer(t *testing.T) {
	ctx := context.Background()
	var e *quota.Enforcer
	if e.Active() || e.Limits() != quota.DefaultLimits() {
		t.Errorf("nil Enforcer: active=%t limits=%+v", e.Active(), e.Limits())
	}
	r, err := e.AddObject(ctx, cal, 1<<40, noMov)
	if err != nil || r != nil {
		t.Errorf("nil AddObject = %v, %v", r, err)
	}
	r.Done(true)
	if err := e.PrepareResize(ctx, cal, 1); err != nil {
		t.Error(err)
	}
	if _, err := e.ResizeObject(ctx, cal, 1, 2); err != nil {
		t.Error(err)
	}
	if _, err := e.AddCollection(ctx, quota.Calendars, alice); err != nil {
		t.Error(err)
	}
	if err := e.CheckAddObject(ctx, cal, 1, noMov, 0); err != nil {
		t.Error(err)
	}
	e.RemoveObject(cal, 1)
	e.Forget(alice)
	e.ForgetOwnerOf(cal)

	bare := quota.New(quota.Limits{MaxUserBytes: 1}, nil)
	if bare.Active() {
		t.Error("an Enforcer without a store reports itself active")
	}
	if _, err := bare.AddObject(ctx, cal, 100, noMov); err != nil {
		t.Errorf("Enforcer without a store: %v", err)
	}
}

// An object of a collection that no longer exists is not the quota's to
// refuse; the write itself will fail.
func TestUnknownCollection(t *testing.T) {
	store := newStore()
	e, _ := enforcer(store, quota.Limits{MaxUserBytes: 1})
	if r, err := e.AddObject(context.Background(), cal, 100, noMov); err != nil || r != nil {
		t.Errorf("AddObject in an unknown collection = %v, %v", r, err)
	}
}

func TestObjectTooLarge(t *testing.T) {
	for _, c := range []struct {
		size, stored, max int64
		want              bool
	}{
		{100, 0, 100, false},   // at the limit
		{101, 0, 100, true},    // new and over
		{500, 500, 100, false}, // grandfathered, same size
		{400, 500, 100, false}, // grandfathered, smaller
		{501, 500, 100, true},  // grandfathered, grown
		{101, 50, 100, true},   // was under, would be over
		{1 << 40, 0, 0, false}, // no limit
	} {
		if got := quota.ObjectTooLarge(c.size, c.stored, c.max); got != c.want {
			t.Errorf("ObjectTooLarge(%d, %d, %d) = %t, want %t", c.size, c.stored, c.max, got, c.want)
		}
	}
}

func TestLimitsValidate(t *testing.T) {
	if err := quota.DefaultLimits().Validate(); err != nil {
		t.Errorf("default limits: %v", err)
	}
	if err := (quota.Limits{}).Validate(); err != nil {
		t.Errorf("all-zero limits (no limits): %v", err)
	}
	d := quota.DefaultLimits()
	if d.MaxUserBytes != 100<<20 || d.MaxEventBytes != 1<<20 || d.MaxContactBytes != 1<<20 ||
		d.MaxCalendars != 100 || d.MaxAddressBooks != 20 || d.MaxCollectionObjects != 25000 || d.MaxInboxItems != 500 {
		t.Errorf("defaults = %+v", d)
	}
	for name, l := range map[string]quota.Limits{
		"max_user_bytes":         {MaxUserBytes: -1},
		"max_event_bytes":        {MaxEventBytes: -1},
		"max_contact_bytes":      {MaxContactBytes: -1},
		"max_calendars":          {MaxCalendars: -1},
		"max_address_books":      {MaxAddressBooks: -1},
		"max_collection_objects": {MaxCollectionObjects: -1},
		"max_inbox_items":        {MaxInboxItems: -1},
	} {
		if err := l.Validate(); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("negative %s: err = %v", name, err)
		}
	}
}

func TestParseAndFormatSize(t *testing.T) {
	for in, want := range map[string]int64{
		"0": 0, "1024": 1024, "52428800": 50 << 20,
		"4K": 4 << 10, "4k": 4 << 10, "4KB": 4 << 10, "4KiB": 4 << 10,
		"200M": 200 << 20, "200m": 200 << 20, "200MB": 200 << 20, "200MiB": 200 << 20,
		"1G": 1 << 30, "2g": 2 << 30, "100B": 100,
	} {
		got, err := quota.ParseSize(in)
		if err != nil || got != want {
			t.Errorf("ParseSize(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"", "M", "MB", "-5", "1.5G", "ten", "5T", "5 M", "99999999999999999999"} {
		if got, err := quota.ParseSize(in); err == nil {
			t.Errorf("ParseSize(%q) = %d, want an error", in, got)
		}
	}
	for n, want := range map[int64]string{
		0: "0 bytes", 910: "910 bytes", 1024: "1.0 KiB", 1536: "1.5 KiB",
		50 << 20: "50.0 MiB", 3 << 30: "3.0 GiB",
	} {
		if got := quota.FormatBytes(n); got != want {
			t.Errorf("FormatBytes(%d) = %q, want %q", n, got, want)
		}
	}
	if (quota.Limit{MaxBytes: 100}).Available(250) != 0 || (quota.Limit{MaxBytes: 100}).Available(40) != 60 {
		t.Error("Limit.Available")
	}
}

// Forget marks the figure to be summed again; it does not drop it. A write
// decided before that sum is still held to the remembered usage, which a
// removal can only have made too high: dropping it left the write nothing
// to be held to, and deleting a collection was a way to open that window.
func TestForgetKeepsTheFigureUntilItIsSummedAgain(t *testing.T) {
	ctx := context.Background()
	store := newStore()
	store.collection(alice, cal, 600, 400) // at the limit
	e, _ := enforcer(store, quota.Limits{MaxUserBytes: 1000})
	if _, err := e.AddObject(ctx, cal, 1, noMov); err == nil {
		t.Fatal("a create at the limit was admitted")
	}
	sumsBefore, _ := store.reads()

	e.Forget(alice)
	// Still refused, and on a fresh sum: the Forget asked for one.
	if _, err := e.AddObject(ctx, cal, 1, noMov); err == nil {
		t.Fatal("a create at the limit was admitted right after Forget")
	}
	if sumsAfter, _ := store.reads(); sumsAfter <= sumsBefore {
		t.Errorf("usage was not summed again after Forget (%d sums before, %d after)", sumsBefore, sumsAfter)
	}
	if u, _ := e.Usage(ctx, alice); u.Bytes != 1000 {
		t.Errorf("usage after Forget = %d bytes, want the 1000 that are stored", u.Bytes)
	}
}

// An account over its limit is refused an overwriting copy before anything
// is removed for it: the write after the removal would be refused, and the
// destination would have been lost for nothing.
func TestOverLimitOverwriteIsRefusedUpFront(t *testing.T) {
	ctx := context.Background()
	store := newStore()
	store.collection(alice, cal, 800, 400) // 1200 held against a limit of 1000
	e, _ := enforcer(store, quota.Limits{MaxUserBytes: 1000})
	if err := e.CheckAddObject(ctx, cal, 300, noMov, 400); err == nil {
		t.Error("a copy that leaves the account over its limit passed the pre-check")
	}
	// One that brings the account within its limit is fine.
	if err := e.CheckAddObject(ctx, cal, 100, noMov, 400); err != nil {
		t.Errorf("a copy that brings the account under its limit: %v", err)
	}
}
