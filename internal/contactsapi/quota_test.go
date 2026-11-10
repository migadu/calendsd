package contactsapi_test

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/migadu/calendsd/internal/contactsapi"
	"github.com/migadu/calendsd/internal/quota"
	"github.com/migadu/calendsd/internal/storage"
)

// newQuotaEnv is newEnv with the API sharing an Enforcer over its database,
// the way server.Built.ContactsAPI wires it.
func newQuotaEnv(t *testing.T, dbName string, limits quota.Limits) *env {
	t.Helper()
	db := openScratchDB(t, dbName)
	users := &storage.Users{DB: db}
	tomb := func(ctx context.Context, p string) bool { ok, _ := users.IsDeleted(ctx, p); return ok }
	opts := contactsapi.Options{Quota: quota.New(limits, &storage.Quota{DB: db})}
	return &env{t: t, db: db, h: contactsapi.New(db, fakeAuth{}, tomb, opts), opts: opts}
}

// padded is a vCard whose NOTE makes it roughly size bytes.
func padded(uid string, size int) string {
	return "BEGIN:VCARD\r\nVERSION:3.0\r\nUID:" + uid + "\r\nFN:Person\r\nNOTE:" + strings.Repeat("x", size) + "\r\nEND:VCARD\r\n"
}

// The contacts API writes the rows CardDAV serves, and is held to the same
// quota: a create or a growing update past the user's total is a 507 that
// says which limit, an update that does not grow goes through, and a
// delete makes room.
func TestContactsAPIHeldToQuota(t *testing.T) {
	e := newQuotaEnv(t, "calserver_capi_quota", quota.Limits{MaxUserBytes: 3000})
	e.principal("alice@example.org")
	const alice = "alice@example.org"
	post := func(card string) resp {
		return e.do(alice, "POST", "/api/v1/contacts", map[string]string{"vcard": card})
	}

	var first, second contactJSON
	e.want(post(padded("c1", 1500)), 201).json(t, &first)
	e.want(post(padded("c2", 1000)), 201).json(t, &second)

	r := e.want(post(padded("c3", 1000)), http.StatusInsufficientStorage)
	var refusal struct {
		Error string `json:"error"`
	}
	r.json(t, &refusal)
	if !strings.Contains(refusal.Error, "3000 bytes") || !strings.Contains(refusal.Error, "Delete events or contacts") {
		t.Errorf("507 message = %q, want the limit and how to free space", refusal.Error)
	}
	if n := e.count(`cards`); n != 2 {
		t.Fatalf("%d cards stored after the refusal, want 2", n)
	}

	// Updates, with and without If-Match.
	e.want(e.do(alice, "PUT", path(first.ID), map[string]string{"vcard": padded("c1", 1500)}, "If-Match", first.ETag), 200)
	e.want(e.do(alice, "PUT", path(first.ID), map[string]string{"vcard": padded("c1", 2500)}), http.StatusInsufficientStorage)
	var current contactJSON
	e.want(e.do(alice, "GET", path(first.ID), nil), 200).json(t, &current)
	e.want(e.do(alice, "PUT", path(first.ID), map[string]string{"vcard": padded("c1", 2500)}, "If-Match", current.ETag), http.StatusInsufficientStorage)
	var after contactJSON
	e.want(e.do(alice, "GET", path(first.ID), nil), 200).json(t, &after)
	if after.ETag != current.ETag {
		t.Error("a refused update changed the card")
	}
	e.want(e.do(alice, "PUT", path(first.ID), map[string]string{"vcard": padded("c1", 500)}), 200)

	// Room freed by the shrink and by a delete.
	e.want(post(padded("c3", 900)), 201)
	e.want(post(padded("c4", 900)), http.StatusInsufficientStorage)
	e.want(e.do(alice, "DELETE", path(second.ID), nil), http.StatusNoContent)
	e.want(post(padded("c4", 900)), 201)

	// The first book a user gets is created through the same check.
	strict := newQuotaEnv(t, "calserver_capi_quota_books", quota.Limits{MaxAddressBooks: 1})
	strict.principal("bob@example.org")
	strict.principal("carol@example.org")
	cardDAV := &storage.CardDAV{DB: strict.db}
	for _, uri := range []string{"one", "two"} { // over the limit already, and no webmail book
		if _, err := cardDAV.CreateAddressBook(t.Context(), "principals/carol@example.org", uri, nil); err != nil {
			t.Fatal(err)
		}
	}
	strict.want(strict.do("bob@example.org", "POST", "/api/v1/contacts", map[string]string{"vcard": padded("b1", 100)}), 201)
	strict.want(strict.do("carol@example.org", "POST", "/api/v1/contacts", map[string]string{"vcard": padded("k1", 100)}), http.StatusInsufficientStorage)
}

// The size of one contact is the limit a DAV PUT has: over it is a 413,
// and a card that was larger before the limit can be saved again as long
// as it does not grow.
func TestContactsAPIContactSizeLimit(t *testing.T) {
	e := newQuotaEnv(t, "calserver_capi_size", quota.Limits{MaxContactBytes: 2000})
	e.principal("alice@example.org")
	const alice = "alice@example.org"

	e.want(e.do(alice, "POST", "/api/v1/contacts", map[string]string{"vcard": padded("ok", 1500)}), 201)
	r := e.want(e.do(alice, "POST", "/api/v1/contacts", map[string]string{"vcard": padded("big", 2500)}), http.StatusRequestEntityTooLarge)
	if !strings.Contains(string(r.body), "2000 bytes") {
		t.Errorf("413 body = %s, want the limit", r.body)
	}

	// A 6000-byte card from before the limit.
	old := padded("old", 6000)
	bookID := e.bookID("principals/alice@example.org")
	if _, err := e.db.Exec(`INSERT INTO cards (addressbookid, uri, carddata, lastmodified, etag, size)
		VALUES ($1, 'old.vcf', $2::bytea, 0, md5($2::bytea), $3)`, bookID, []byte(old), len(old)); err != nil {
		t.Fatal(err)
	}
	id := e.idOf("old.vcf")
	e.want(e.do(alice, "PUT", path(id), map[string]string{"vcard": old}), 200)
	e.want(e.do(alice, "PUT", path(id), map[string]string{"vcard": padded("old", 4000)}), 200)
	e.want(e.do(alice, "PUT", path(id), map[string]string{"vcard": padded("old", 4500)}), http.StatusRequestEntityTooLarge)
	// And an ordinary card cannot grow past it.
	e.want(e.do(alice, "PUT", path(e.idOf("ok.vcf")), map[string]string{"vcard": padded("ok", 2500)}), http.StatusRequestEntityTooLarge)

	// Without a configured Enforcer the default applies: 1 MiB, which the
	// API's own 2 MiB body cap leaves reachable.
	plain := newEnv(t, "calserver_capi_size_default", contactsapi.Options{})
	plain.principal("alice@example.org")
	plain.want(plain.do(alice, "POST", "/api/v1/contacts", map[string]string{"vcard": padded("fits", 900_000)}), 201)
	plain.want(plain.do(alice, "POST", "/api/v1/contacts", map[string]string{"vcard": padded("over", 1_100_000)}), http.StatusRequestEntityTooLarge)
}

func (e *env) count(table string) (n int) {
	e.t.Helper()
	if err := e.db.QueryRow(`SELECT count(*) FROM ` + table).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func (e *env) bookID(principal string) (id int64) {
	e.t.Helper()
	if err := e.db.QueryRow(`SELECT id FROM addressbooks WHERE principaluri = $1`, principal).Scan(&id); err != nil {
		e.t.Fatal(err)
	}
	return id
}
