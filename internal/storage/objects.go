// Calendar object CRUD over the sabre calendarobjects table.

package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/migadu/calendsd/internal/caldav"
	"github.com/migadu/calendsd/internal/caldav/ical"
	"github.com/migadu/calendsd/internal/quota"
)

// objectColumns surfaces a legacy row's NULL etag as the md5 of its data, the
// value a write would have stored, so no client ever sees an empty etag.
const objectColumns = `id, uri, lastmodified, coalesce(etag, md5(calendardata)), calendardata, size, componenttype`

// metaColumns is objectColumns without the payload: a listing that serves
// getetag and getcontentlength never reads the TOASTed data. The etag needs
// no md5 fallback since migration 0004 filled every NULL in; the NULL stands
// in the payload's position so scanObject reads both shapes.
const metaColumns = `id, uri, lastmodified, etag, NULL::bytea, size, componenttype`

// rowScanner is what *sql.Row and *sql.Rows have in common.
type rowScanner interface {
	Scan(dest ...any) error
}

func (b *CalDAV) CalendarObjects(ctx context.Context, id caldav.CalendarID) ([]caldav.ObjectInfo, error) {
	defer b.Metrics.DBOpTimer("calendar_objects")()
	return b.listObjects(ctx, id, objectColumns)
}

// CalendarObjectsMeta lists a calendar's objects with CalendarData left nil.
// Implements caldav.MetaLister, for the Depth:1 listing that only compares
// etags (docs/slow-queries.md, item 3).
func (b *CalDAV) CalendarObjectsMeta(ctx context.Context, id caldav.CalendarID) ([]caldav.ObjectInfo, error) {
	defer b.Metrics.DBOpTimer("calendar_objects_meta")()
	return b.listObjects(ctx, id, metaColumns)
}

func (b *CalDAV) listObjects(ctx context.Context, id caldav.CalendarID, columns string) ([]caldav.ObjectInfo, error) {
	return b.scanObjects(ctx, id, `SELECT `+columns+` FROM calendarobjects WHERE calendarid = $1`, id.Calendar)
}

// CalendarObjectsByURI fetches the named objects of a calendar in one query,
// served by calendarobjects_ukey. Implements caldav.BatchFetcher
// (docs/slow-queries.md, item 4).
func (b *CalDAV) CalendarObjectsByURI(ctx context.Context, id caldav.CalendarID, uris []string) ([]caldav.ObjectInfo, error) {
	if len(uris) == 0 {
		return nil, nil
	}
	defer b.Metrics.DBOpTimer("calendar_objects_by_uri")()
	return b.scanObjects(ctx, id,
		`SELECT `+objectColumns+` FROM calendarobjects WHERE calendarid = $1 AND uri = ANY($2)`,
		id.Calendar, uris)
}

var _ caldav.MetaFetcher = (*CalDAV)(nil)

// CalendarObjectsMetaByURI is CalendarObjectsByURI with CalendarData left
// nil. Implements caldav.MetaFetcher: a multiget naming objects of a
// calendar the requester may not read learns which of them exist without
// their payloads being read.
func (b *CalDAV) CalendarObjectsMetaByURI(ctx context.Context, id caldav.CalendarID, uris []string) ([]caldav.ObjectInfo, error) {
	if len(uris) == 0 {
		return nil, nil
	}
	defer b.Metrics.DBOpTimer("calendar_objects_meta_by_uri")()
	return b.scanObjects(ctx, id,
		`SELECT `+metaColumns+` FROM calendarobjects WHERE calendarid = $1 AND uri = ANY($2)`,
		id.Calendar, uris)
}

func (b *CalDAV) scanObjects(ctx context.Context, id caldav.CalendarID, query string, args ...any) ([]caldav.ObjectInfo, error) {
	rows, err := b.DB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []caldav.ObjectInfo
	for rows.Next() {
		obj, err := scanObject(rows, id)
		if err != nil {
			return nil, err
		}
		out = append(out, *obj)
	}
	return out, rows.Err()
}

