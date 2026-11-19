package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// The reads behind the account API (docs/design/ACCOUNT-API-PLAN.md §3). An
// account is a user principal, 'principals/<username>'; the calendar-proxy
// sub-principals below it are not accounts.

// Account is one account as the account API reports it. The tombstone fields
// are zero unless Deleted.
type Account struct {
	Username   string
	Principal  string
	Deleted    bool
	DeletedAt  time.Time
	PurgeAfter time.Time
	Reason     string
}

// AccountDetail is an Account with what it owns.
type AccountDetail struct {
	Account
	// Exists is false when there is neither a principal nor a tombstone.
	// A tombstone without a principal counts as existing, deleted: it still
	// blocks the name, and a restore is what clears it.
	Exists       bool
	Calendars    int
	AddressBooks int
}

// AccountStatus reports whether username has an account, whether it is
// soft-deleted, and how many calendars and address books it owns. An unknown
// username is not an error: Exists is false.
func (w *AdminWrites) AccountStatus(ctx context.Context, username string) (*AccountDetail, error) {
	if username == "" || strings.ContainsAny(username, "/\n") {
		return nil, fmt.Errorf("invalid username %q: %w", username, ErrInvalidUsername)
	}
	principal := "principals/" + username
	d := &AccountDetail{Account: Account{Username: username, Principal: principal}}
	var hasPrincipal bool
	var deletedAt, purgeAfter sql.NullTime
	var reason sql.NullString
	err := w.DB.QueryRowContext(ctx, `
SELECT EXISTS (SELECT 1 FROM principals WHERE uri = $1),
       (SELECT count(*) FROM calendarinstances WHERE principaluri = $1 AND access = 1),
       (SELECT count(*) FROM addressbooks WHERE principaluri = $1),
       d.deleted_at, d.purge_after, d.reason
  FROM (SELECT 1) one
  LEFT JOIN deleted_principals d ON d.principal = $1`, principal).
		Scan(&hasPrincipal, &d.Calendars, &d.AddressBooks, &deletedAt, &purgeAfter, &reason)
	if err != nil {
		return nil, err
	}
	d.Deleted = purgeAfter.Valid
	d.DeletedAt, d.PurgeAfter, d.Reason = deletedAt.Time, purgeAfter.Time, reason.String
	d.Exists = hasPrincipal || d.Deleted
	return d, nil
}

// AccountFilter narrows Accounts. The zero value lists every account.
type AccountFilter struct {
	// Status is "active", "deleted", or "" for both.
	Status string
	// Domain, when set, keeps the accounts whose email is in that domain.
	// It is matched against principals.email, the column the
	// principals_email_domain index covers, not against the username: an
	// account without an email, or with one in another domain, is not
	// listed under its login's domain. Provisioned accounts have email =
	// username.
	Domain string
	// After, when set, keeps the accounts whose username sorts after it:
	// the last one of the previous page. Unlike an offset it stays in
	// place when accounts leave the listing between two pages, as they do
	// under a caller that soft-deletes what it lists.
	After string
}

// ErrInvalidFilter is returned (wrapped) for an AccountFilter.Status that is
// not one of the three accepted values.
var ErrInvalidFilter = errors.New("invalid filter")

// Accounts lists accounts by username, limit of them from offset on, and
// returns the number the filter matches in all (with After: the number still
// to come, this page included).
func (w *AdminWrites) Accounts(ctx context.Context, f AccountFilter, limit, offset int) ([]Account, int, error) {
	// A tombstone whose principal is gone still blocks its name, and
	// AccountStatus reports it as existing and deleted, so the listing shows
	// it too: hence the full join.
	var where []string
	var args []any
	switch f.Status {
	case "":
	case "active":
		where = append(where, `d.principal IS NULL`)
	case "deleted":
		where = append(where, `d.principal IS NOT NULL`)
	default:
		return nil, 0, fmt.Errorf("status %q: %w", f.Status, ErrInvalidFilter)
	}
	if f.Domain != "" {
		args = append(args, strings.ToLower(f.Domain))
		where = append(where, fmt.Sprintf(`lower(split_part(p.email, '@', -1)) = $%d`, len(args)))
	}
	if f.After != "" {
		args = append(args, "principals/"+f.After)
		where = append(where, fmt.Sprintf(`coalesce(p.uri, d.principal) > $%d`, len(args)))
	}
	from := `
  FROM (SELECT uri, email FROM principals
         WHERE uri LIKE 'principals/%' AND uri NOT LIKE 'principals/%/%') p
  FULL JOIN deleted_principals d ON d.principal = p.uri`
	if len(where) > 0 {
		from += `
 WHERE ` + strings.Join(where, " AND ")
	}

	var total int
	if err := w.DB.QueryRowContext(ctx, `SELECT count(*)`+from, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	args = append(args, limit, offset)
	// from holds LIKE patterns, so it stays out of the format string.
	rows, err := w.DB.QueryContext(ctx, `
SELECT coalesce(p.uri, d.principal), d.deleted_at, d.purge_after, d.reason`+from+
		fmt.Sprintf(` ORDER BY 1 LIMIT $%d OFFSET $%d`, len(args)-1, len(args)), args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []Account
	for rows.Next() {
		var a Account
		var deletedAt, purgeAfter sql.NullTime
		var reason sql.NullString
		if err := rows.Scan(&a.Principal, &deletedAt, &purgeAfter, &reason); err != nil {
			return nil, 0, err
		}
		a.Username = strings.TrimPrefix(a.Principal, "principals/")
		a.Deleted = purgeAfter.Valid
		a.DeletedAt, a.PurgeAfter, a.Reason = deletedAt.Time, purgeAfter.Time, reason.String
		out = append(out, a)
	}
	return out, total, rows.Err()
}

// Ping reports whether the database answers, for the account API's health
// endpoint.
func (w *AdminWrites) Ping(ctx context.Context) error { return w.DB.PingContext(ctx) }
