// Package storage implements the backends against the Postgres schema. The
// base tables come from sabre/dav's schema; calendsd has since extended it, so
// a sabre instance can no longer share the database. No DDL lives here: the
// schema is owned by the migrations in internal/schema.
package storage

import (
	"context"
	"database/sql"
	"encoding/xml"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/migadu/calendsd/internal/caldav"
	"github.com/migadu/calendsd/internal/dav"
	davxml "github.com/migadu/calendsd/internal/dav/xml"
	"github.com/migadu/calendsd/internal/metrics"
	"github.com/migadu/calendsd/internal/pgdial"
	"github.com/migadu/calendsd/internal/quota"
)

// syncTokenPrefix is the sync-token prefix sabre/dav used; the ctag/token
// format existing clients have stored.
const syncTokenPrefix = "http://sabre.io/ns/sync/"

// Pool bounds the database/sql connection pool. A zero field takes its
// DefaultPool value, so callers can override only the knobs they care about.
type Pool struct {
	// MaxOpen caps total connections. The database/sql default is unlimited,
	// which lets a load spike open arbitrarily many connections against a
	// shared Postgres and starve its other users — so we always set a bound.
	MaxOpen int
	// MaxIdle caps idle connections kept for reuse (database/sql default 2).
	MaxIdle int
	// ConnMaxLifetime retires a connection after this age, so the pool
	// recycles across Postgres failovers and connection poolers instead of
	// clinging to a dead endpoint. Zero (database/sql default) never retires.
	ConnMaxLifetime time.Duration
}

// DefaultPool is the conservative bound applied when a field is left zero.
// Sized to leave headroom under a shared Postgres's max_connections for the
// admin panel, calctl, and other services.
var DefaultPool = Pool{MaxOpen: 20, MaxIdle: 5, ConnMaxLifetime: 5 * time.Minute}

// Open connects to the shared Postgres database with DefaultPool bounds —
// fine for tests and short-lived CLIs. Long-running servers use OpenPool to
// tune the pool from config.
func Open(dsn string) (*sql.DB, error) {
	return OpenPool(dsn, Pool{})
}

// OpenPool connects and applies pool bounds, filling any zero field from
// DefaultPool so an unbounded pool can never reach the shared database. The
// DSN may list several hosts; see pgdial for the failover defaults applied.
func OpenPool(dsn string, pool Pool) (*sql.DB, error) {
	cfg, err := pgdial.Config(dsn)
	if err != nil {
		return nil, err
	}
	db := stdlib.OpenDB(*cfg)
	if pool.MaxOpen <= 0 {
		pool.MaxOpen = DefaultPool.MaxOpen
	}
	if pool.MaxIdle <= 0 {
		pool.MaxIdle = DefaultPool.MaxIdle
	}
	if pool.ConnMaxLifetime <= 0 {
		pool.ConnMaxLifetime = DefaultPool.ConnMaxLifetime
	}
	db.SetMaxOpenConns(pool.MaxOpen)
	db.SetMaxIdleConns(pool.MaxIdle)
	db.SetConnMaxLifetime(pool.ConnMaxLifetime)
	return db, nil
}

// CalDAV is the calendar backend over the sabre schema.
type CalDAV struct {
	DB *sql.DB
	// Metrics times the named expensive operations (calendar_objects,
	// calendar_query, changes_for_calendar, create/update_object,
	// scheduling_objects) — deliberately not every query. A nil Set records
	// nothing.
	Metrics *metrics.Set
	// Quota admits the writes that add to what a user stores: new objects,
	// growing ones, new calendars. Nil admits everything, which is what
	// tools that write on an operator's behalf want.
	Quota *quota.Enforcer
}

// propertyMap lists the calendar properties stored as real columns on
// calendarinstances.
var propertyMap = []struct {
	name   xml.Name
	column string
}{
	{xml.Name{Space: davxml.NSDav, Local: "displayname"}, "displayname"},
	{xml.Name{Space: davxml.NSCalDAV, Local: "calendar-description"}, "description"},
	{xml.Name{Space: davxml.NSCalDAV, Local: "calendar-timezone"}, "timezone"},
	{xml.Name{Space: "http://apple.com/ns/ical/", Local: "calendar-order"}, "calendarorder"},
	{xml.Name{Space: "http://apple.com/ns/ical/", Local: "calendar-color"}, "calendarcolor"},
}

