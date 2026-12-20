package storage

import (
	"context"
	"crypto/md5"
	"database/sql"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/migadu/calendsd/internal/carddav"
	"github.com/migadu/calendsd/internal/dav"
	davxml "github.com/migadu/calendsd/internal/dav/xml"
	"github.com/migadu/calendsd/internal/metrics"
	"github.com/migadu/calendsd/internal/quota"
)

// CardDAV is the address book backend over the sabre schema.
type CardDAV struct {
	DB *sql.DB
	// Metrics times changes_for_addressbook, the one expensive named
	// operation here. A nil Set records nothing.
	Metrics *metrics.Set
	// Quota admits the writes that add to what a user stores; see
	// CalDAV.Quota.
	Quota *quota.Enforcer
}

// addressBookOf names an address book to the quota code.
func addressBookOf(id string) quota.Collection {
	return quota.Collection{Kind: quota.Contacts, ID: id}
}

var _ carddav.Backend = (*CardDAV)(nil)

func (b *CardDAV) AddressBooksForUser(ctx context.Context, principalURI string) ([]carddav.AddressBookInfo, error) {
	rows, err := b.DB.QueryContext(ctx,
		`SELECT id, uri, displayname, description, synctoken FROM addressbooks WHERE principaluri = $1`,
		principalURI)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []carddav.AddressBookInfo
	for rows.Next() {
		var id, synctoken int64
		var uri string
		var displayname, description sql.NullString
		if err := rows.Scan(&id, &uri, &displayname, &description, &synctoken); err != nil {
			return nil, err
		}
		info := carddav.AddressBookInfo{
			ID: strconv.FormatInt(id, 10), URI: uri, PrincipalURI: principalURI,
			Props: map[xml.Name]any{},
		}
		token := strconv.FormatInt(synctoken, 10)
		// An address book's getctag is the bare synctoken, as sabre/dav
		// served it, unlike CalDAV which prefixes it with the sync-URL.
		info.Props[xml.Name{Space: davxml.NSCalendarServer, Local: "getctag"}] = token
		info.SyncToken = token
		if displayname.Valid && displayname.String != "" {
			info.Props[xml.Name{Space: davxml.NSDav, Local: "displayname"}] = displayname.String
		}
		if description.Valid && description.String != "" {
			info.Props[xml.Name{Space: carddav.NSCardDAV, Local: "addressbook-description"}] = description.String
		}
		out = append(out, info)
	}
	return out, rows.Err()
}

func (b *CardDAV) CreateAddressBook(ctx context.Context, principalURI, uri string, props map[xml.Name]any) (string, error) {
	displayname := stringProp(props, xml.Name{Space: davxml.NSDav, Local: "displayname"})
	description := stringProp(props, xml.Name{Space: carddav.NSCardDAV, Local: "addressbook-description"})
	admitted, err := b.Quota.AddCollection(ctx, quota.Contacts, principalURI)
	if err != nil {
		return "", err
	}
	var id int64
	err = b.DB.QueryRowContext(ctx, `
INSERT INTO addressbooks (principaluri, uri, displayname, description, synctoken)
VALUES ($1, $2, $3, $4, 1) RETURNING id`,
		principalURI, uri, displayname, description).Scan(&id)
	admitted.Done(err == nil)
	if err != nil {
		return "", err
	}
	b.Quota.CollectionCreated(addressBookOf(strconv.FormatInt(id, 10)), principalURI)
	return strconv.FormatInt(id, 10), nil
}

func stringProp(props map[xml.Name]any, name xml.Name) any {
	if v, ok := props[name].(string); ok {
		return v
	}
	return nil
}

func (b *CardDAV) DeleteAddressBook(ctx context.Context, id string) error {
	err := withTx(ctx, b.DB, func(tx *sql.Tx) error {
		return deleteAddressBookRows(ctx, tx, id)
	})
	if err == nil {
		b.Quota.ForgetOwnerOf(addressBookOf(id))
	}
	return err
}

// deleteAddressBookRows removes an address book with its cards and change
// log. Shared by DeleteAddressBook and AdminWrites.DeleteUserCascade so the
// two delete paths cannot drift.
func deleteAddressBookRows(ctx context.Context, tx *sql.Tx, id string) error {
	// The book's row first, as every writer of its cards locks it
	// (lockCollection), so no card can be added behind the delete. A book
	// already gone may still have left rows behind; they go all the same.
	if err := lockCollection(ctx, tx, addressBookLog, id, true); err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	for _, q := range []string{
		`DELETE FROM cards WHERE addressbookid = $1`,
		`DELETE FROM addressbookchanges WHERE addressbookid = $1`,
		// push_subscriptions has no foreign key; as for a calendar, the
		// book's go with it (review-2026-12 P7).
		`DELETE FROM push_subscriptions WHERE collection_kind = 'addressbook' AND collection_id = $1::text`,
		`DELETE FROM addressbooks WHERE id = $1`,
	} {
		if _, err := tx.ExecContext(ctx, q, id); err != nil {
			return err
		}
	}
	return nil
}