// floatingSlack is the widest UTC offset, by which the time-range
// prefilter widens a query window (see CalendarQuery).
const floatingSlack = 14 * time.Hour

// CalendarQuery prefilters candidate objects in SQL by component type and the
// denormalized firstoccurence/lastoccurence bounds. The occurrence filters are
// NULL-safe so objects without computed bounds are never wrongly excluded —
// the caller's validator refines.
func (b *CalDAV) CalendarQuery(ctx context.Context, id caldav.CalendarID, componentType string, start, end time.Time) ([]string, error) {
	defer b.Metrics.DBOpTimer("calendar_query")()
	q := `SELECT uri FROM calendarobjects WHERE calendarid = $1`
	args := []any{id.Calendar}
	if componentType != "" {
		args = append(args, componentType)
		q += fmt.Sprintf(" AND componenttype = $%d", len(args))
	}
	// The occurrence columns are int4 but a client's time-range can lie past
	// 2038; binding the bounds as bigint compares them instead of failing the
	// query with an int4 overflow.
	//
	// A first occurrence past the column's range is stored clamped to its
	// maximum (occurrenceBound), which is still below any window end past it,
	// so the row stays a candidate for every window that could hold it. A
	// last occurrence at or past ical.OpenEndedLastOccurrence is
	// open-ended (an infinite rule, or a clamped bound): it is a candidate
	// whatever the window start, and the validator decides.
	// The stored bounds read floating and all-day values as UTC (as sabre
	// does), but a floating time is in the calendar's zone (RFC 4791 §9.9),
	// up to 14 hours either side. The window is widened by that much so no
	// such object is dropped here; the validator decides (review-2026-12 C5).
	if !end.IsZero() {
		end = end.Add(floatingSlack)
	}
	if !start.IsZero() {
		start = start.Add(-floatingSlack)
	}
	if !end.IsZero() {
		args = append(args, end.Unix())
		q += fmt.Sprintf(" AND (firstoccurence IS NULL OR firstoccurence < $%d::bigint)", len(args))
	}
	if !start.IsZero() {
		args = append(args, start.Unix(), ical.OpenEndedLastOccurrence)
		q += fmt.Sprintf(" AND (lastoccurence IS NULL OR lastoccurence > $%d::bigint OR lastoccurence >= $%d::bigint)",
			len(args)-1, len(args))
	}
	rows, err := b.DB.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var uri string
		if err := rows.Scan(&uri); err != nil {
			return nil, err
		}
		out = append(out, uri)
	}
	return out, rows.Err()
}

