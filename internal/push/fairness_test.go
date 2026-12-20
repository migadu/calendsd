package push

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/migadu/calendsd/internal/storage"
)

// subscribeTo creates a calendar of principal with one object and n
// subscriptions on it, to endpoints prefix0, prefix1, …; it returns the
// collection's dispatch key.
func subscribeTo(t *testing.T, backend *storage.CalDAV, store *Store, principal, name string, n int, prefix string) string {
	t.Helper()
	id, err := backend.CreateCalendar(t.Context(), principal, name, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := backend.CreateCalendarObject(t.Context(), id, "e.ics", []byte(sampleICS)); err != nil {
		t.Fatal(err)
	}
	user := principal[len("principals/"):]
	for i := range n {
		if _, err := store.Upsert(Subscription{
			Token: fmt.Sprintf("tok-%s-%s-%d", user, name, i), Kind: "calendar", CollectionID: id.Calendar,
			CollectionPath: "calendars/" + user + "/" + name, PrincipalURI: principal,
			PushResource: fmt.Sprintf("%s%d", prefix, i), P256dh: "PUB", AuthSecret: "AUTH",
		}, 0, time.Now().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	return "calendar:" + id.Calendar
}

// prefixStaller blocks every endpoint under stall until its context ends.
type prefixStaller struct {
	stall string
	mu    sync.Mutex
	done  map[string]time.Time
}

func (s *prefixStaller) Send(ctx context.Context, sub Subscription, _ string, _ []byte) (int, error) {
	if len(sub.PushResource) >= len(s.stall) && sub.PushResource[:len(s.stall)] == s.stall {
		<-ctx.Done()
		return 0, ctx.Err()
	}
	s.mu.Lock()
	s.done[sub.PushResource] = time.Now()
	s.mu.Unlock()
	return 201, nil
}

// One principal's subscriptions pointing at a tarpit hold at most
// defaultSendsPerPrincipal of the shared slots. Before, twenty of them held all
// eight for the send timeout, and every other user's push waited
// (review-2026-12 A1).
func TestOnePrincipalCannotHoldEverySendSlot(t *testing.T) {
	db := openScratchDB(t, "calserver_push_fair")
	backend := &storage.CalDAV{DB: db}
	store := &Store{DB: db}
	tarpit := subscribeTo(t, backend, store, "principals/mallory", "tarpit", 20, "https://tarpit.example/")
	other := subscribeTo(t, backend, store, "principals/alice", "cal", 1, "https://push.example/")

	sender := &prefixStaller{stall: "https://tarpit.example/", done: map[string]time.Time{}}
	const stallFor = 2 * time.Second
	w := &Worker{cfg: Config{TopicSecret: "s"}, store: store, sender: sender,
		checker: okChecker{}, log: slog.Default(), sendTimeout: stallFor}
	started := time.Now()
	w.dispatchAsync(context.Background(), tarpit)
	time.Sleep(100 * time.Millisecond) // the tarpit's sends take their slots
	w.dispatchAsync(context.Background(), other)

	for time.Since(started) < 3*stallFor {
		sender.mu.Lock()
		at, ok := sender.done["https://push.example/0"]
		sender.mu.Unlock()
		if ok {
			if took := at.Sub(started); took > stallFor/2 {
				t.Errorf("alice's push waited %v behind mallory's tarpit", took)
			}
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("alice's push was never sent")
}

// failingSender answers every send with status, or err, and counts them.
type failingSender struct {
	status int
	err    error
	mu     sync.Mutex
	sends  int
}

func (f *failingSender) Send(context.Context, Subscription, string, []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sends++
	return f.status, f.err
}

func (f *failingSender) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sends
}

// A subscription whose sends keep failing is deleted after defaultMaxSendFailures
// in a row over defaultFailingFor, and one refused or timed out is paused in
// between, longer each time; so is one answered 429 or 5xx, or an endpoint
// answering 503 just inside the send timeout holds every dispatch of its
// collection. Before, it was sent to on every change for ever
// (review-2026-12 A1). An outage of a few hours deletes nothing.
func TestFailingSubscriptionBacksOffAndIsDeleted(t *testing.T) {
	for name, tc := range map[string]struct {
		sender *failingSender
		paused bool
	}{
		"refused":     {&failingSender{status: 403}, true},
		"unreachable": {&failingSender{err: context.DeadlineExceeded}, true},
		"unavailable": {&failingSender{status: 503}, true},
	} {
		t.Run(name, func(t *testing.T) {
			db := openScratchDB(t, "calserver_push_backoff_"+name)
			backend := &storage.CalDAV{DB: db}
			store := &Store{DB: db}
			key := subscribeTo(t, backend, store, "principals/alice", "cal", 1, "https://broken.example/")
			clock := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
			w := &Worker{cfg: Config{TopicSecret: "s"}, store: store, sender: tc.sender,
				checker: okChecker{}, log: slog.Default(), now: func() time.Time { return clock }}
			ctx := context.Background()
			live := func() int {
				subs, err := store.AllLive()
				if err != nil {
					t.Fatal(err)
				}
				return len(subs)
			}

			w.dispatch(ctx, key)
			w.dispatch(ctx, key) // inside a pause, if any
			want := 2
			if tc.paused {
				want = 1
			}
			if n := tc.sender.count(); n != want {
				t.Fatalf("%d sends right after a failure, want %d", n, want)
			}
			// Many failures in a short while delete nothing.
			for range 2 * defaultMaxSendFailures {
				clock = clock.Add(failureBackoffMax / 10)
				w.dispatch(ctx, key)
			}
			if live() != 1 {
				t.Fatal("the subscription was deleted within hours")
			}
			for range defaultMaxSendFailures {
				clock = clock.Add(failureBackoffMax)
				w.dispatch(ctx, key)
			}
			if n := live(); n != 0 {
				t.Errorf("the subscription is left after failing for %v", clock.Sub(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)))
			}
		})
	}
}

// A send cut short by shutdown is not the endpoint's failure.
func TestShutdownIsNotASendFailure(t *testing.T) {
	db := openScratchDB(t, "calserver_push_shutdown")
	store := &Store{DB: db}
	key := subscribeTo(t, &storage.CalDAV{DB: db}, store, "principals/alice", "cal", 1, "https://slow.example/")
	sender := &prefixStaller{stall: "https://slow.example/", done: map[string]time.Time{}}
	w := &Worker{cfg: Config{TopicSecret: "s"}, store: store, sender: sender,
		checker: okChecker{}, log: slog.Default(), sendTimeout: time.Minute}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	w.dispatch(ctx, key)
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.health) != 0 {
		t.Errorf("a send cancelled by shutdown was counted as a failure: %v", w.health)
	}
}

// A subscription whose path now names another collection, as when a sharee
// who lost the share makes a calendar of their own at the same URI, is not
// sent to and is deleted. The path's read check alone passed it, and the
// sharee kept being told of the owner's calendar (review-2026-12 A5).
func TestSubscriptionToAReplacedCollectionIsDropped(t *testing.T) {
	db := openScratchDB(t, "calserver_push_replaced")
	store := &Store{DB: db}
	key := subscribeTo(t, &storage.CalDAV{DB: db}, store, "principals/alice", "cal", 1, "https://push.example/")
	sender := &failingSender{status: 201}
	w := &Worker{cfg: Config{TopicSecret: "s"}, store: store, sender: sender,
		checker: okChecker{}, log: slog.Default(),
		collectionAt: func(context.Context, string) (string, string, bool) { return "calendar", "999999", true }}
	w.dispatch(context.Background(), key)
	if n := sender.count(); n != 0 {
		t.Errorf("%d notifications sent for a collection the path no longer names", n)
	}
	if subs, _ := store.AllLive(); len(subs) != 0 {
		t.Errorf("%d subscriptions left", len(subs))
	}

	// One whose path names its collection still is sent to.
	key = subscribeTo(t, &storage.CalDAV{DB: db}, store, "principals/alice", "cal2", 1, "https://push.example/b")
	_, id, _ := strings.Cut(key, ":")
	w.collectionAt = func(context.Context, string) (string, string, bool) { return "calendar", id, true }
	w.dispatch(context.Background(), key)
	if n := sender.count(); n != 1 {
		t.Errorf("%d notifications for an unchanged collection, want 1", n)
	}
}

// The failure policy comes from the config ([push] drop_after_failures,
// drop_failing_after); zero keeps the defaults.
func TestFailurePolicyFromConfig(t *testing.T) {
	db := openScratchDB(t, "calserver_push_policy_cfg")
	store := &Store{DB: db}
	key := subscribeTo(t, &storage.CalDAV{DB: db}, store, "principals/alice", "cal", 1, "https://broken.example/")
	clock := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	w := &Worker{cfg: Config{TopicSecret: "s", MaxSendFailures: 2, FailingFor: time.Hour},
		store: store, sender: &failingSender{status: 503}, checker: okChecker{}, log: slog.Default(),
		now: func() time.Time { return clock }}
	for range 3 {
		w.dispatch(context.Background(), key)
		clock = clock.Add(time.Hour)
	}
	if subs, _ := store.AllLive(); len(subs) != 0 {
		t.Errorf("%d subscriptions left after 3 failures over 2 hours, with 2 over 1 hour configured", len(subs))
	}
}