// propertyMapAB maps address book properties to columns.
var abPropertyColumns = map[xml.Name]string{
	{Space: davxml.NSDav, Local: "displayname"}:                  "displayname",
	{Space: carddav.NSCardDAV, Local: "addressbook-description"}: "description",
}

func (b *CardDAV) UpdateAddressBook(ctx context.Context, id string, pp *dav.PropPatch) {
	var supported []xml.Name
	for name := range abPropertyColumns {
		supported = append(supported, name)
	}
	pp.Handle(supported, func(values map[xml.Name]any) (map[xml.Name]int, bool) {
		var assignments []string
		var args []any
		for name, value := range values {
			col, ok := abPropertyColumns[name]
			if !ok {
				continue
			}
			args = append(args, toNullString(value))
			assignments = append(assignments, col+" = $"+strconv.Itoa(len(args)))
		}
		if len(assignments) == 0 {
			return nil, true
		}
		args = append(args, id)
		err := withTx(ctx, b.DB, func(tx *sql.Tx) error {
			if err := affectedOne(tx.ExecContext(ctx,
				"UPDATE addressbooks SET "+strings.Join(assignments, ", ")+" WHERE id = $"+strconv.Itoa(len(args)),
				args...)); err != nil {
				return err
			}
			return recordChange(ctx, tx, addressBookLog, id, "", 2)
		})
		return nil, err == nil
	})
}

// cardColumns surfaces a legacy row's NULL etag as the md5 of its data, like
// objectColumns and the contacts API's cardETagExpr.
const cardColumns = `uri, carddata, coalesce(etag, md5(carddata)), size`

