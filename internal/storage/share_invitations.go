package storage

// Expiry of cross-domain share invitations (docs/cross-domain-sharing.md,
// 3.5). An invitation still unanswered caldav.InvitationLifetime after it was
// made is deleted, with the notification in its recipient's inbox. The owner
// sees it leave the roster and may invite again.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"strconv"
	"time"

	"github.com/migadu/calendsd/internal/caldav"
)

// expireBatch bounds how many calendars one pass of the sweep visits.
const expireBatch = 500

// ExpireShareInvitations deletes the cross-domain invitations made before
// cutoff that are still unanswered, and returns how many it deleted. Each
// calendar is handled in its own transaction under its sharing lock, so the
// sweep never deletes a row a share request is in the middle of changing.
func ExpireShareInvitations(ctx context.Context, db *sql.DB, cutoff time.Time) (int64, error) {
	var total int64
	for {
		ids, err := expiredInvitationCalendars(ctx, db, cutoff)
		if err != nil {
			return total, err
		}
		for _, id := range ids {
			n, err := expireCalendarInvitations(ctx, db, id, cutoff)
			total += n
			if err != nil {
				return total, err
			}
		}
		if len(ids) < expireBatch {
			return total, nil
		}
	}
}

// expiredInvitationCalendars lists up to expireBatch calendars that have an
// invitation to expire.
func expiredInvitationCalendars(ctx context.Context, db *sql.DB, cutoff time.Time) ([]string, error) {
	rows, err := db.QueryContext(ctx, `
SELECT DISTINCT calendarid FROM calendarinstances
 WHERE share_invited_at IS NOT NULL AND share_invitestatus = 1 AND share_invited_at < $1
 LIMIT $2`, cutoff.Unix(), expireBatch)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, strconv.FormatInt(id, 10))
	}
	return ids, rows.Err()
}

func expireCalendarInvitations(ctx context.Context, db *sql.DB, calendarID string, cutoff time.Time) (int64, error) {
	var n int64
	err := withTx(ctx, db, func(tx *sql.Tx) error {
		var owner shareOwner
		var ownerPrincipal sql.NullString
		err := tx.QueryRowContext(ctx,
			`SELECT principaluri, uri FROM calendarinstances WHERE calendarid = $1 AND access = 1 FOR UPDATE`,
			calendarID).Scan(&ownerPrincipal, &owner.uri)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		owner.principal = ownerPrincipal.String
		rows, err := tx.QueryContext(ctx, `
DELETE FROM calendarinstances
 WHERE calendarid = $1 AND access IN (2, 3)
   AND share_invited_at IS NOT NULL AND share_invitestatus = 1 AND share_invited_at < $2
RETURNING principaluri`, calendarID, cutoff.Unix())
		if err != nil {
			return err
		}
		var bound []string
		for rows.Next() {
			var p sql.NullString
			if err := rows.Scan(&p); err != nil {
				rows.Close()
				return err
			}
			n++
			if p.Valid && p.String != "" {
				bound = append(bound, p.String)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, principal := range bound {
			if err := deleteShareNotification(ctx, tx, calendarID, principal, owner); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		n = 0
	}
	return n, err
}

// RunShareInvitationExpiry expires old invitations once at start and then
// every interval, until ctx is done. Several servers sharing one database may
// all run it: each calendar is swept under its lock, and a second pass finds
// nothing left.
func RunShareInvitationExpiry(ctx context.Context, db *sql.DB, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		start := time.Now()
		n, err := expireShareInvitationsRecovered(ctx, db, start.Add(-caldav.InvitationLifetime))
		switch {
		case err != nil && ctx.Err() == nil:
			slog.Warn("share invitation expiry failed", "err", err, "removed", n)
		case n > 0:
			slog.Info("expired share invitations", "removed", n, "took", time.Since(start).Round(time.Millisecond))
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func expireShareInvitationsRecovered(ctx context.Context, db *sql.DB, cutoff time.Time) (n int64, err error) {
	defer func() {
		if p := recover(); p != nil {
			slog.Error("share invitation expiry panic", "panic", p, "stack", string(debug.Stack()))
			err = fmt.Errorf("share invitation expiry panic: %v", p)
		}
	}()
	return ExpireShareInvitations(ctx, db, cutoff)
}