func (b *CalDAV) CalendarsForUser(ctx context.Context, principalURI string) ([]caldav.CalendarInfo, error) {
	rows, err := b.DB.QueryContext(ctx, `
SELECT calendarinstances.id as id, displayname, description, timezone,
       calendarorder, calendarcolor, calendarid, uri, synctoken, components,
       principaluri, transparent, access
  FROM calendarinstances
  LEFT JOIN calendars ON calendarinstances.calendarid = calendars.id
 WHERE principaluri = $1
   AND NOT (access IN (2, 3) AND share_invitestatus = 1
            AND (share_invited_at IS NOT NULL
                 OR EXISTS (SELECT 1 FROM share_declines d
                             WHERE d.calendarid = calendarinstances.calendarid
                               AND d.principaluri = calendarinstances.principaluri)))
 ORDER BY calendarorder ASC`, principalURI)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []caldav.CalendarInfo
	for rows.Next() {
		var (
			instanceID, calendarID, calendarorder, transparent, access    int64
			synctoken                                                     sql.NullInt64
			uri, principal                                                string
			displayname, description, timezone, calendarcolor, components sql.NullString
		)
		if err := rows.Scan(&instanceID, &displayname, &description, &timezone,
			&calendarorder, &calendarcolor, &calendarID, &uri, &synctoken,
			&components, &principal, &transparent, &access); err != nil {
			return nil, err
		}
		info := caldav.CalendarInfo{
			ID: caldav.CalendarID{
				Calendar: strconv.FormatInt(calendarID, 10),
				Instance: strconv.FormatInt(instanceID, 10),
			},
			URI:          uri,
			PrincipalURI: principal,
			Props:        map[xml.Name]any{},
			ShareAccess:  int(access),
		}
		// An orphaned instance (no calendars row) degrades to token "0".
		token := "0"
		if synctoken.Valid {
			token = strconv.FormatInt(synctoken.Int64, 10)
		}
		info.Props[xml.Name{Space: davxml.NSCalendarServer, Local: "getctag"}] = syncTokenPrefix + token
		info.SyncToken = token
		// Sharee views carry the {urn:calendsd}read-only marker; the calendar ACLs
		// drop write privileges from it.
		if access == caldav.AccessRead {
			info.Props[davxml.PropReadOnly] = "1"
		}
		info.Props[xml.Name{Space: davxml.NSCalDAV, Local: "supported-calendar-component-set"}] = componentSetValue(components.String)
		transp := "opaque"
		if transparent != 0 {
			transp = "transparent"
		}
		info.Props[xml.Name{Space: davxml.NSCalDAV, Local: "schedule-calendar-transp"}] = davxml.Raw("<cal:" + transp + "/>")
		setNullable(info.Props, 0, displayname)
		setNullable(info.Props, 1, description)
		setNullable(info.Props, 2, timezone)
		if calendarorder != 0 {
			info.Props[propertyMap[3].name] = strconv.FormatInt(calendarorder, 10)
		}
		setNullable(info.Props, 4, calendarcolor)
		out = append(out, info)
	}
	return out, rows.Err()
}

func setNullable(props map[xml.Name]any, mapIndex int, v sql.NullString) {
	if v.Valid && v.String != "" {
		props[propertyMap[mapIndex].name] = v.String
	}
}

func componentSetValue(components string) davxml.Raw {
	var b strings.Builder
	for _, c := range strings.Split(components, ",") {
		if c != "" {
			fmt.Fprintf(&b, `<cal:comp name="%s"/>`, c)
		}
	}
	return davxml.Raw(b.String())
}

var compNameRe = regexp.MustCompile(`name="([A-Z]+)"`)

