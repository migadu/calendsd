package storage_test

// Storage quotas against real Postgres: what counts toward a user, which
// override applies, and every storage write path held to the limits, with
// the cases existing data must keep working in. The fixture is quotaDB:
// alice and bob at example.org, carol at other.example, nomail without an
// address; alice owns a calendar (shared read-write with bob) and an
// address book, bob owns a calendar. Skips when the dev DB is absent.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/migadu/calendsd/internal/caldav"
	"github.com/migadu/calendsd/internal/quota"
	"github.com/migadu/calendsd/internal/storage"
	"github.com/migadu/calendsd/internal/storage/storagetest"
)

const (
	qAlice, qBob, qCarol, qNoMail = "principals/alice", "principals/bob", "principals/carol", "principals/nomail"
)

// quotaFixture is the seeded database with the ids the tests address.
type quotaFixture struct {
	db *sql.DB
	// aliceCal is alice's calendar as she sees it, sharedCal the same
	// calendar through bob's read-write instance, bobCal bob's own.
	aliceCal, sharedCal, bobCal caldav.CalendarID
	aliceBook                   string
}

func quotaDB(t *testing.T, name string) *quotaFixture {
	t.Helper()
	db := storagetest.NewDB(t, name)
	mustExec(t, db, `
INSERT INTO principals (uri, email, displayname) VALUES
  ('principals/alice', 'alice@example.org', 'Alice'),
  ('principals/bob',   'Bob@Example.ORG',   'Bob'),
  ('principals/carol', 'carol@other.example', 'Carol'),
  ('principals/nomail', NULL, 'No Mail');
INSERT INTO calendars (synctoken, components) VALUES (1, 'VEVENT,VTODO');
INSERT INTO calendarinstances (calendarid, principaluri, access, uri, displayname)
  VALUES (currval('calendars_id_seq'), 'principals/alice', 1, 'default', 'Alice');
INSERT INTO calendarinstances (calendarid, principaluri, access, uri, displayname, share_href, share_invitestatus)
  VALUES (currval('calendars_id_seq'), 'principals/bob', 3, 'alice-shared', 'Alice', 'mailto:bob@example.org', 2);
INSERT INTO calendars (synctoken, components) VALUES (1, 'VEVENT,VTODO');
INSERT INTO calendarinstances (calendarid, principaluri, access, uri, displayname)
  VALUES (currval('calendars_id_seq'), 'principals/bob', 1, 'default', 'Bob');
INSERT INTO addressbooks (principaluri, uri, displayname, synctoken)
  VALUES ('principals/alice', 'contacts', 'Contacts', 1);`)

	f := &quotaFixture{db: db}
	cals := &storage.CalDAV{DB: db}
	instance := func(principal, uri string) caldav.CalendarID {
		infos, err := cals.CalendarsForUser(t.Context(), principal)
		if err != nil {
			t.Fatal(err)
		}
		for _, info := range infos {
			if info.URI == uri {
				return info.ID
			}
		}
		t.Fatalf("%s has no calendar %q", principal, uri)
		return caldav.CalendarID{}
	}
	f.aliceCal, f.sharedCal, f.bobCal = instance(qAlice, "default"), instance(qBob, "alice-shared"), instance(qBob, "default")
	if f.aliceCal.Calendar != f.sharedCal.Calendar {
		t.Fatalf("fixture: bob's shared instance is of calendar %s, alice's is %s", f.sharedCal.Calendar, f.aliceCal.Calendar)
	}
	if err := db.QueryRow(`SELECT id::text FROM addressbooks WHERE principaluri = 'principals/alice'`).Scan(&f.aliceBook); err != nil {
		t.Fatal(err)
	}
	return f
}

// backends returns the two storage backends over the fixture, sharing one
// Enforcer with the given limits (as the composed server does) and a clock
// the test holds.
func (f *quotaFixture) backends(limits quota.Limits) (*storage.CalDAV, *storage.CardDAV, *quota.Enforcer, *testClock) {
	clock := &testClock{now: time.Unix(1_800_000_000, 0)}
	e := quota.New(limits, &storage.Quota{DB: f.db})
	e.SetClock(clock.Now, 0)
	return &storage.CalDAV{DB: f.db, Quota: e}, &storage.CardDAV{DB: f.db, Quota: e}, e, clock
}

type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// eventOfSize is a VEVENT padded with a DESCRIPTION to exactly size bytes.
func eventOfSize(uid string, size int) []byte {
	head := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VEVENT\r\nUID:" + uid +
		"\r\nDTSTART:20260101T120000Z\r\nDTEND:20260101T130000Z\r\nDESCRIPTION:"
	tail := "\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	if pad := size - len(head) - len(tail); pad >= 0 {
		return []byte(head + strings.Repeat("x", pad) + tail)
	}
	panic(fmt.Sprintf("eventOfSize: %d bytes is too small", size))
}

// cardOfSize is a vCard padded with a NOTE to exactly size bytes.
func cardOfSize(uid string, size int) []byte {
	head := "BEGIN:VCARD\r\nVERSION:3.0\r\nUID:" + uid + "\r\nFN:Person " + uid + "\r\nNOTE:"
	tail := "\r\nEND:VCARD\r\n"
	if pad := size - len(head) - len(tail); pad >= 0 {
		return []byte(head + strings.Repeat("x", pad) + tail)
	}
	panic(fmt.Sprintf("cardOfSize: %d bytes is too small", size))
}

func wantQuotaRefusal(t *testing.T, what string, err error, mentions string) {
	t.Helper()
	var qe *quota.Error
	if !errors.As(err, &qe) {
		t.Fatalf("%s: err = %v, want a quota refusal", what, err)
	}
	if !strings.Contains(qe.Message, mentions) {
		t.Errorf("%s: message %q does not mention %q", what, qe.Message, mentions)
	}
}

