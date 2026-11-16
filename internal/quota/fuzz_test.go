package quota_test

// FuzzEnforcerModel runs the Enforcer through operation sequences the fuzzer
// chooses (creates, resizes, deletes, moves, new and deleted collections,
// exempt deliveries, overrides, Forget, writes left pending, time passing)
// and holds it to a model: the fake store plus the writes admitted but not
// yet settled.
//
// With one process there is no other writer, so the Enforcer has no excuse
// to be off: every decision must be exactly what the model's figures say,
// and the usage it reports must be exactly the model's. `go test` replays
// the seeds; fuzz with
//
//	go test ./internal/quota/ -run '^$' -fuzz FuzzEnforcerModel -fuzztime 5m

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/migadu/calendsd/internal/quota"
)

const (
	modelUserBytes   = 1000
	modelObjects     = 4
	modelCalendars   = 3
	modelAddressBook = 2
)

// pendingAdd is a create the Enforcer admitted whose write has not
// finished: it counts for the Enforcer but is not in the store yet.
type pendingAdd struct {
	r    *quota.Reservation
	c    quota.Collection
	size int64
}

type enforcerModel struct {
	t       *testing.T
	ctx     context.Context
	e       *quota.Enforcer
	clk     *clock
	store   *fakeStore
	live    []quota.Collection
	pending []pendingAdd
	nextID  int
	log     []string // the operations so far, for the failure message
}

func newEnforcerModel(t *testing.T) *enforcerModel {
	store := newStore()
	store.collection(alice, cal, 300, 200)
	store.collection(alice, book, 50)
	store.collection(bob, bobs, 900)
	e, clk := enforcer(store, quota.Limits{
		MaxUserBytes:         modelUserBytes,
		MaxCollectionObjects: modelObjects,
		MaxCalendars:         modelCalendars,
		MaxAddressBooks:      modelAddressBook,
	})
	return &enforcerModel{
		t: t, ctx: context.Background(), e: e, clk: clk, store: store,
		live: []quota.Collection{cal, book, bobs}, nextID: 100,
	}
}

func (m *enforcerModel) fail(format string, args ...any) {
	m.t.Helper()
	m.t.Fatalf("%s\nafter:\n  %s", fmt.Sprintf(format, args...), strings.Join(m.log, "\n  "))
}

// owner, objects and setObjects read and write the store directly.
func (m *enforcerModel) owner(c quota.Collection) string {
	m.store.mu.Lock()
	defer m.store.mu.Unlock()
	return m.store.owners[c]
}

func (m *enforcerModel) objects(c quota.Collection) []int64 {
	m.store.mu.Lock()
	defer m.store.mu.Unlock()
	return slices.Clone(m.store.objects[c])
}

func (m *enforcerModel) setObjects(c quota.Collection, sizes []int64) {
	m.store.mu.Lock()
	defer m.store.mu.Unlock()
	m.store.objects[c] = sizes
}

// expected is the usage the Enforcer should report for principal: what the
// store holds plus the pending creates.
func (m *enforcerModel) expected(principal string) quota.Usage {
	u, err := m.store.Usage(m.ctx, principal)
	if err != nil {
		m.fail("store usage: %v", err)
	}
	for _, p := range m.pending {
		if m.owner(p.c) == principal {
			u.Bytes += p.size
			u.Objects++
			u.PerCollection[p.c]++
		}
	}
	return u
}

// limit is the model's limit on principal's total; zero or less is none.
func (m *enforcerModel) limit(principal string) int64 {
	m.store.mu.Lock()
	defer m.store.mu.Unlock()
	if l, ok := m.store.overrides[principal]; ok {
		return l.MaxBytes
	}
	return modelUserBytes
}

func (m *enforcerModel) fitsTotal(principal string, used, delta int64) bool {
	lim := m.limit(principal)
	return lim <= 0 || used+delta <= lim
}

// decided checks an admission against the model's answer.
func (m *enforcerModel) decided(what string, want bool, err error) bool {
	m.t.Helper()
	switch {
	case err != nil && !quota.IsExceeded(err):
		m.fail("%s: unexpected error %v", what, err)
	case want && err != nil:
		m.fail("%s: refused, but the model says it fits: %v", what, err)
	case !want && err == nil:
		m.fail("%s: admitted, but the model says it does not fit", what)
	}
	return err == nil
}

func (m *enforcerModel) hasPendingIn(c quota.Collection) bool {
	return slices.ContainsFunc(m.pending, func(p pendingAdd) bool { return p.c == c })
}