func (b *CalDAV) CreateCalendar(ctx context.Context, principalURI, calendarURI string, props map[xml.Name]any) (caldav.CalendarID, error) {
	components := "VEVENT,VTODO"
	if v, exists := props[xml.Name{Space: davxml.NSCalDAV, Local: "supported-calendar-component-set"}]; exists {
		if raw, isRaw := v.([]byte); isRaw {
			var names []string
			for _, m := range compNameRe.FindAllStringSubmatch(string(raw), -1) {
				names = append(names, m[1])
			}
			if len(names) > 0 {
				components = strings.Join(names, ",")
			}
		}
	}

	admitted, err := b.Quota.AddCollection(ctx, quota.Calendars, principalURI)
	if err != nil {
		return caldav.CalendarID{}, err
	}
	var calendarID, instanceID int64
	err = withTx(ctx, b.DB, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx,
			`INSERT INTO calendars (synctoken, components) VALUES (1, $1) RETURNING id`,
			components).Scan(&calendarID); err != nil {
			return err
		}

		columns := []string{"calendarid", "principaluri", "uri", "transparent"}
		values := []any{calendarID, principalURI, calendarURI, 0}
		for _, pm := range propertyMap {
			if v, exists := props[pm.name]; exists {
				if s, isString := v.(string); isString {
					columns = append(columns, pm.column)
					values = append(values, s)
				}
			}
		}
		placeholders := make([]string, len(values))
		for i := range values {
			placeholders[i] = fmt.Sprintf("$%d", i+1)
		}
		return tx.QueryRowContext(ctx, fmt.Sprintf(
			`INSERT INTO calendarinstances (%s) VALUES (%s) RETURNING id`,
			strings.Join(columns, ", "), strings.Join(placeholders, ", ")),
			values...).Scan(&instanceID)
	})
	admitted.Done(err == nil)
	if err != nil {
		return caldav.CalendarID{}, err
	}
	b.Quota.CollectionCreated(quota.Collection{Kind: quota.Calendars, ID: strconv.FormatInt(calendarID, 10)}, principalURI)
	return caldav.CalendarID{
		Calendar: strconv.FormatInt(calendarID, 10),
		Instance: strconv.FormatInt(instanceID, 10),
	}, nil
}

// UpdateCalendar writes the propertyMap columns plus schedule-calendar-transp
// to calendarinstances (by instance ID). On the owner's instance it also
// bumps the synctoken with an empty-uri change record; on a sharee's it
// does not.
func (b *CalDAV) UpdateCalendar(ctx context.Context, id caldav.CalendarID, pp *dav.PropPatch) {
	transp := xml.Name{Space: davxml.NSCalDAV, Local: "schedule-calendar-transp"}
	supported := []xml.Name{transp}
	for _, pm := range propertyMap {
		supported = append(supported, pm.name)
	}

	pp.Handle(supported, func(values map[xml.Name]any) (map[xml.Name]int, bool) {
		var assignments []string
		var args []any
		for name, value := range values {
			if name == transp {
				v := 0
				if raw, ok := value.([]byte); ok && strings.Contains(string(raw), "transparent") {
					v = 1
				}
				args = append(args, v)
				assignments = append(assignments, fmt.Sprintf("transparent = $%d", len(args)))
				continue
			}
			for _, pm := range propertyMap {
				if pm.name == name {
					args = append(args, toNullString(value))
					assignments = append(assignments, fmt.Sprintf("%s = $%d", pm.column, len(args)))
				}
			}
		}
		if len(assignments) == 0 {
			return nil, true
		}

		args = append(args, id.Instance)
		err := withTx(ctx, b.DB, func(tx *sql.Tx) error {
			var access int
			err := tx.QueryRowContext(ctx, fmt.Sprintf(
				`UPDATE calendarinstances SET %s WHERE id = $%d RETURNING access`,
				strings.Join(assignments, ", "), len(args)), args...).Scan(&access)
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			if err != nil {
				return err
			}
			// These columns are the instance's own: a sharee's name, color
			// or order for the calendar is theirs alone. The change record
			// belongs to the calendar, whose token every instance serves, so
			// one written here sent the owner and every other sharee into a
			// sync, and their push subscriptions a notice, for a change that
			// is none of theirs (review-2026-12 C10).
			if access != caldav.AccessSharedOwner {
				return nil
			}
			return recordChange(ctx, tx, calendarLog, id.Calendar, "", 2)
		})
		return nil, err == nil
	})
}

// toNullString maps removal (nil) to NULL and values to their text form.
func toNullString(v any) any {
	switch value := v.(type) {
	case nil:
		return nil
	case string:
		return value
	case []byte:
		return string(value)
	default:
		return fmt.Sprint(value)
	}
}

