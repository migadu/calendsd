package storage

import (
	"context"
	"database/sql"

	"github.com/migadu/calendsd/internal/caldav/ical"
)

// RefreshOccurrencesResult counts what RefreshOccurrences did.
type RefreshOccurrencesResult struct {
	// Scanned is the number of calendar objects read.
	Scanned int `json:"scanned"`
	// Stale is the number whose stored occurrence bounds differed from the
	// ones computed now; Updated, those of them rewritten (none on a dry
	// run, and not one that changed while it was being looked at).
	Stale   int `json:"stale"`
	Updated int `json:"updated"`
	// Unparseable is the number whose calendar data no longer parses; they
	// are left as they are (calctl doctor reports them).
	Unparseable int `json:"unparseable"`
}

// RefreshOccurrences recomputes the firstoccurence/lastoccurence columns of
// every calendar object from its data and rewrites those that differ. The
// time-range prefilter relies on them, and objects stored before a fix to
// how they are computed (review-2026-12 C3, C4) keep their old bounds until
// they are rewritten: a series whose override came first is missing from
// every query outside that one occurrence.
//
// Objects are read in id order, batch at a time, so the run holds no long
// transaction and can be repeated. Each update is conditional on the row's
// ETag, so an object written meanwhile, which got fresh bounds on that
// write, is left alone. The content is unchanged, so no sync token moves.
func (q *AdminQueries) RefreshOccurrences(ctx context.Context, dryRun bool, batch int) (RefreshOccurrencesResult, error) {
	var res RefreshOccurrencesResult
	if batch <= 0 {
		batch = 500
	}
	type stale struct {
		id          int64
		etag        string
		first, last *int64
	}
	var after int64
	for {
		rows, err := q.DB.QueryContext(ctx, `
SELECT id, coalesce(etag, ''), firstoccurence, lastoccurence, calendardata
  FROM calendarobjects WHERE id > $1 ORDER BY id LIMIT $2`, after, batch)
		if err != nil {
			return res, err
		}
		var found []stale
		n := 0
		for rows.Next() {
			var (
				id          int64
				etag        string
				first, last sql.NullInt64
				data        []byte
			)
			if err := rows.Scan(&id, &etag, &first, &last, &data); err != nil {
				rows.Close()
				return res, err
			}
			n++
			after = id
			res.Scanned++
			den, err := ical.Denormalize(data)
			if err != nil {
				res.Unparseable++
				continue
			}
			wantFirst, wantLast := occurrenceBound(den.FirstOccurrence), occurrenceBound(den.LastOccurrence)
			if !equalNullableInt64(nullableInt64(first), wantFirst) || !equalNullableInt64(nullableInt64(last), wantLast) {
				found = append(found, stale{id, etag, wantFirst, wantLast})
			}
		}
		if err := rows.Close(); err != nil {
			return res, err
		}
		if err := rows.Err(); err != nil {
			return res, err
		}
		res.Stale += len(found)
		if !dryRun {
			for _, s := range found {
				r, err := q.DB.ExecContext(ctx,
					`UPDATE calendarobjects SET firstoccurence = $1, lastoccurence = $2 WHERE id = $3 AND coalesce(etag, '') = $4`,
					s.first, s.last, s.id, s.etag)
				if err != nil {
					return res, err
				}
				if changed, _ := r.RowsAffected(); changed > 0 {
					res.Updated++
				}
			}
		}
		if n < batch {
			return res, nil
		}
	}
}

func nullableInt64(v sql.NullInt64) *int64 {
	if !v.Valid {
		return nil
	}
	return &v.Int64
}