// step runs one operation decoded from four fuzz bytes.
func (m *enforcerModel) step(op, a, b, x byte) {
	pick := func(n byte) quota.Collection { return m.live[int(n)%len(m.live)] }
	principal := []string{alice, bob}[a%2]

	switch op % 12 {
	case 0, 1: // create an object (twice the weight: it is what fills quotas)
		c, size := pick(a), int64(b)*8
		owner := m.owner(c)
		u := m.expected(owner)
		want := u.PerCollection[c] < modelObjects && m.fitsTotal(owner, u.Bytes, size)
		what := fmt.Sprintf("create %d bytes in %v", size, c)
		m.log = append(m.log, what)
		r, err := m.e.AddObject(m.ctx, c, size, noMov)
		if !m.decided(what, want, err) {
			return
		}
		switch {
		case x%3 == 1:
			r.Done(false)
		case x%3 == 2 && len(m.pending) < 3:
			m.pending = append(m.pending, pendingAdd{r: r, c: c, size: size})
		default:
			m.setObjects(c, append(m.objects(c), size))
			r.Done(true)
		}

	case 2: // the oldest pending create finishes, or fails
		if len(m.pending) == 0 {
			return
		}
		p := m.pending[0]
		m.pending = m.pending[1:]
		stored := x%2 == 0
		m.log = append(m.log, fmt.Sprintf("settle create in %v stored=%v", p.c, stored))
		if stored {
			m.setObjects(p.c, append(m.objects(p.c), p.size))
		}
		p.r.Done(stored)

	case 3: // resize an object
		c := pick(a)
		objs := m.objects(c)
		if len(objs) == 0 {
			return
		}
		i := int(x) % len(objs)
		old, size := objs[i], int64(b)*8
		owner := m.owner(c)
		want := size <= old || m.fitsTotal(owner, m.expected(owner).Bytes, size-old)
		what := fmt.Sprintf("resize %d→%d bytes in %v", old, size, c)
		m.log = append(m.log, what)
		if err := m.e.PrepareResize(m.ctx, c, size); err != nil {
			m.fail("%s: PrepareResize: %v", what, err)
		}
		r, err := m.e.ResizeObject(m.ctx, c, old, size)
		if !m.decided(what, want, err) {
			return
		}
		stored := x%2 == 0
		if stored {
			objs[i] = size
			m.setObjects(c, objs)
		}
		r.Done(stored)

	case 4: // delete an object
		c := pick(a)
		objs := m.objects(c)
		if len(objs) == 0 {
			return
		}
		i := int(b) % len(objs)
		m.log = append(m.log, fmt.Sprintf("delete %d bytes from %v", objs[i], c))
		size := objs[i]
		m.setObjects(c, slices.Delete(objs, i, i+1))
		m.e.RemoveObject(c, size)

	case 5: // move an object to another collection (of the same owner or not)
		from, to := pick(a), pick(b)
		objs := m.objects(from)
		if from == to || len(objs) == 0 {
			return
		}
		i := int(x) % len(objs)
		size, fromOwner, toOwner := objs[i], m.owner(from), m.owner(to)
		u := m.expected(toOwner)
		want := u.PerCollection[to] < modelObjects &&
			(fromOwner == toOwner || m.fitsTotal(toOwner, u.Bytes, size))
		what := fmt.Sprintf("move %d bytes %v→%v", size, from, to)
		m.log = append(m.log, what)
		r, err := m.e.AddObject(m.ctx, to, size, quota.Transfer{Owner: fromOwner, Bytes: size})
		if !m.decided(what, want, err) {
			return
		}
		m.setObjects(to, append(m.objects(to), size))
		m.setObjects(from, slices.Delete(objs, i, i+1))
		r.Done(true)
		m.e.RemoveObject(from, size)

	case 6: // create a collection
		kind, max := quota.Calendars, modelCalendars
		if b%2 == 1 {
			kind, max = quota.Contacts, modelAddressBook
		}
		u := m.expected(principal)
		have := u.Calendars
		if kind == quota.Contacts {
			have = u.AddressBooks
		}
		what := fmt.Sprintf("new collection kind=%d for %s", kind, principal)
		m.log = append(m.log, what)
		r, err := m.e.AddCollection(m.ctx, kind, principal)
		if !m.decided(what, have < max, err) {
			return
		}
		if x%2 == 1 {
			r.Done(false)
			return
		}
		c := quota.Collection{Kind: kind, ID: fmt.Sprint(m.nextID)}
		m.nextID++
		m.store.collection(principal, c)
		m.live = append(m.live, c)
		m.e.CollectionCreated(c, principal)
		r.Done(true)

	case 7: // delete a collection with everything in it
		c := pick(a)
		if len(m.live) == 1 || m.hasPendingIn(c) {
			return
		}
		m.log = append(m.log, fmt.Sprintf("delete collection %v", c))
		m.store.mu.Lock()
		delete(m.store.objects, c)
		delete(m.store.owners, c)
		m.store.mu.Unlock()
		m.live = slices.DeleteFunc(m.live, func(l quota.Collection) bool { return l == c })
		m.e.ForgetOwnerOf(c)

	case 8: // an exempt delivery: never refused, always counted
		c, size := pick(a), int64(b)*8
		m.log = append(m.log, fmt.Sprintf("exempt create %d bytes in %v", size, c))
		r, err := m.e.AddObject(quota.Exempt(m.ctx), c, size, noMov)
		if err != nil {
			m.fail("exempt create refused: %v", err)
		}
		m.setObjects(c, append(m.objects(c), size))
		r.Done(true)

	case 9: // an operator sets (or lifts, at zero) an override
		lim := int64(b) * 16
		m.log = append(m.log, fmt.Sprintf("override %s to %d", principal, lim))
		m.store.mu.Lock()
		m.store.overrides[principal] = quota.Limit{MaxBytes: lim, Source: quota.FromUser}
		m.store.mu.Unlock()
		m.e.Forget(principal)

	case 10: // time passes, across refreshAfter and the TTL
		d := time.Duration(b) * time.Second
		m.log = append(m.log, fmt.Sprintf("advance %v", d))
		m.clk.Advance(d)

	case 11: // Forget, or look at the usage
		if x%2 == 0 {
			m.log = append(m.log, "forget "+principal)
			m.e.Forget(principal)
			return
		}
		m.checkUsage(principal)
	}
}

