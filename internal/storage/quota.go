// Storage quotas: the usage sum, the override rows (quota_overrides,
// internal/schema/migrations/0008_quota.sql) and what the write paths in
// this package share to apply them.

package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/migadu/calendsd/internal/acl"
	"github.com/migadu/calendsd/internal/dav"
	"github.com/migadu/calendsd/internal/quota"
)

// Quota reads usage and quota overrides. It is the quota.Store behind the
// server's Enforcer, and what calctl and the admin panel set overrides
// through.
type Quota struct {
	DB *sql.DB
}

var _ quota.Store = (*Quota)(nil)

// usageQuery sums a principal's own collections, one row per collection so
// that the same pass yields the object count of each (the per-collection
// limit) and the number of collections, empty ones included. A calendar
// counts for the principal holding its access = 1 instance, the owner; an
// instance of somebody else's calendar does not.
//
// Each half walks calendarinstances_principaluri_calendarid (or
// addressbooks_ukey) to the principal's collections and then the objects of
// each through calendarobjects_ukey (cards_ukey), whose leading column is
// the collection. size is not in those indexes, so every object costs a
// heap fetch; the payload itself is not read. Nothing is read from end to
// end (TestUsageQueryPlan).
//
// Measured on a development machine (PostgreSQL 16, data in memory): 0.06
// ms for an account of 80 objects; for one of 50,000 objects (30,000
// events, 20,000 cards) 15 ms when its rows lie together and 65 ms when
// they are scattered through tables ten times its size, one heap page per
// row. The Enforcer runs it at most once a minute per principal and
// process, so the large accounts, of which there are a handful, cost a
// fraction of a percent of one core. An index on (calendarid) INCLUDE
// (size) would make it index-only; it is not worth a second index on the
// largest table until those numbers hurt.
const usageQuery = `
SELECT 0, ci.calendarid, count(o.id), coalesce(sum(o.size), 0)
  FROM calendarinstances ci
  LEFT JOIN calendarobjects o ON o.calendarid = ci.calendarid
 WHERE ci.principaluri = $1 AND ci.access = 1
 GROUP BY ci.calendarid
UNION ALL
SELECT 1, ab.id, count(c.id), coalesce(sum(c.size), 0)
  FROM addressbooks ab
  LEFT JOIN cards c ON c.addressbookid = ab.id
 WHERE ab.principaluri = $1
 GROUP BY ab.id`

// Usage implements quota.Store.
func (q *Quota) Usage(ctx context.Context, principalURI string) (quota.Usage, error) {
	return usageOf(ctx, q.DB, principalURI)
}

// usageOf is Usage on the pool or on a transaction: the import asks inside
// its own.
func usageOf(ctx context.Context, db queryer, principalURI string) (quota.Usage, error) {
	u := quota.Usage{PerCollection: map[quota.Collection]int64{}}
	rows, err := db.QueryContext(ctx, usageQuery, principalURI)
	if err != nil {
		return u, err
	}
	defer rows.Close()
	for rows.Next() {
		var kind int
		var id string
		var objects, bytes int64
		if err := rows.Scan(&kind, &id, &objects, &bytes); err != nil {
			return u, err
		}
		c := quota.Collection{Kind: quota.Calendars, ID: id}
		if kind == 1 {
			c.Kind = quota.Contacts
			u.AddressBooks++
		} else {
			u.Calendars++
		}
		u.PerCollection[c] = objects
		u.Objects += objects
		u.Bytes += bytes
	}
	return u, rows.Err()
}

// Owner implements quota.Store: the principal a collection's objects count
// toward.
func (q *Quota) Owner(ctx context.Context, c quota.Collection) (string, error) {
	query := `SELECT principaluri FROM calendarinstances WHERE calendarid = $1 AND access = 1`
	if c.Kind == quota.Contacts {
		query = `SELECT principaluri FROM addressbooks WHERE id = $1`
	}
	var owner sql.NullString
	err := q.DB.QueryRowContext(ctx, query, c.ID).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return owner.String, err
}

// Override implements quota.Store: the principal's own row, else the row of
// their email domain. A domain row is a limit for each of the domain's
// users, not a pool they share. A principal without an email address has no
// domain, and only its own row can apply.
func (q *Quota) Override(ctx context.Context, principalURI string) (quota.Limit, bool, error) {
	return overrideOf(ctx, q.DB, principalURI)
}