func (b *CalDAV) CalendarObject(ctx context.Context, id caldav.CalendarID, objectURI string) (*caldav.ObjectInfo, error) {
	obj, err := scanObject(b.DB.QueryRowContext(ctx,
		`SELECT `+objectColumns+` FROM calendarobjects WHERE calendarid = $1 AND uri = $2`,
		id.Calendar, objectURI), id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return obj, err
}

func scanObject(row rowScanner, id caldav.CalendarID) (*caldav.ObjectInfo, error) {
	var (
		rowID, lastmodified, size sql.NullInt64
		uri, componenttype        sql.NullString
		etag                      sql.NullString
		data                      []byte
	)
	if err := row.Scan(&rowID, &uri, &lastmodified, &etag, &data, &size, &componenttype); err != nil {
		return nil, err
	}
	return &caldav.ObjectInfo{
		URI:          uri.String,
		CalendarID:   id,
		CalendarData: data,
		ETag:         `"` + etag.String + `"`,
		Size:         size.Int64,
		Component:    componenttype.String,
	}, nil
}

// occurrenceBound fits a denormalized occurrence bound into the int4
// firstoccurence/lastoccurence columns. Unix time passes the column's
// maximum on 19 January 2038, and binding a larger value fails the whole
// write with an overflow error, so an event after that date could not be
// stored at all. The bound is clamped to the maximum instead; CalendarQuery
// reads a clamped value as open-ended, so the object is still found. The
// column itself stays int4: widening it would rewrite the table under a lock.
func occurrenceBound(v *int64) *int64 {
	if v == nil || *v <= math.MaxInt32 {
		return v
	}
	clamped := int64(math.MaxInt32)
	return &clamped
}

// calendarOf names a calendar to the quota code.
func calendarOf(id caldav.CalendarID) quota.Collection {
	return quota.Collection{Kind: quota.Calendars, ID: id.Calendar}
}

// CreateCalendarObject inserts the object and records the change in one
// transaction (see docs/design/PLAN.md §5). The object is admitted against
// its owner's quota first and counted from then on, so a second create
// arriving before this one commits is already held to it.
func (b *CalDAV) CreateCalendarObject(ctx context.Context, id caldav.CalendarID, objectURI string, data []byte) (string, error) {
	defer b.Metrics.DBOpTimer("create_object")()
	d, err := ical.Denormalize(data)
	if err != nil {
		return "", err
	}
	admitted, err := b.Quota.AddObject(ctx, calendarOf(id), d.Size, transferOf(ctx))
	if err != nil {
		return "", err
	}
	err = withTx(ctx, b.DB, func(tx *sql.Tx) error {
		if err := lockCalendarForUID(ctx, tx, id.Calendar, objectURI, d.UID, false); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
INSERT INTO calendarobjects
       (calendarid, uri, calendardata, lastmodified, etag, size, componenttype, firstoccurence, lastoccurence, uid)
VALUES ($1, $2, $3, extract(epoch from now())::int, $4, $5, $6, $7, $8, $9)`,
			id.Calendar, objectURI, data, d.ETag, d.Size, d.ComponentType,
			occurrenceBound(d.FirstOccurrence), occurrenceBound(d.LastOccurrence), d.UID); err != nil {
			return err
		}
		return recordChange(ctx, tx, calendarLog, id.Calendar, objectURI, 1)
	})
	admitted.Done(err == nil)
	if err != nil {
		return "", err
	}
	return `"` + d.ETag + `"`, nil
}

// lockCalendarForUID locks the calendar (lockCollection) and then refuses
// a write that would give uid to a second object of it: the
// no-uid-conflict precondition the CalDAV layer checks before the write,
// checked again where no concurrent create can slip in between (review
// P8). Two PUTs of one UID under different names, or two deliveries of
// one invitation, both passed the earlier check and both were stored.
//
// The exceptions are the CalDAV layer's: an object that already has uid
// may keep it, so a calendar holding duplicates from before the rule can
// still be edited.
//
// update says the write replaces the object at objectURI: it conflicts only
// if that object exists (a missing one is the update's own error to
// report) and does not have uid already.
func lockCalendarForUID(ctx context.Context, tx *sql.Tx, calendarID, objectURI, uid string, update bool) error {
	if err := lockCollection(ctx, tx, calendarLog, calendarID, false); err != nil {
		return err
	}
	if uid == "" {
		return nil
	}
	self := `NOT EXISTS (SELECT 1 FROM calendarobjects WHERE calendarid = $1 AND uri = $3)`
	if update {
		self = `EXISTS (SELECT 1 FROM calendarobjects WHERE calendarid = $1 AND uri = $3 AND uid IS DISTINCT FROM $2)`
	}
	var taken bool
	if err := tx.QueryRowContext(ctx, `
SELECT EXISTS (SELECT 1 FROM calendarobjects WHERE calendarid = $1 AND uid = $2 AND uri <> $3) AND `+self,
		calendarID, uid, objectURI).Scan(&taken); err != nil {
		return err
	}
	if taken {
		return caldav.UIDConflictError()
	}
	return nil
}

// updateObject is the UPDATE both update paths run. The subquery locks the
// row and hands back the size being replaced, which the quota decision
// needs and which is only exact when read by the statement that replaces
// it; match narrows it further (the If-Match form).
const updateObject = `
UPDATE calendarobjects o
   SET calendardata = $1, lastmodified = extract(epoch from now())::int,
       etag = $2, size = $3, componenttype = $4,
       firstoccurence = $5, lastoccurence = $6, uid = $7
  FROM (SELECT id, size FROM calendarobjects WHERE calendarid = $8 AND uri = $9%s FOR UPDATE) old
 WHERE o.id = old.id
RETURNING old.size`

// updateCalendarObject replaces an object and records the change, unless
// the update would take its owner's total past their quota, in which case
// the transaction is rolled back and nothing changes. missing is returned
// when no row matched.
func (b *CalDAV) updateCalendarObject(ctx context.Context, id caldav.CalendarID, objectURI string, data []byte, d *ical.Denormalized, match string, missing error, extra ...any) error {
	if err := b.Quota.PrepareResize(ctx, calendarOf(id), d.Size); err != nil {
		return err
	}
	var admitted *quota.Reservation
	err := withTx(ctx, b.DB, func(tx *sql.Tx) error {
		if err := lockCalendarForUID(ctx, tx, id.Calendar, objectURI, d.UID, true); err != nil {
			return err
		}
		args := append([]any{data, d.ETag, d.Size, d.ComponentType,
			occurrenceBound(d.FirstOccurrence), occurrenceBound(d.LastOccurrence),
			d.UID, id.Calendar, objectURI}, extra...)
		var oldSize int64
		err := tx.QueryRowContext(ctx, fmt.Sprintf(updateObject, match), args...).Scan(&oldSize)
		if errors.Is(err, sql.ErrNoRows) {
			return missing
		}
		if err != nil {
			return err
		}
		if admitted, err = b.Quota.ResizeObject(ctx, calendarOf(id), oldSize, d.Size); err != nil {
			return err
		}
		return recordChange(ctx, tx, calendarLog, id.Calendar, objectURI, 2)
	})
	admitted.Done(err == nil)
	return err
}

func (b *CalDAV) UpdateCalendarObject(ctx context.Context, id caldav.CalendarID, objectURI string, data []byte) (string, error) {
	defer b.Metrics.DBOpTimer("update_object")()
	d, err := ical.Denormalize(data)
	if err != nil {
		return "", err
	}
	// A vanished object is ErrNotFound, with no change row: logging a
	// modify for a uri that no longer exists would tell sync clients to
	// fetch something that 404s.
	if err := b.updateCalendarObject(ctx, id, objectURI, data, d, "", ErrNotFound); err != nil {
		return "", err
	}
	return `"` + d.ETag + `"`, nil
}

// UpdateCalendarObjectIfMatch is UpdateCalendarObject with the ETag check
// folded into the UPDATE's predicate (caldav.ConditionalUpdater), so a
// concurrent writer between the caller's read and this write is detected
// instead of overwritten. expectedETag is the quoted form as served.
func (b *CalDAV) UpdateCalendarObjectIfMatch(ctx context.Context, id caldav.CalendarID, objectURI string, data []byte, expectedETag string) (string, error) {
	defer b.Metrics.DBOpTimer("update_object")()
	d, err := ical.Denormalize(data)
	if err != nil {
		return "", err
	}
	if err := b.updateCalendarObject(ctx, id, objectURI, data, d, " AND etag = $10",
		caldav.ErrETagMismatch, strings.Trim(expectedETag, `"`)); err != nil {
		return "", err
	}
	return `"` + d.ETag + `"`, nil
}

// DeleteCalendarObject removes the object and takes its size out of the
// owner's remembered usage, so the room is there for their next write.
func (b *CalDAV) DeleteCalendarObject(ctx context.Context, id caldav.CalendarID, objectURI string) error {
	var size int64
	err := withTx(ctx, b.DB, func(tx *sql.Tx) error {
		if err := lockCollection(ctx, tx, calendarLog, id.Calendar, false); err != nil {
			return err
		}
		err := tx.QueryRowContext(ctx,
			`DELETE FROM calendarobjects WHERE calendarid = $1 AND uri = $2 RETURNING size`,
			id.Calendar, objectURI).Scan(&size)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		return recordChange(ctx, tx, calendarLog, id.Calendar, objectURI, 3)
	})
	if err == nil {
		b.Quota.RemoveObject(calendarOf(id), size)
	}
	return err
}