// checkUsage compares the Enforcer's figure for principal with the model's.
func (m *enforcerModel) checkUsage(principal string) {
	m.t.Helper()
	got, err := m.e.Usage(m.ctx, principal)
	if err != nil {
		m.fail("Usage(%s): %v", principal, err)
	}
	want := m.expected(principal)
	nonzero := func(per map[quota.Collection]int64) map[quota.Collection]int64 {
		out := map[quota.Collection]int64{}
		for c, n := range per {
			if n != 0 {
				out[c] = n
			}
		}
		return out
	}
	g, w := nonzero(got.PerCollection), nonzero(want.PerCollection)
	same := got.Bytes == want.Bytes && got.Objects == want.Objects &&
		got.Calendars == want.Calendars && got.AddressBooks == want.AddressBooks && len(g) == len(w)
	for c, n := range w {
		same = same && g[c] == n
	}
	if !same {
		m.fail("Usage(%s) = %+v, model says %+v", principal, got, want)
	}
}

func FuzzEnforcerModel(f *testing.F) {
	for _, seed := range [][]byte{
		// fill alice's calendar to the object limit, then one more
		{0, 0, 10, 0, 0, 0, 10, 0, 0, 0, 10, 0, 11, 0, 0, 1},
		// a pending create, a usage check while it is pending, then it fails
		{0, 0, 50, 2, 11, 0, 0, 1, 2, 0, 0, 1, 11, 0, 0, 1},
		// grow past the limit, override up, grow again, override to unlimited
		{3, 0, 120, 0, 9, 0, 255, 0, 3, 0, 255, 0, 9, 0, 0, 0, 0, 0, 255, 0},
		// an exempt delivery takes alice over; a create is refused, a shrink is not
		{8, 0, 120, 0, 0, 0, 1, 0, 3, 0, 0, 0, 11, 0, 0, 1},
		// a move between alice's collections when she is full
		{8, 0, 60, 0, 5, 0, 1, 0, 11, 0, 0, 1},
		// collections: create up to the limit, delete one, create again
		{6, 0, 0, 0, 6, 0, 0, 0, 6, 0, 0, 0, 7, 3, 0, 0, 6, 0, 0, 0, 11, 0, 0, 1},
		// time passes over the TTL with a pending write
		{0, 0, 30, 2, 10, 0, 61, 0, 11, 0, 0, 1, 2, 0, 0, 0, 11, 0, 0, 1},
		// bob, near his limit, from the start
		{0, 2, 12, 0, 0, 2, 13, 0, 11, 1, 0, 1},
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, ops []byte) {
		if len(ops) > 400 {
			ops = ops[:400]
		}
		m := newEnforcerModel(t)
		for i := 0; i+3 < len(ops); i += 4 {
			m.step(ops[i], ops[i+1], ops[i+2], ops[i+3])
		}
		// Whatever is still pending fails; then both figures must agree.
		for _, p := range m.pending {
			p.r.Done(false)
		}
		m.pending = nil
		m.checkUsage(alice)
		m.checkUsage(bob)
	})
}