func overrideOf(ctx context.Context, db queryer, principalURI string) (quota.Limit, bool, error) {
	var email sql.NullString
	err := db.QueryRowContext(ctx, `SELECT email FROM principals WHERE uri = $1`, principalURI).Scan(&email)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return quota.Limit{}, false, err
	}
	// The user row sorts first, so it wins when both exist.
	var scope string
	var maxBytes int64
	err = db.QueryRowContext(ctx, `
SELECT scope, max_bytes FROM quota_overrides
 WHERE (scope = 'user' AND name = $1) OR (scope = 'domain' AND name = $2 AND $2 <> '')
 ORDER BY scope DESC LIMIT 1`, principalURI, acl.EmailDomain(email.String)).Scan(&scope, &maxBytes)
	if errors.Is(err, sql.ErrNoRows) {
		return quota.Limit{}, false, nil
	}
	if err != nil {
		return quota.Limit{}, false, err
	}
	source := quota.FromDomain
	if scope == "user" {
		source = quota.FromUser
	}
	return quota.Limit{MaxBytes: maxBytes, Source: source}, true, nil
}

// The two scopes of an override row.
const (
	QuotaScopeUser   = "user"
	QuotaScopeDomain = "domain"
)

// QuotaOverride is one quota_overrides row.
type QuotaOverride struct {
	Scope     string    `json:"scope"`
	Name      string    `json:"name"`
	MaxBytes  int64     `json:"maxBytes"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// overrideName puts name in the form the table stores it in: a domain is
// lower-cased, the way acl.EmailDomain yields it; a principal URI is kept.
func overrideName(scope, name string) (string, error) {
	switch scope {
	case QuotaScopeUser:
		if !strings.HasPrefix(name, "principals/") || name == "principals/" {
			return "", fmt.Errorf("%q is not a principal URI", name)
		}
		return name, nil
	case QuotaScopeDomain:
		name = strings.ToLower(strings.TrimSpace(name))
		if name == "" || strings.ContainsAny(name, "@/ ") {
			return "", fmt.Errorf("%q is not an email domain", name)
		}
		return name, nil
	}
	return "", fmt.Errorf("unknown quota scope %q", scope)
}

// SetOverride sets the limit of a user (name: their principal URI) or of
// every user of a domain (name: the domain). maxBytes zero means unlimited.
// A user override names an existing principal, or a typo would sit in the
// table doing nothing; a domain needs no account to exist yet.
func (q *Quota) SetOverride(ctx context.Context, scope, name string, maxBytes int64) error {
	if maxBytes < 0 {
		return errors.New("a quota must not be negative (0 means unlimited)")
	}
	name, err := overrideName(scope, name)
	if err != nil {
		return err
	}
	if scope == QuotaScopeUser {
		var exists bool
		if err := q.DB.QueryRowContext(ctx,
			`SELECT EXISTS (SELECT 1 FROM principals WHERE uri = $1)`, name).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("%w: %s", ErrNoPrincipal, name)
		}
	}
	_, err = q.DB.ExecContext(ctx, `
INSERT INTO quota_overrides (scope, name, max_bytes) VALUES ($1, $2, $3)
ON CONFLICT (scope, name) DO UPDATE SET max_bytes = $3, updated_at = now()`, scope, name, maxBytes)
	return err
}

// UnsetOverride removes an override and reports whether there was one.
func (q *Quota) UnsetOverride(ctx context.Context, scope, name string) (bool, error) {
	name, err := overrideName(scope, name)
	if err != nil {
		return false, err
	}
	res, err := q.DB.ExecContext(ctx, `DELETE FROM quota_overrides WHERE scope = $1 AND name = $2`, scope, name)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// RemoveOverrideRow deletes the row stored under exactly this scope and name
// and reports whether there was one. UnsetOverride puts the name in its
// canonical form first, which is right for a name somebody types; this is
// for a row picked from a listing, so that a row written in another form can
// be removed as well, and never a different row than the one picked.
func (q *Quota) RemoveOverrideRow(ctx context.Context, scope, name string) (bool, error) {
	res, err := q.DB.ExecContext(ctx, `DELETE FROM quota_overrides WHERE scope = $1 AND name = $2`, scope, name)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// Overrides lists every override row, domains first.
func (q *Quota) Overrides(ctx context.Context) ([]QuotaOverride, error) {
	rows, err := q.DB.QueryContext(ctx,
		`SELECT scope, name, max_bytes, updated_at FROM quota_overrides ORDER BY scope, name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []QuotaOverride
	for rows.Next() {
		var o QuotaOverride
		if err := rows.Scan(&o.Scope, &o.Name, &o.MaxBytes, &o.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// QuotaReport is one principal's usage against their limit, as calctl and
// the admin panel show it.
type QuotaReport struct {
	Principal    string `json:"principal"`
	UsedBytes    int64  `json:"usedBytes"`
	Objects      int64  `json:"objects"`
	Calendars    int    `json:"calendars"`
	AddressBooks int    `json:"addressBooks"`
	// LimitBytes is the limit on the total; meaningless when Unlimited.
	LimitBytes     int64 `json:"limitBytes"`
	Unlimited      bool  `json:"unlimited"`
	AvailableBytes int64 `json:"availableBytes"`
	// LimitSource says where the limit comes from: "user override",
	// "domain override" or "default".
	LimitSource string `json:"limitSource"`
}

// Report reads principalURI's usage and the limit that applies to them,
// straight from the database: an operator asking wants the figures as they
// are now, not as a server remembered them. limits supplies the default
// total. ErrNoPrincipal when there is no such principal.
func (q *Quota) Report(ctx context.Context, limits quota.Limits, principalURI string) (*QuotaReport, error) {
	var exists bool
	if err := q.DB.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM principals WHERE uri = $1)`, principalURI).Scan(&exists); err != nil {
		return nil, err
	}
	if !exists {
		return nil, fmt.Errorf("%w: %s", ErrNoPrincipal, principalURI)
	}
	usage, err := q.Usage(ctx, principalURI)
	if err != nil {
		return nil, err
	}
	limit, found, err := q.Override(ctx, principalURI)
	if err != nil {
		return nil, err
	}
	if !found {
		limit = quota.Limit{MaxBytes: limits.MaxUserBytes, Source: quota.FromDefault}
	}
	return &QuotaReport{
		Principal:      principalURI,
		UsedBytes:      usage.Bytes,
		Objects:        usage.Objects,
		Calendars:      usage.Calendars,
		AddressBooks:   usage.AddressBooks,
		LimitBytes:     limit.MaxBytes,
		Unlimited:      limit.Unlimited(),
		AvailableBytes: limit.Available(usage.Bytes),
		LimitSource:    limit.Source.String(),
	}, nil
}

// QuotaUser is one row of the largest-users listing.
type QuotaUser struct {
	Principal string `json:"principal"`
	Bytes     int64  `json:"bytes"`
	Objects   int64  `json:"objects"`
}

// Top lists the n principals storing the most, largest first. It reads
// every object row of the database once, which is fine for an operator's
// occasional question and nothing a request path may call.
func (q *Quota) Top(ctx context.Context, n int) ([]QuotaUser, error) {
	rows, err := q.DB.QueryContext(ctx, `
SELECT principaluri, sum(bytes)::bigint AS bytes, sum(objects)::bigint
  FROM (SELECT ci.principaluri, sum(o.size) AS bytes, count(*) AS objects
          FROM calendarinstances ci
          JOIN calendarobjects o ON o.calendarid = ci.calendarid
         WHERE ci.access = 1
         GROUP BY ci.principaluri
        UNION ALL
        SELECT ab.principaluri, sum(c.size), count(*)
          FROM addressbooks ab
          JOIN cards c ON c.addressbookid = ab.id
         GROUP BY ab.principaluri) per_kind
 WHERE principaluri IS NOT NULL
 GROUP BY principaluri
 ORDER BY bytes DESC, principaluri
 LIMIT $1`, n)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []QuotaUser
	for rows.Next() {
		var u QuotaUser
		if err := rows.Scan(&u.Principal, &u.Bytes, &u.Objects); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// transferOf returns the MOVE the request behind ctx is carrying out, as
// the DAV layer recorded it (see quota.Transfer); the zero value otherwise.
func transferOf(ctx context.Context) quota.Transfer {
	if v, ok := dav.RequestValue(ctx, quota.TransferKey{}); ok {
		if t, ok := v.(quota.Transfer); ok {
			return t
		}
	}
	return quota.Transfer{}
}