func usageOf(t *testing.T, db *sql.DB, principal string) quota.Usage {
	t.Helper()
	u, err := (&storage.Quota{DB: db}).Usage(t.Context(), principal)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

// A user's usage is the size of every object in the calendars they own and
// every card in their address books. A calendar shared with them counts
// for its owner; inbox items are not counted at all.
func TestQuotaUsageCountsOwnedCollections(t *testing.T) {
	f := quotaDB(t, "calserver_quota_usage")
	cals, cards := &storage.CalDAV{DB: f.db}, &storage.CardDAV{DB: f.db}
	ctx := t.Context()

	if u := usageOf(t, f.db, qAlice); u.Bytes != 0 || u.Objects != 0 || u.Calendars != 1 || u.AddressBooks != 1 {
		t.Fatalf("empty alice = %+v, want one calendar and one address book holding nothing", u)
	}

	mustCreate := func(id caldav.CalendarID, uid string, size int) {
		t.Helper()
		if _, err := cals.CreateCalendarObject(ctx, id, uid+".ics", eventOfSize(uid, size)); err != nil {
			t.Fatal(err)
		}
	}
	mustCreate(f.aliceCal, "a1", 1000)
	mustCreate(f.aliceCal, "a2", 500)
	mustCreate(f.sharedCal, "written-by-bob", 700) // into alice's calendar, through bob's instance
	mustCreate(f.bobCal, "b1", 300)
	if _, err := cards.CreateCard(ctx, f.aliceBook, "c1.vcf", cardOfSize("c1", 400)); err != nil {
		t.Fatal(err)
	}
	// An inbox item is not the user's stored data.
	if err := cals.CreateSchedulingObject(ctx, qAlice, "inbox1.ics", eventOfSize("inbox1", 5000)); err != nil {
		t.Fatal(err)
	}

	alice := usageOf(t, f.db, qAlice)
	if alice.Bytes != 1000+500+700+400 || alice.Objects != 4 {
		t.Errorf("alice = %d bytes in %d objects, want 2600 in 4 (her events, the one bob wrote into her calendar, her card)", alice.Bytes, alice.Objects)
	}
	aliceCal := quota.Collection{Kind: quota.Calendars, ID: f.aliceCal.Calendar}
	aliceBook := quota.Collection{Kind: quota.Contacts, ID: f.aliceBook}
	if alice.PerCollection[aliceCal] != 3 || alice.PerCollection[aliceBook] != 1 || len(alice.PerCollection) != 2 {
		t.Errorf("alice per collection = %v", alice.PerCollection)
	}
	bob := usageOf(t, f.db, qBob)
	if bob.Bytes != 300 || bob.Objects != 1 || bob.Calendars != 1 || bob.AddressBooks != 0 {
		t.Errorf("bob = %+v, want only his own calendar's 300 bytes: the shared one is alice's", bob)
	}

	// Who a write counts toward is the calendar's owner, whoever's
	// instance it came through.
	q := &storage.Quota{DB: f.db}
	if owner, err := q.Owner(ctx, aliceCal); err != nil || owner != qAlice {
		t.Errorf("owner of alice's calendar = %q, %v", owner, err)
	}
	if owner, err := q.Owner(ctx, aliceBook); err != nil || owner != qAlice {
		t.Errorf("owner of alice's address book = %q, %v", owner, err)
	}
	if owner, err := q.Owner(ctx, quota.Collection{Kind: quota.Calendars, ID: "999999"}); err != nil || owner != "" {
		t.Errorf("owner of a missing calendar = %q, %v", owner, err)
	}

	// The largest users, largest first.
	top, err := q.Top(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(top) != 2 || top[0] != (storage.QuotaUser{Principal: qAlice, Bytes: 2600, Objects: 4}) ||
		top[1] != (storage.QuotaUser{Principal: qBob, Bytes: 300, Objects: 1}) {
		t.Errorf("top = %+v", top)
	}
	if top, _ := q.Top(ctx, 1); len(top) != 1 || top[0].Principal != qAlice {
		t.Errorf("top 1 = %+v", top)
	}
}

// The limit on a user's total: their own override, else their email
// domain's, else the configured default. A domain row limits each user of
// the domain; 0 in a row means unlimited.
func TestQuotaOverridePrecedence(t *testing.T) {
	f := quotaDB(t, "calserver_quota_override")
	q := &storage.Quota{DB: f.db}
	ctx := t.Context()
	limits := quota.Limits{MaxUserBytes: 1000}
	limitOf := func(principal string) quota.Limit {
		t.Helper()
		// A fresh Enforcer each time: this asks what the database says.
		l, err := quota.New(limits, q).Limit(ctx, principal)
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	set := func(scope, name string, max int64) {
		t.Helper()
		if err := q.SetOverride(ctx, scope, name, max); err != nil {
			t.Fatal(err)
		}
	}

	for _, p := range []string{qAlice, qBob, qCarol, qNoMail} {
		if l := limitOf(p); l != (quota.Limit{MaxBytes: 1000, Source: quota.FromDefault}) {
			t.Errorf("%s with no override = %+v, want the default", p, l)
		}
	}

	// A domain override applies to each of its users (bob's address is
	// stored in mixed case), not to other domains, not to a principal
	// without an address.
	set(storage.QuotaScopeDomain, "Example.ORG", 5000)
	for _, p := range []string{qAlice, qBob} {
		if l := limitOf(p); l != (quota.Limit{MaxBytes: 5000, Source: quota.FromDomain}) {
			t.Errorf("%s under a domain override = %+v", p, l)
		}
	}
	for _, p := range []string{qCarol, qNoMail} {
		if l := limitOf(p); l.Source != quota.FromDefault {
			t.Errorf("%s = %+v, want the default: the override is for another domain", p, l)
		}
	}

	// A user's own override beats the domain's, either way round.
	set(storage.QuotaScopeUser, qAlice, 200)
	if l := limitOf(qAlice); l != (quota.Limit{MaxBytes: 200, Source: quota.FromUser}) {
		t.Errorf("alice with her own override = %+v", l)
	}
	if l := limitOf(qBob); l.MaxBytes != 5000 || l.Source != quota.FromDomain {
		t.Errorf("bob = %+v, want the domain override still", l)
	}
	// Setting again replaces; 0 is unlimited.
	set(storage.QuotaScopeUser, qAlice, 0)
	if l := limitOf(qAlice); !l.Unlimited() || l.Source != quota.FromUser {
		t.Errorf("alice with an override of 0 = %+v, want unlimited", l)
	}
	set(storage.QuotaScopeUser, qNoMail, 777)
	if l := limitOf(qNoMail); l != (quota.Limit{MaxBytes: 777, Source: quota.FromUser}) {
		t.Errorf("nomail with its own override = %+v", l)
	}

	// The report an operator reads says the same.
	report, err := q.Report(ctx, limits, qBob)
	if err != nil {
		t.Fatal(err)
	}
	if report.LimitBytes != 5000 || report.LimitSource != "domain override" || report.Unlimited || report.AvailableBytes != 5000 {
		t.Errorf("bob's report = %+v", report)
	}
	if report, _ := q.Report(ctx, limits, qAlice); !report.Unlimited || report.LimitSource != "user override" {
		t.Errorf("alice's report = %+v", report)
	}
	if _, err := q.Report(ctx, limits, "principals/nobody"); !errors.Is(err, storage.ErrNoPrincipal) {
		t.Errorf("report of a missing principal = %v, want ErrNoPrincipal", err)
	}

	// Unsetting falls back one step at a time.
	if removed, err := q.UnsetOverride(ctx, storage.QuotaScopeUser, qAlice); err != nil || !removed {
		t.Fatalf("unset alice = %t, %v", removed, err)
	}
	if l := limitOf(qAlice); l.MaxBytes != 5000 || l.Source != quota.FromDomain {
		t.Errorf("alice after unsetting her override = %+v, want the domain's", l)
	}
	if removed, err := q.UnsetOverride(ctx, storage.QuotaScopeDomain, "example.org"); err != nil || !removed {
		t.Fatalf("unset domain = %t, %v", removed, err)
	}
	if l := limitOf(qAlice); l.Source != quota.FromDefault {
		t.Errorf("alice after unsetting the domain = %+v, want the default", l)
	}
	if removed, err := q.UnsetOverride(ctx, storage.QuotaScopeDomain, "example.org"); err != nil || removed {
		t.Errorf("unset of a missing override = %t, %v", removed, err)
	}

	overrides, err := q.Overrides(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(overrides) != 1 || overrides[0].Scope != "user" || overrides[0].Name != qNoMail || overrides[0].MaxBytes != 777 {
		t.Errorf("overrides = %+v", overrides)
	}

	// What must not get into the table.
	for what, err := range map[string]error{
		"negative":          q.SetOverride(ctx, storage.QuotaScopeUser, qAlice, -1),
		"unknown principal": q.SetOverride(ctx, storage.QuotaScopeUser, "principals/nobody", 5),
		"not a principal":   q.SetOverride(ctx, storage.QuotaScopeUser, "alice", 5),
		"address as domain": q.SetOverride(ctx, storage.QuotaScopeDomain, "alice@example.org", 5),
		"empty domain":      q.SetOverride(ctx, storage.QuotaScopeDomain, " ", 5),
		"unknown scope":     q.SetOverride(ctx, "group", "x", 5),
	} {
		if err == nil {
			t.Errorf("SetOverride (%s) was accepted", what)
		}
	}
	if err := q.SetOverride(ctx, storage.QuotaScopeUser, "principals/nobody", 5); !errors.Is(err, storage.ErrNoPrincipal) {
		t.Errorf("override for a missing principal = %v, want ErrNoPrincipal", err)
	}

	// A deleted user's override goes with them: a later account of the
	// same name must not inherit it.
	mustExec(t, f.db, `INSERT INTO users (username, digesta1) VALUES ('nomail', 'x')`)
	if err := (&storage.AdminWrites{DB: f.db}).DeleteUser(ctx, "nomail"); err != nil {
		t.Fatal(err)
	}
	if overrides, _ := q.Overrides(ctx); len(overrides) != 0 {
		t.Errorf("overrides after deleting the user = %+v, want none", overrides)
	}
}

// A changed override reaches a running server once the cache TTL has
// passed, with no restart, and the writes in between cost no query for it.
func TestQuotaOverrideTakesEffectAfterTTL(t *testing.T) {
	f := quotaDB(t, "calserver_quota_ttl")
	cals, _, e, clock := f.backends(quota.Limits{MaxUserBytes: 1000})
	q := &storage.Quota{DB: f.db}
	ctx := t.Context()
	put := func(uid string, size int) error {
		_, err := cals.CreateCalendarObject(ctx, f.aliceCal, uid+".ics", eventOfSize(uid, size))
		return err
	}

	if err := put("e1", 800); err != nil {
		t.Fatal(err)
	}
	wantQuotaRefusal(t, "past the default", put("e2", 400), "1000 bytes")

	// The operator raises alice's limit with calctl (another process).
	if err := q.SetOverride(ctx, storage.QuotaScopeUser, qAlice, 3000); err != nil {
		t.Fatal(err)
	}
	clock.Advance(30 * time.Second)
	wantQuotaRefusal(t, "30 s after the override, inside the TTL", put("e2", 400), "1000 bytes")
	clock.Advance(31 * time.Second)
	if err := put("e2", 400); err != nil {
		t.Fatalf("create after the TTL, under the raised limit: %v", err)
	}
	if l, _ := e.Limit(ctx, qAlice); l.MaxBytes != 3000 || l.Source != quota.FromUser {
		t.Errorf("limit = %+v", l)
	}

	// And lowering it again: alice is now over, and only growth is refused.
	if _, err := q.UnsetOverride(ctx, storage.QuotaScopeUser, qAlice); err != nil {
		t.Fatal(err)
	}
	clock.Advance(61 * time.Second)
	wantQuotaRefusal(t, "after the override was removed", put("e3", 200), "1000 bytes")
	if _, err := cals.UpdateCalendarObject(ctx, f.aliceCal, "e2.ics", eventOfSize("e2", 400)); err != nil {
		t.Errorf("same-size update while over the lowered limit: %v", err)
	}
}

// Calendar writes through storage: a create is refused when it would take
// the owner past their total, an account at or over it can still update
// without growing and delete, a refused write changes nothing, and a
// sharee's write counts toward the calendar's owner.
func TestCalendarWritesHeldToQuota(t *testing.T) {
	f := quotaDB(t, "calserver_quota_calwrites")
	cals, _, _, _ := f.backends(quota.Limits{MaxUserBytes: 2000})
	ctx := t.Context()
	create := func(id caldav.CalendarID, uid string, size int) error {
		_, err := cals.CreateCalendarObject(ctx, id, uid+".ics", eventOfSize(uid, size))
		return err
	}
	stored := func(uri string) (size int64) {
		t.Helper()
		if err := f.db.QueryRow(`SELECT size FROM calendarobjects WHERE calendarid = $1 AND uri = $2`,
			f.aliceCal.Calendar, uri).Scan(&size); err != nil {
			t.Fatalf("%s: %v", uri, err)
		}
		return size
	}
	changes := func() (n int) {
		t.Helper()
		if err := f.db.QueryRow(`SELECT count(*) FROM calendarchanges WHERE calendarid = $1`, f.aliceCal.Calendar).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	if err := create(f.aliceCal, "e1", 1200); err != nil {
		t.Fatal(err)
	}
	if err := create(f.aliceCal, "e2", 800); err != nil {
		t.Fatalf("create to exactly the limit: %v", err)
	}
	before := changes()
	wantQuotaRefusal(t, "create at the limit", create(f.aliceCal, "e3", 300), "Delete events or contacts")
	if n := changes(); n != before {
		t.Errorf("a refused create left %d change rows", n-before)
	}
	// Bob may write into alice's calendar, and that is alice's quota too.
	wantQuotaRefusal(t, "sharee's create into the full owner's calendar", create(f.sharedCal, "from-bob", 300), "2000 bytes")
	// Bob's own calendar is another account.
	if err := create(f.bobCal, "b1", 1500); err != nil {
		t.Fatalf("bob's own create while alice is full: %v", err)
	}

	// At the limit: same size and smaller go through, larger does not.
	if _, err := cals.UpdateCalendarObject(ctx, f.aliceCal, "e1.ics", eventOfSize("e1", 1200)); err != nil {
		t.Errorf("same-size update at the limit: %v", err)
	}
	_, err := cals.UpdateCalendarObject(ctx, f.aliceCal, "e1.ics", eventOfSize("e1", 1201))
	wantQuotaRefusal(t, "growing update at the limit", err, "would add 1 bytes")
	if got := stored("e1.ics"); got != 1200 {
		t.Errorf("a refused update left the object at %d bytes, want 1200", got)
	}
	// The conditional form is held to the same rule, and refused before
	// anything is written.
	obj, err := cals.CalendarObject(ctx, f.aliceCal, "e1.ics")
	if err != nil {
		t.Fatal(err)
	}
	before = changes()
	_, err = cals.UpdateCalendarObjectIfMatch(ctx, f.aliceCal, "e1.ics", eventOfSize("e1", 1300), obj.ETag)
	wantQuotaRefusal(t, "growing conditional update at the limit", err, "2000 bytes")
	if got, n := stored("e1.ics"), changes(); got != 1200 || n != before {
		t.Errorf("a refused conditional update left %d bytes and %d new change rows", got, n-before)
	}
	if _, err := cals.UpdateCalendarObjectIfMatch(ctx, f.aliceCal, "e1.ics", eventOfSize("e1", 1000), obj.ETag); err != nil {
		t.Errorf("shrinking conditional update at the limit: %v", err)
	}
	if _, err := cals.UpdateCalendarObjectIfMatch(ctx, f.aliceCal, "e1.ics", eventOfSize("e1", 900), obj.ETag); !errors.Is(err, caldav.ErrETagMismatch) {
		t.Errorf("conditional update with a stale tag = %v, want ErrETagMismatch", err)
	}
	if _, err := cals.UpdateCalendarObject(ctx, f.aliceCal, "gone.ics", eventOfSize("gone", 200)); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("update of a missing object = %v, want ErrNotFound", err)
	}

	// The 200 bytes the shrink freed are there at once, and no more.
	wantQuotaRefusal(t, "create past the freed room", create(f.aliceCal, "e3", 201), "2000 bytes")
	if err := create(f.aliceCal, "e3", 200); err != nil {
		t.Errorf("create into the room a shrinking update freed: %v", err)
	}
	// So is what a delete frees.
	if err := cals.DeleteCalendarObject(ctx, f.aliceCal, "e2.ics"); err != nil {
		t.Fatal(err)
	}
	if err := create(f.aliceCal, "e4", 800); err != nil {
		t.Errorf("create into the room a delete freed: %v", err)
	}
	if err := cals.DeleteCalendarObject(ctx, f.aliceCal, "e2.ics"); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("deleting a missing object = %v, want ErrNotFound", err)
	}
	if u := usageOf(t, f.db, qAlice); u.Bytes != 2000 || u.Objects != 3 {
		t.Errorf("alice stores %d bytes in %d objects, want exactly the 2000-byte limit in 3", u.Bytes, u.Objects)
	}
}

// An account already over its total when the limit arrives (the rows are
// put there directly, as existing data is) can read, delete and rewrite
// what it has; it is refused only what makes the total larger.
func TestGrandfatheredAccountOverTotal(t *testing.T) {
	f := quotaDB(t, "calserver_quota_grandfathered")
	for i, size := range []int{3000, 2500} {
		uid := "old" + strconv.Itoa(i)
		data := eventOfSize(uid, size)
		if _, err := f.db.Exec(`INSERT INTO calendarobjects (calendarid, uri, calendardata, lastmodified, etag, size, componenttype, uid)
			VALUES ($1, $2, $3::bytea, 0, md5($3::bytea), $4, 'VEVENT', $5)`, f.aliceCal.Calendar, uid+".ics", data, size, uid); err != nil {
			t.Fatal(err)
		}
	}
	bigCard := cardOfSize("oldcard", 1500)
	if _, err := f.db.Exec(`INSERT INTO cards (addressbookid, uri, carddata, lastmodified, etag, size)
		VALUES ($1, 'oldcard.vcf', $2::bytea, 0, md5($2::bytea), $3)`, f.aliceBook, bigCard, len(bigCard)); err != nil {
		t.Fatal(err)
	}
	cals, cards, _, _ := f.backends(quota.Limits{MaxUserBytes: 2000}) // alice holds 7000
	ctx := t.Context()

	if objs, err := cals.CalendarObjects(ctx, f.aliceCal); err != nil || len(objs) != 2 {
		t.Fatalf("reading while over the limit = %d objects, %v", len(objs), err)
	}
	if _, err := cals.UpdateCalendarObject(ctx, f.aliceCal, "old0.ics", eventOfSize("old0", 3000)); err != nil {
		t.Errorf("same-size update while over: %v", err)
	}
	if _, err := cals.UpdateCalendarObject(ctx, f.aliceCal, "old0.ics", eventOfSize("old0", 2900)); err != nil {
		t.Errorf("shrinking update while over: %v", err)
	}
	_, err := cals.UpdateCalendarObject(ctx, f.aliceCal, "old0.ics", eventOfSize("old0", 2901))
	wantQuotaRefusal(t, "growing update while over", err, "2000 bytes")
	_, err = cals.CreateCalendarObject(ctx, f.aliceCal, "new.ics", eventOfSize("new", 200))
	wantQuotaRefusal(t, "create while over", err, "2000 bytes")

	// Contacts share the total with calendars.
	if _, err := cards.UpdateCard(ctx, f.aliceBook, "oldcard.vcf", cardOfSize("oldcard", 1500)); err != nil {
		t.Errorf("same-size card update while over: %v", err)
	}
	_, err = cards.UpdateCard(ctx, f.aliceBook, "oldcard.vcf", cardOfSize("oldcard", 1501))
	wantQuotaRefusal(t, "growing card update while over", err, "calendars and contacts together")
	_, err = cards.CreateCard(ctx, f.aliceBook, "new.vcf", cardOfSize("new", 200))
	wantQuotaRefusal(t, "card create while over", err, "2000 bytes")

	// Deleting is always possible, and once under the limit writes are
	// accepted again.
	if err := cals.DeleteCalendarObject(ctx, f.aliceCal, "old0.ics"); err != nil {
		t.Fatal(err)
	}
	if err := cals.DeleteCalendarObject(ctx, f.aliceCal, "old1.ics"); err != nil {
		t.Fatal(err)
	}
	if _, err := cals.CreateCalendarObject(ctx, f.aliceCal, "new.ics", eventOfSize("new", 500)); err != nil {
		t.Errorf("create after deleting below the limit (1500 + 500 of 2000): %v", err)
	}
	_, err = cards.CreateCard(ctx, f.aliceBook, "new.vcf", cardOfSize("new", 200))
	wantQuotaRefusal(t, "card create at the limit again", err, "2000 bytes")
}

// Contact writes through storage, the three forms of them: create, update,
// conditional update.
func TestCardWritesHeldToQuota(t *testing.T) {
	f := quotaDB(t, "calserver_quota_cardwrites")
	_, cards, _, _ := f.backends(quota.Limits{MaxUserBytes: 1000})
	ctx := t.Context()
	stored := func(uri string) (size int64, etag string) {
		t.Helper()
		if err := f.db.QueryRow(`SELECT size, etag FROM cards WHERE addressbookid = $1 AND uri = $2`,
			f.aliceBook, uri).Scan(&size, &etag); err != nil {
			t.Fatalf("%s: %v", uri, err)
		}
		return size, etag
	}

	if _, err := cards.CreateCard(ctx, f.aliceBook, "c1.vcf", cardOfSize("c1", 600)); err != nil {
		t.Fatal(err)
	}
	_, err := cards.CreateCard(ctx, f.aliceBook, "c2.vcf", cardOfSize("c2", 401))
	wantQuotaRefusal(t, "card create past the limit", err, "Delete events or contacts")
	if _, err := cards.CreateCard(ctx, f.aliceBook, "c2.vcf", cardOfSize("c2", 400)); err != nil {
		t.Fatalf("card create to exactly the limit: %v", err)
	}

	_, err = cards.UpdateCard(ctx, f.aliceBook, "c1.vcf", cardOfSize("c1", 601))
	wantQuotaRefusal(t, "growing card update at the limit", err, "1000 bytes")
	_, etag := stored("c1.vcf")
	_, matched, err := cards.UpdateCardIfMatch(ctx, f.aliceBook, "c1.vcf", cardOfSize("c1", 700), etag)
	wantQuotaRefusal(t, "growing conditional card update at the limit", err, "1000 bytes")
	if size, _ := stored("c1.vcf"); matched || size != 600 {
		t.Errorf("refused card updates left matched=%t size=%d, want the 600 bytes there were", matched, size)
	}
	if _, matched, err := cards.UpdateCardIfMatch(ctx, f.aliceBook, "c1.vcf", cardOfSize("c1", 500), etag); err != nil || !matched {
		t.Errorf("shrinking conditional card update = %t, %v", matched, err)
	}
	if _, matched, err := cards.UpdateCardIfMatch(ctx, f.aliceBook, "c1.vcf", cardOfSize("c1", 400), etag); err != nil || matched {
		t.Errorf("conditional card update with a stale tag = %t, %v; want no match", matched, err)
	}
	if _, err := cards.UpdateCard(ctx, f.aliceBook, "gone.vcf", cardOfSize("gone", 100)); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("update of a missing card = %v, want ErrNotFound", err)
	}

	// Room freed by the shrink, by a delete, and by emptying the book.
	if _, err := cards.CreateCard(ctx, f.aliceBook, "c3.vcf", cardOfSize("c3", 100)); err != nil {
		t.Errorf("card create into the room a shrink freed: %v", err)
	}
	if err := cards.DeleteCard(ctx, f.aliceBook, "c2.vcf"); err != nil {
		t.Fatal(err)
	}
	if _, err := cards.CreateCard(ctx, f.aliceBook, "c4.vcf", cardOfSize("c4", 400)); err != nil {
		t.Errorf("card create into the room a delete freed: %v", err)
	}
	if n, err := cards.DeleteAllCards(ctx, f.aliceBook); err != nil || n != 3 {
		t.Fatalf("DeleteAllCards = %d, %v", n, err)
	}
	if _, err := cards.CreateCard(ctx, f.aliceBook, "c5.vcf", cardOfSize("c5", 1000)); err != nil {
		t.Errorf("card create after the book was emptied: %v", err)
	}
	if err := cards.DeleteCard(ctx, f.aliceBook, "c2.vcf"); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("deleting a missing card = %v, want ErrNotFound", err)
	}
}

// The counts: a user with the most collections allowed gets no more, a
// collection with the most objects allowed takes no more, and both leave
// everything else possible, including for those already over.
func TestCollectionAndObjectCountLimits(t *testing.T) {
	f := quotaDB(t, "calserver_quota_counts")
	// Alice already has three objects in a calendar that may hold two.
	for i := 0; i < 3; i++ {
		uid := "old" + strconv.Itoa(i)
		data := eventOfSize(uid, 200)
		if _, err := f.db.Exec(`INSERT INTO calendarobjects (calendarid, uri, calendardata, lastmodified, etag, size, componenttype, uid)
			VALUES ($1, $2, $3::bytea, 0, md5($3::bytea), 200, 'VEVENT', $4)`, f.aliceCal.Calendar, uid+".ics", data, uid); err != nil {
			t.Fatal(err)
		}
	}
	cals, cards, _, _ := f.backends(quota.Limits{MaxCollectionObjects: 2, MaxCalendars: 2, MaxAddressBooks: 2})
	ctx := t.Context()

	_, err := cals.CreateCalendarObject(ctx, f.aliceCal, "new.ics", eventOfSize("new", 200))
	wantQuotaRefusal(t, "create in a calendar over its object limit", err, "calendar holds 3 objects")
	if _, err := cals.UpdateCalendarObject(ctx, f.aliceCal, "old0.ics", eventOfSize("old0", 5000)); err != nil {
		t.Errorf("update in a calendar over its object limit: %v", err)
	}
	for _, uri := range []string{"old0.ics", "old1.ics"} {
		if err := cals.DeleteCalendarObject(ctx, f.aliceCal, uri); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := cals.CreateCalendarObject(ctx, f.aliceCal, "new.ics", eventOfSize("new", 200)); err != nil {
		t.Errorf("create after deleting below the object limit: %v", err)
	}
	_, err = cals.CreateCalendarObject(ctx, f.aliceCal, "new2.ics", eventOfSize("new2", 200))
	wantQuotaRefusal(t, "third object in a calendar limited to two", err, "at most 2")

	// The same limit for an address book.
	for _, uid := range []string{"c1", "c2"} {
		if _, err := cards.CreateCard(ctx, f.aliceBook, uid+".vcf", cardOfSize(uid, 200)); err != nil {
			t.Fatal(err)
		}
	}
	_, err = cards.CreateCard(ctx, f.aliceBook, "c3.vcf", cardOfSize("c3", 200))
	wantQuotaRefusal(t, "third card in an address book limited to two", err, "address book holds 2 objects")

	// Collections: alice has one calendar and one address book.
	if _, err := cals.CreateCalendar(ctx, qAlice, "second", nil); err != nil {
		t.Fatalf("second calendar: %v", err)
	}
	_, err = cals.CreateCalendar(ctx, qAlice, "third", nil)
	wantQuotaRefusal(t, "third calendar", err, "Delete one before creating another")
	secondBook, err := cards.CreateAddressBook(ctx, qAlice, "second", nil)
	if err != nil {
		t.Fatalf("second address book: %v", err)
	}
	_, err = cards.CreateAddressBook(ctx, qAlice, "third", nil)
	wantQuotaRefusal(t, "third address book", err, "2 address books")
	// A calendar shared with bob is not one of bob's: he has one of his
	// own and may create a second.
	if _, err := cals.CreateCalendar(ctx, qBob, "second", nil); err != nil {
		t.Errorf("bob's second own calendar (he also has a shared one): %v", err)
	}

	// Deleting a collection makes room for another.
	if err := cards.DeleteAddressBook(ctx, secondBook); err != nil {
		t.Fatal(err)
	}
	if _, err := cards.CreateAddressBook(ctx, qAlice, "third", nil); err != nil {
		t.Errorf("address book after deleting one: %v", err)
	}
	seconds, err := cals.CalendarsForUser(ctx, qAlice)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range seconds {
		if c.URI == "second" {
			if err := cals.DeleteCalendar(ctx, c.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := cals.CreateCalendar(ctx, qAlice, "third", nil); err != nil {
		t.Errorf("calendar after deleting one: %v", err)
	}
	if n := countWhere(t, f.db, `calendarinstances WHERE principaluri = 'principals/alice' AND access = 1`); n != 2 {
		t.Errorf("alice owns %d calendars, want 2", n)
	}
}

func countWhere(t *testing.T, db *sql.DB, from string) (n int) {
	t.Helper()
	if err := db.QueryRow(`SELECT count(*) FROM ` + from).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// A write the server makes on its own account (an invitation delivered
// into a calendar) is stored for a user at their limit, and counts toward
// what their own next write is held to.
func TestExemptWriteIsStoredAndCounted(t *testing.T) {
	f := quotaDB(t, "calserver_quota_exempt")
	cals, _, e, _ := f.backends(quota.Limits{MaxUserBytes: 1000, MaxCollectionObjects: 1})
	ctx := t.Context()
	if _, err := cals.CreateCalendarObject(ctx, f.aliceCal, "own.ics", eventOfSize("own", 1000)); err != nil {
		t.Fatal(err)
	}
	if _, err := cals.CreateCalendarObject(ctx, f.aliceCal, "more.ics", eventOfSize("more", 200)); err == nil {
		t.Fatal("alice's own create at her limit was admitted")
	}

	delivery := quota.Exempt(ctx)
	if _, err := cals.CreateCalendarObject(delivery, f.aliceCal, "invite.ics", eventOfSize("invite", 400)); err != nil {
		t.Fatalf("delivery to a full account: %v", err)
	}
	if _, err := cals.UpdateCalendarObject(delivery, f.aliceCal, "invite.ics", eventOfSize("invite", 450)); err != nil {
		t.Fatalf("delivered update growing a full account's object: %v", err)
	}
	if u, err := e.Usage(ctx, qAlice); err != nil || u.Bytes != 1450 || u.Objects != 2 {
		t.Errorf("remembered usage after the delivery = %+v, %v; want 1450 bytes in 2 objects", u, err)
	}
	if u := usageOf(t, f.db, qAlice); u.Bytes != 1450 {
		t.Errorf("stored usage after the delivery = %d, want 1450", u.Bytes)
	}
	// Alice has to get under 1000 herself before she can add anything.
	if err := cals.DeleteCalendarObject(ctx, f.aliceCal, "invite.ics"); err != nil {
		t.Fatal(err)
	}
	if _, err := cals.UpdateCalendarObject(ctx, f.aliceCal, "own.ics", eventOfSize("own", 1001)); err == nil {
		t.Error("alice's growing update at her limit was admitted")
	}
}

// The scheduling inbox keeps the newest max_inbox_items of a user: a
// delivery past the cap drops the oldest, and nobody else's.
func TestInboxIsCapped(t *testing.T) {
	f := quotaDB(t, "calserver_quota_inbox")
	cals, _, _, _ := f.backends(quota.Limits{MaxInboxItems: 3})
	ctx := t.Context()
	deliver := func(principal string, n int) {
		t.Helper()
		if err := cals.CreateSchedulingObject(ctx, principal, fmt.Sprintf("m%02d.ics", n), eventOfSize("m", 300)); err != nil {
			t.Fatal(err)
		}
	}
	inbox := func(principal string) string {
		t.Helper()
		rows, err := f.db.Query(`SELECT uri FROM schedulingobjects WHERE principaluri = $1 ORDER BY id`, principal)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var uris []string
		for rows.Next() {
			var uri string
			if err := rows.Scan(&uri); err != nil {
				t.Fatal(err)
			}
			uris = append(uris, uri)
		}
		return strings.Join(uris, " ")
	}

	deliver(qBob, 0)
	for n := 1; n <= 3; n++ {
		deliver(qAlice, n)
	}
	if got := inbox(qAlice); got != "m01.ics m02.ics m03.ics" {
		t.Fatalf("inbox at the cap = %q", got)
	}
	deliver(qAlice, 4)
	deliver(qAlice, 5)
	if got := inbox(qAlice); got != "m03.ics m04.ics m05.ics" {
		t.Errorf("inbox past the cap = %q, want the three newest", got)
	}
	if got := inbox(qBob); got != "m00.ics" {
		t.Errorf("bob's inbox = %q after deliveries to alice, want it untouched", got)
	}

	// 0 keeps everything.
	uncapped, _, _, _ := f.backends(quota.Limits{})
	for n := 6; n <= 12; n++ {
		if err := uncapped.CreateSchedulingObject(ctx, qAlice, fmt.Sprintf("m%02d.ics", n), eventOfSize("m", 300)); err != nil {
			t.Fatal(err)
		}
	}
	if n := countWhere(t, f.db, `schedulingobjects WHERE principaluri = 'principals/alice'`); n != 10 {
		t.Errorf("uncapped inbox holds %d items, want 10", n)
	}
	// Inbox items never count toward the storage quota.
	if u := usageOf(t, f.db, qAlice); u.Bytes != 0 {
		t.Errorf("alice's usage with a full inbox = %d bytes, want 0", u.Bytes)
	}
}

// An update decides on its quota without a second connection: the size it
// replaces is only known inside its transaction, and asking the database
// from in there is how a pool deadlocks under load. With a pool of one
// connection any query made inside the transaction would hang.
func TestQuotaUpdateNeedsNoSecondConnection(t *testing.T) {
	f := quotaDB(t, "calserver_quota_oneconn")
	cals, cards, _, clock := f.backends(quota.Limits{MaxUserBytes: 1000})
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	if _, err := cals.CreateCalendarObject(ctx, f.aliceCal, "e.ics", eventOfSize("e", 600)); err != nil {
		t.Fatal(err)
	}
	if _, err := cards.CreateCard(ctx, f.aliceBook, "c.vcf", cardOfSize("c", 300)); err != nil {
		t.Fatal(err)
	}
	f.db.SetMaxOpenConns(1)
	defer f.db.SetMaxOpenConns(0)

	// Admitted, refused, and refused on a figure old enough to be summed
	// again first: none may query from inside the transaction.
	if _, err := cals.UpdateCalendarObject(ctx, f.aliceCal, "e.ics", eventOfSize("e", 700)); err != nil {
		t.Fatalf("growing update within the limit: %v", err)
	}
	if _, err := cals.UpdateCalendarObject(ctx, f.aliceCal, "e.ics", eventOfSize("e", 701)); !quota.IsExceeded(err) {
		t.Fatalf("growing update past the limit = %v, want a quota refusal", err)
	}
	clock.Advance(10 * time.Second)
	if _, err := cards.UpdateCard(ctx, f.aliceBook, "c.vcf", cardOfSize("c", 301)); !quota.IsExceeded(err) {
		t.Fatalf("growing card update past the limit = %v, want a quota refusal", err)
	}
	clock.Advance(2 * time.Minute) // everything remembered has expired
	if _, err := cards.UpdateCard(ctx, f.aliceBook, "c.vcf", cardOfSize("c", 250)); err != nil {
		t.Fatalf("shrinking card update: %v", err)
	}
}

// The usage sum is served by the existing indexes: it reaches a user's
// collections by principal and their objects by collection, and never
// reads either object table from end to end. The timing is logged for a
// user with tens of thousands of objects (go test -v -run TestUsageQueryPlan).
func TestUsageQueryPlan(t *testing.T) {
	f := quotaDB(t, "calserver_quota_plan")
	// 500 other accounts with 40 events and 40 cards each, so that the
	// tables are far larger than the one user asked about, then alice with
	// 30,000 events over three calendars and 20,000 cards. Payloads are a
	// realistic 600 to 900 bytes, kept in the row as real ones are.
	mustExec(t, f.db, `
INSERT INTO principals (uri, email) SELECT 'principals/u' || g, 'u' || g || '@example.org' FROM generate_series(1, 500) g;
INSERT INTO calendars (synctoken, components) SELECT 1, 'VEVENT' FROM generate_series(1, 502);
INSERT INTO calendarinstances (calendarid, principaluri, access, uri)
  SELECT id, 'principals/u' || row_number() OVER (ORDER BY id), 1, 'default'
    FROM (SELECT id FROM calendars ORDER BY id DESC LIMIT 500) c;
INSERT INTO calendarinstances (calendarid, principaluri, access, uri)
  SELECT id, 'principals/alice', 1, 'extra' || id
    FROM (SELECT id FROM calendars ORDER BY id OFFSET 2 LIMIT 2) c;
INSERT INTO addressbooks (principaluri, uri, synctoken) SELECT 'principals/u' || g, 'contacts', 1 FROM generate_series(1, 500) g;
INSERT INTO calendarobjects (calendarid, uri, calendardata, lastmodified, etag, size, componenttype, uid)
  SELECT ci.calendarid, 'n' || g || '.ics', convert_to(repeat('x', 600 + g % 300), 'UTF8'), 0, 'e', 600 + g % 300, 'VEVENT', 'n' || g
    FROM calendarinstances ci, generate_series(1, 40) g WHERE ci.principaluri LIKE 'principals/u%';
INSERT INTO cards (addressbookid, uri, carddata, lastmodified, etag, size)
  SELECT ab.id, 'n' || g || '.vcf', convert_to(repeat('x', 300 + g % 300), 'UTF8'), 0, 'e', 300 + g % 300
    FROM addressbooks ab, generate_series(1, 40) g WHERE ab.principaluri LIKE 'principals/u%';
INSERT INTO calendarobjects (calendarid, uri, calendardata, lastmodified, etag, size, componenttype, uid)
  SELECT ci.calendarid, 'a' || g || '.ics', convert_to(repeat('x', 600 + g % 300), 'UTF8'), 0, 'e', 600 + g % 300, 'VEVENT', 'a' || g
    FROM calendarinstances ci, generate_series(1, 10000) g WHERE ci.principaluri = 'principals/alice' AND ci.access = 1;
INSERT INTO cards (addressbookid, uri, carddata, lastmodified, etag, size)
  SELECT ab.id, 'a' || g || '.vcf', convert_to(repeat('x', 300 + g % 300), 'UTF8'), 0, 'e', 300 + g % 300
    FROM addressbooks ab, generate_series(1, 20000) g WHERE ab.principaluri = 'principals/alice';
ANALYZE;`)

	u := usageOf(t, f.db, qAlice)
	if u.Objects != 50000 || u.Calendars != 3 || u.AddressBooks != 1 {
		t.Fatalf("alice = %d objects in %d calendars and %d address books, want 50000 in 3 and 1", u.Objects, u.Calendars, u.AddressBooks)
	}

	rows, err := f.db.Query(`EXPLAIN (ANALYZE, BUFFERS) `+storage.UsageQueryForTest, qAlice)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan strings.Builder
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		plan.WriteString(line + "\n")
	}
	t.Logf("usage query for a user with 30,000 events and 20,000 cards, among 40,000 other objects:\n%s", plan.String())
	for _, table := range []string{"calendarobjects", "cards", "calendarinstances", "addressbooks"} {
		if strings.Contains(plan.String(), "Seq Scan on "+table+" ") {
			t.Errorf("the usage query reads %s from end to end:\n%s", table, plan.String())
		}
	}

	// And for an ordinary account.
	rows2, err := f.db.Query(`EXPLAIN (ANALYZE, BUFFERS) `+storage.UsageQueryForTest, "principals/u250")
	if err != nil {
		t.Fatal(err)
	}
	defer rows2.Close()
	plan.Reset()
	for rows2.Next() {
		var line string
		if err := rows2.Scan(&line); err != nil {
			t.Fatal(err)
		}
		plan.WriteString(line + "\n")
	}
	t.Logf("usage query for a user with 40 events and 40 cards:\n%s", plan.String())
	if strings.Contains(plan.String(), "Seq Scan on calendarobjects") || strings.Contains(plan.String(), "Seq Scan on cards") {
		t.Errorf("the usage query of a small account reads an object table from end to end:\n%s", plan.String())
	}

	// The two lookups migration 0008 added indexes for.
	for what, query := range map[string]string{
		"owner of a calendar":  `SELECT principaluri FROM calendarinstances WHERE calendarid = 3 AND access = 1`,
		"trimming of an inbox": `SELECT id FROM schedulingobjects WHERE principaluri = 'principals/alice' ORDER BY id DESC OFFSET 500`,
	} {
		// The fixture's tables are small enough to read whole, so the
		// planner is told not to: what is asked is whether an index exists
		// that serves the lookup.
		tx, err := f.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(`SET LOCAL enable_seqscan = off`); err != nil {
			t.Fatal(err)
		}
		lines, err := tx.Query(`EXPLAIN ` + query)
		if err != nil {
			t.Fatal(err)
		}
		plan.Reset()
		for lines.Next() {
			var line string
			if err := lines.Scan(&line); err != nil {
				t.Fatal(err)
			}
			plan.WriteString(line + "\n")
		}
		lines.Close()
		_ = tx.Rollback()
		if !strings.Contains(plan.String(), "Index") || strings.Contains(plan.String(), "Seq Scan") {
			t.Errorf("%s has no index to use:\n%s", what, plan.String())
		}
	}
}

// A user who already owns more collections than the limit allows (they
// were created before it) can do everything but add another: write into
// them, delete them. Only once they are under the limit may they create
// one again.
func TestGrandfatheredAccountOverCollectionCount(t *testing.T) {
	f := quotaDB(t, "calserver_quota_overcount")
	mustExec(t, f.db, `
INSERT INTO calendars (synctoken, components) VALUES (1, 'VEVENT'), (1, 'VEVENT');
INSERT INTO calendarinstances (calendarid, principaluri, access, uri)
  SELECT id, 'principals/alice', 1, 'extra' || id FROM calendars ORDER BY id DESC LIMIT 2;
INSERT INTO addressbooks (principaluri, uri, synctoken) VALUES
  ('principals/alice', 'extra1', 1), ('principals/alice', 'extra2', 1);`)
	cals, cards, _, _ := f.backends(quota.Limits{MaxCalendars: 2, MaxAddressBooks: 2}) // alice has three of each
	ctx := t.Context()

	_, err := cals.CreateCalendar(ctx, qAlice, "fourth", nil)
	wantQuotaRefusal(t, "fourth calendar of a user over the limit", err, "3 calendars")
	_, err = cards.CreateAddressBook(ctx, qAlice, "fourth", nil)
	wantQuotaRefusal(t, "fourth address book of a user over the limit", err, "3 address books")

	if _, err := cals.CreateCalendarObject(ctx, f.aliceCal, "e.ics", eventOfSize("e", 300)); err != nil {
		t.Errorf("writing an event while over the calendar count: %v", err)
	}
	if _, err := cards.CreateCard(ctx, f.aliceBook, "c.vcf", cardOfSize("c", 300)); err != nil {
		t.Errorf("writing a card while over the address book count: %v", err)
	}

	// Down to the limit: still no new one. Under it: one.
	owned, err := cals.CalendarsForUser(ctx, qAlice)
	if err != nil {
		t.Fatal(err)
	}
	var extras []caldav.CalendarID
	for _, c := range owned {
		if strings.HasPrefix(c.URI, "extra") {
			extras = append(extras, c.ID)
		}
	}
	if len(extras) != 2 {
		t.Fatalf("fixture: %d extra calendars", len(extras))
	}
	if err := cals.DeleteCalendar(ctx, extras[0]); err != nil {
		t.Fatal(err)
	}
	_, err = cals.CreateCalendar(ctx, qAlice, "fourth", nil)
	wantQuotaRefusal(t, "new calendar at the limit", err, "2 calendars")
	if err := cals.DeleteCalendar(ctx, extras[1]); err != nil {
		t.Fatal(err)
	}
	if _, err := cals.CreateCalendar(ctx, qAlice, "fourth", nil); err != nil {
		t.Errorf("new calendar once under the limit: %v", err)
	}
}