// DeleteCalendar is access-aware: only the
// shared owner (access=1) removes the calendar with all its data; a sharee
// merely drops their own instance row, leaving the owner's calendar intact.
func (b *CalDAV) DeleteCalendar(ctx context.Context, id caldav.CalendarID) error {
	ownerDeleted := ""
	err := withTx(ctx, b.DB, func(tx *sql.Tx) error {
		// The per-calendar sharing lock (the owner's instance row), as every
		// sharing mutation takes it: a sharee dropping their instance must
		// not interleave with the owner changing the roster. A calendar
		// without an owner instance has nobody to interleave with.
		var owner shareOwner
		err := tx.QueryRowContext(ctx,
			`SELECT principaluri, uri FROM calendarinstances WHERE calendarid = $1 AND access = 1 FOR UPDATE`,
			id.Calendar).Scan(&owner.principal, &owner.uri)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var access int
		var principal sql.NullString
		if err := tx.QueryRowContext(ctx,
			`SELECT access, principaluri FROM calendarinstances WHERE id = $1`, id.Instance).Scan(&access, &principal); err != nil {
			return err
		}
		if access == 1 { // shared owner
			ownerDeleted = principal.String
			return deleteCalendarRows(ctx, tx, id.Calendar)
		}
		res, err := tx.ExecContext(ctx,
			`DELETE FROM calendarinstances WHERE id = $1`, id.Instance)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 || principal.String == "" {
			return err
		}
		if err := deleteShareNotification(ctx, tx, id.Calendar, principal.String, owner); err != nil {
			return err
		}
		// A sharee removing the calendar from their own home is refusing
		// the share, the same as declining its invitation: it is
		// remembered, so the owner sharing it again asks rather than puts
		// it back. Only when the sharee did it: an admin or a delegate
		// clearing the instance has not refused anything on their behalf.
		if dav.Principal(ctx) != principal.String {
			return nil
		}
		return recordShareDecline(ctx, tx, id.Calendar, principal.String)
	})
	if err == nil && ownerDeleted != "" {
		// Everything the calendar held is gone from its owner's usage; the
		// next question about it is answered by a fresh sum.
		b.Quota.Forget(ownerDeleted)
	}
	return err
}

// deleteCalendarRows removes a calendar and everything hanging off it —
// objects, change log, every instance row (the owner's and any sharees'),
// and the calendars row itself. Shared by DeleteCalendar's owner branch and
// AdminWrites.DeleteUserCascade so the two delete paths cannot drift.
func deleteCalendarRows(ctx context.Context, tx *sql.Tx, calendarID string) error {
	// Its instance rows, then the calendar's row, the order the other
	// writers take them in: a sharee's PROPPATCH and the sharing code lock
	// an instance and then the calendar (recordChange, foreign keys), and
	// the calendar locked first deadlocked against them. Then the
	// calendar's row before anything is deleted, as every writer of its
	// objects locks it (lockCollection), so no object can be added behind
	// the delete. A calendar already gone may still have left rows behind;
	// they go all the same.
	if _, err := tx.ExecContext(ctx,
		`SELECT 1 FROM calendarinstances WHERE calendarid = $1 ORDER BY id FOR UPDATE`, calendarID); err != nil {
		return err
	}
	if err := lockCollection(ctx, tx, calendarLog, calendarID, true); err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	// push_subscriptions has no foreign key (it is calendsd-only); a
	// deleted calendar's subscriptions would otherwise linger until they
	// expire (audit 6.5).
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM push_subscriptions WHERE collection_kind = 'calendar' AND collection_id = $1::text`, calendarID); err != nil {
		return err
	}
	for _, q := range []string{
		`DELETE FROM calendarobjects WHERE calendarid = $1`,
		`DELETE FROM calendarchanges WHERE calendarid = $1`,
		`DELETE FROM calendarinstances WHERE calendarid = $1`,
		`DELETE FROM share_declines WHERE calendarid = $1`,
		`DELETE FROM calendars WHERE id = $1`,
	} {
		if _, err := tx.ExecContext(ctx, q, calendarID); err != nil {
			return err
		}
	}
	return nil
}

// IsUniqueViolation reports whether err is Postgres refusing a duplicate key
// (SQLSTATE 23505). Callers that check-then-insert use it to turn the race
// they cannot close — two requests for the same card or book arriving
// together — into the same answer the check would have given.
func IsUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}