func (b *CardDAV) Cards(ctx context.Context, addressBookID string) ([]carddav.CardInfo, error) {
	rows, err := b.DB.QueryContext(ctx, `SELECT `+cardColumns+` FROM cards WHERE addressbookid = $1`, addressBookID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []carddav.CardInfo
	for rows.Next() {
		c, err := scanCard(rows, addressBookID)
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, rows.Err()
}

func (b *CardDAV) Card(ctx context.Context, addressBookID, uri string) (*carddav.CardInfo, error) {
	c, err := scanCard(b.DB.QueryRowContext(ctx,
		`SELECT `+cardColumns+` FROM cards WHERE addressbookid = $1 AND uri = $2`, addressBookID, uri),
		addressBookID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return c, err
}

func scanCard(row rowScanner, addressBookID string) (*carddav.CardInfo, error) {
	var uri string
	var etag sql.NullString
	var size sql.NullInt64
	var data []byte
	if err := row.Scan(&uri, &data, &etag, &size); err != nil {
		return nil, err
	}
	return &carddav.CardInfo{
		URI: uri, AddressBookID: addressBookID, CardData: data,
		ETag: `"` + etag.String + `"`, Size: size.Int64,
	}, nil
}

func (b *CardDAV) CreateCard(ctx context.Context, addressBookID, uri string, data []byte) (string, error) {
	etag := cardETag(data)
	admitted, err := b.Quota.AddObject(ctx, addressBookOf(addressBookID), int64(len(data)), transferOf(ctx))
	if err != nil {
		return "", err
	}
	err = withTx(ctx, b.DB, func(tx *sql.Tx) error {
		if err := lockCollection(ctx, tx, addressBookLog, addressBookID, false); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
INSERT INTO cards (addressbookid, uri, carddata, lastmodified, etag, size)
VALUES ($1, $2, $3, extract(epoch from now())::int, $4, $5)`,
			addressBookID, uri, data, etag, len(data)); err != nil {
			return err
		}
		return recordChange(ctx, tx, addressBookLog, addressBookID, uri, 1)
	})
	admitted.Done(err == nil)
	if err != nil {
		return "", err
	}
	return `"` + etag + `"`, nil
}

// updateCard is the UPDATE both update paths run; see updateObject for why
// the size being replaced comes back from it.
const updateCard = `
UPDATE cards c SET carddata = $1, lastmodified = extract(epoch from now())::int, etag = $2, size = $3
  FROM (SELECT id, size FROM cards WHERE addressbookid = $4 AND uri = $5%s FOR UPDATE) old
 WHERE c.id = old.id
RETURNING old.size`

// updateCardRow replaces a card and records the change, unless the update
// would take its owner's total past their quota, in which case nothing
// changes. matched is false, with no error, when no row matched.
func (b *CardDAV) updateCardRow(ctx context.Context, addressBookID, uri string, data []byte, etag, match string, extra ...any) (matched bool, err error) {
	book := addressBookOf(addressBookID)
	if err := b.Quota.PrepareResize(ctx, book, int64(len(data))); err != nil {
		return false, err
	}
	var admitted *quota.Reservation
	err = withTx(ctx, b.DB, func(tx *sql.Tx) error {
		if err := lockCollection(ctx, tx, addressBookLog, addressBookID, false); err != nil {
			return err
		}
		args := append([]any{data, etag, len(data), addressBookID, uri}, extra...)
		var oldSize int64
		err := tx.QueryRowContext(ctx, fmt.Sprintf(updateCard, match), args...).Scan(&oldSize)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if admitted, err = b.Quota.ResizeObject(ctx, book, oldSize, int64(len(data))); err != nil {
			return err
		}
		matched = true
		return recordChange(ctx, tx, addressBookLog, addressBookID, uri, 2)
	})
	admitted.Done(err == nil)
	return matched && err == nil, err
}

func (b *CardDAV) UpdateCard(ctx context.Context, addressBookID, uri string, data []byte) (string, error) {
	etag := cardETag(data)
	matched, err := b.updateCardRow(ctx, addressBookID, uri, data, etag, "")
	if err != nil {
		return "", err
	}
	if !matched {
		// A vanished card is ErrNotFound, with no change row.
		return "", ErrNotFound
	}
	return `"` + etag + `"`, nil
}

// UpdateCardIfMatch is UpdateCard with the precondition in the UPDATE itself:
// the row is rewritten only if its stored etag still equals expected (the bare
// md5, as the column holds it — or, for a legacy row with a NULL etag, the md5
// of its data, the same value the API's reads surface), so a write that lost a
// race with a DAV client is refused atomically rather than by a
// read-compare-write that is not. It returns the new quoted etag and
// matched=true on success; matched=false with no write and no change row when
// the card is missing or its etag moved. An empty expected never matches.
// Backs the API's If-Match (docs/webmail-contacts.md § The API).
func (b *CardDAV) UpdateCardIfMatch(ctx context.Context, addressBookID, uri string, data []byte, expected string) (string, bool, error) {
	if expected == "" {
		return "", false, nil
	}
	etag := cardETag(data)
	matched, err := b.updateCardRow(ctx, addressBookID, uri, data, etag,
		" AND coalesce(etag, md5(carddata)) = $6", expected)
	if err != nil || !matched {
		return "", false, err
	}
	return `"` + etag + `"`, true, nil
}

// DeleteAllCards removes every card in one address book, with a change-log
// row per card so a synced client learns of each deletion, in one
// transaction of four statements regardless of how many cards there are —
// not two per card, which for the 20,782-card book would be 40k round trips
// under the book's row lock. Each change row gets its own synctoken, as
// recordChange would give it, and the token moves past the last: a sync
// REPORT with a limit resumes from one past the last change it returned, so
// rows sharing a token would be skipped once a limit split them.
// Returns how many were removed. The book itself stays.
func (b *CardDAV) DeleteAllCards(ctx context.Context, addressBookID string) (int, error) {
	n := 0
	err := withTx(ctx, b.DB, func(tx *sql.Tx) error {
		var token int64
		if err := tx.QueryRowContext(ctx,
			`SELECT synctoken FROM addressbooks WHERE id = $1 FOR UPDATE`, addressBookID).Scan(&token); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `
WITH gone AS (DELETE FROM cards WHERE addressbookid = $1 RETURNING id, uri)
INSERT INTO addressbookchanges (uri, synctoken, addressbookid, operation)
SELECT uri, $2 + row_number() OVER (ORDER BY id) - 1, $1, 3 FROM gone`, addressBookID, token)
		if err != nil {
			return err
		}
		deleted, err := res.RowsAffected()
		if err != nil {
			return err
		}
		n = int(deleted)
		if n == 0 {
			return nil // nothing changed: leave the token and the listeners alone
		}
		if _, err := tx.ExecContext(ctx, `UPDATE addressbooks SET synctoken = $1 WHERE id = $2`, token+deleted, addressBookID); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `SELECT pg_notify('dav_push', $1)`, "addressbook:"+addressBookID)
		return err
	})
	if err != nil {
		return 0, err
	}
	b.Quota.ForgetOwnerOf(addressBookOf(addressBookID))
	return n, nil
}

// DeleteCard removes the card and takes its size out of the owner's
// remembered usage, so the room is there for their next write.
func (b *CardDAV) DeleteCard(ctx context.Context, addressBookID, uri string) error {
	var size int64
	err := withTx(ctx, b.DB, func(tx *sql.Tx) error {
		if err := lockCollection(ctx, tx, addressBookLog, addressBookID, false); err != nil {
			return err
		}
		err := tx.QueryRowContext(ctx,
			`DELETE FROM cards WHERE addressbookid = $1 AND uri = $2 RETURNING size`,
			addressBookID, uri).Scan(&size)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		return recordChange(ctx, tx, addressBookLog, addressBookID, uri, 3)
	})
	if err == nil {
		b.Quota.RemoveObject(addressBookOf(addressBookID), size)
	}
	return err
}

func cardETag(data []byte) string {
	sum := md5.Sum(data)
	return hex.EncodeToString(sum[:])
}
