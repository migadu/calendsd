package storage

// Calendar sharing over the sabre schema (caldav.SharingSupport). A share
// lives entirely in calendarinstances — the owner's row (access=1) plus one
// row per sharee, each cloned from the owner's instance and carrying its own
// access level, share_href (the invitee's calendar-user-address), and
// share_invitestatus.

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/migadu/calendsd/internal/caldav"
)

// CalDAV satisfies the CalDAV sharing backends so the SharingPlugin's
// {cs}share / invite-reply / publish POSTs mutate real state, and the
// notification inbox is served from Postgres. SharingSupport lives on the
// sabre calendarinstances table; the notification inbox and publish state use
// the calendsd extension tables (internal/schema/migrations/0002_extension.sql).
var (
	_ caldav.SharingSupport       = (*CalDAV)(nil)
	_ caldav.ReplySupport         = (*CalDAV)(nil)
	_ caldav.PublishSupport       = (*CalDAV)(nil)
	_ caldav.NotificationsBackend = (*CalDAV)(nil)
	_ caldav.ShareLookup          = (*CalDAV)(nil)
)

// Invites returns the sharees of a calendar — the owner plus every principal
// it has been shared with: the invite list is exactly the set of
// calendarinstances rows for the shared calendarid.
func (b *CalDAV) Invites(ctx context.Context, id caldav.CalendarID) ([]caldav.Sharee, error) {
	rows, err := b.DB.QueryContext(ctx, `
SELECT principaluri, access, share_href, share_displayname, share_invitestatus,
       share_invited_at IS NOT NULL
  FROM calendarinstances WHERE calendarid = $1 ORDER BY id`, id.Calendar)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []caldav.Sharee
	for rows.Next() {
		var (
			principal, shareHref, shareDisplayName sql.NullString
			access, inviteStatus                   int
			invitation                             bool
		)
		if err := rows.Scan(&principal, &access, &shareHref, &shareDisplayName, &inviteStatus, &invitation); err != nil {
			return nil, err
		}
		// With no share_href stored (the owner's own row) the href falls back
		// to the principal URI, unencoded; ASCII principal URIs need none.
		href := shareHref.String
		if href == "" {
			href = principal.String
		}
		out = append(out, caldav.Sharee{
			Href:         href,
			Principal:    principal.String,
			CommonName:   shareDisplayName.String,
			Access:       access,
			InviteStatus: inviteStatus,
			Invitation:   invitation,
		})
	}
	return out, rows.Err()
}

// UpdateInvites applies a set of sharee changes to a calendar: a NOACCESS
// entry deletes the matching sharee instance; a known sharee's instance is
// updated in place; a new one clones the owner's instance into a fresh
// per-sharee row. Inside a domain a resolved principal is auto-accepted;
// across domains every entry is an invitation awaiting an answer
// (docs/cross-domain-sharing.md).
//
// It is serialized per calendar and reports what it committed
// (docs/share-invite-email.md): the owner's instance row is locked FOR UPDATE
// before the roster is read, so two concurrent share requests for the same
// calendar apply one after the other and the second sees the first's result.
// The request is first reduced to one final entry per sharee (identified by
// principal, or by address while unresolved; the last entry wins, so a remove
// beats a set in the same POST), which is what makes a re-POSTed roster — or
// the same person under two aliases — report no new share.
func (b *CalDAV) UpdateInvites(ctx context.Context, id caldav.CalendarID, sharees []caldav.Sharee) ([]caldav.ShareChange, error) {
	var changes []caldav.ShareChange
	err := withTx(ctx, b.DB, func(tx *sql.Tx) error {
		// A request that may add an invitation counts the owner's outstanding
		// ones across all their calendars, which the calendar lock does not
		// cover: it takes the owner's lock first. ShareReply and the expiry
		// sweep take only calendar locks, so the order cannot deadlock.
		if slices.ContainsFunc(sharees, func(s caldav.Sharee) bool {
			return s.Invitation && s.Access != caldav.AccessNoAccess
		}) {
			if err := lockOwnerInvitations(ctx, tx, id.Calendar); err != nil {
				return err
			}
		}
		owner, err := lockOwnerInstance(ctx, tx, id.Calendar)
		if err != nil {
			return err
		}
		current, err := shareeRows(ctx, tx, id.Calendar)
		if err != nil {
			return err
		}
		changes, err = applyShareeChanges(ctx, tx, id, owner, caldav.FinalSharees(sharees, owner), current)
		return err
	})
	if err != nil {
		return nil, err
	}
	return changes, nil
}

// lockOwnerInstance takes the per-calendar sharing lock — a row lock on the
// owner's (access=1) instance — and returns the owner principal. Every sharing
// mutation (UpdateInvites, ShareReply) takes it first, so they never
// interleave.
func lockOwnerInstance(ctx context.Context, tx *sql.Tx, calendarID string) (string, error) {
	var owner sql.NullString
	err := tx.QueryRowContext(ctx,
		`SELECT principaluri FROM calendarinstances WHERE calendarid = $1 AND access = 1 FOR UPDATE`,
		calendarID).Scan(&owner)
	if err == sql.ErrNoRows {
		return "", fmt.Errorf("sharing: calendar %s has no owner instance", calendarID)
	}
	return owner.String, err
}

// lockOwnerInvitations takes the per-owner invitation lock of the owner of
// calendarID, a transaction-scoped advisory lock. The owner is read without a
// lock: a calendar's owner never changes.
func lockOwnerInvitations(ctx context.Context, tx *sql.Tx, calendarID string) error {
	var owner sql.NullString
	err := tx.QueryRowContext(ctx,
		`SELECT principaluri FROM calendarinstances WHERE calendarid = $1 AND access = 1`,
		calendarID).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !owner.Valid) {
		return nil // lockOwnerInstance reports it
	}
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "share-invitations:"+owner.String)
	return err
}

// shareeRow is one existing sharee instance (access 2/3) as the sharing
// transaction sees it.
type shareeRow struct {
	id          int64
	uri         string
	principal   string // "" for an unresolved (invalid) invite
	href        string
	displayName string
	status      int  // share_invitestatus
	invited     bool // made as a cross-domain invitation (share_invited_at set)
}

func shareeRows(ctx context.Context, tx *sql.Tx, calendarID string) ([]shareeRow, error) {
	rows, err := tx.QueryContext(ctx, `
SELECT id, uri, principaluri, share_href, share_displayname, share_invitestatus,
       share_invited_at IS NOT NULL
  FROM calendarinstances WHERE calendarid = $1 AND access IN (2, 3) ORDER BY id`, calendarID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []shareeRow
	for rows.Next() {
		var r shareeRow
		var principal, href, name sql.NullString
		if err := rows.Scan(&r.id, &r.uri, &principal, &href, &name, &r.status, &r.invited); err != nil {
			return nil, err
		}
		r.principal, r.href, r.displayName = principal.String, href.String, name.String
		out = append(out, r)
	}
	return out, rows.Err()
}

// matchSharee finds the existing instance a final request entry refers to: by
// principal for a resolved sharee, falling back to an unresolved row with the
// same address (an invite that now resolves). An unresolved entry matches by
// address — an unresolved row first, else any row stored under it (an address
// that no longer resolves still names the row it was shared under, rather
// than adding a second one). An invitation matches by address only,
// preferring a row already bound to its principal.
func matchSharee(current []shareeRow, s caldav.Sharee) *shareeRow {
	if s.Invitation {
		var first *shareeRow
		for i := range current {
			if !strings.EqualFold(current[i].href, s.Href) {
				continue
			}
			if s.Principal != "" && current[i].principal == s.Principal {
				return &current[i]
			}
			if first == nil {
				first = &current[i]
			}
		}
		return first
	}
	if s.Principal != "" {
		for i := range current {
			if current[i].principal == s.Principal {
				return &current[i]
			}
		}
	}
	for i := range current {
		if current[i].principal == "" && strings.EqualFold(current[i].href, s.Href) {
			return &current[i]
		}
	}
	if s.Principal == "" {
		for i := range current {
			if strings.EqualFold(current[i].href, s.Href) {
				return &current[i]
			}
		}
	}
	return nil
}

// applyShareeChanges applies the already-normalized final entries inside the
// sharing transaction and returns one ShareChange per sharee instance left in
// place.
func applyShareeChanges(ctx context.Context, tx *sql.Tx, id caldav.CalendarID, owner string, final []caldav.Sharee, current []shareeRow) ([]caldav.ShareChange, error) {
	// The calendar's owner, looked up once, the first time a removal has a
	// notification to clear.
	var (
		sharer      shareOwner
		sharerKnown bool
	)
	var changes []caldav.ShareChange
	// Rows a set in this request granted or updated. A removal never deletes
	// them: re-sharing someone under a new address while removing a stale
	// alias of theirs in the same POST must leave the share they were just
	// granted (the stale alias still names their row).
	granted := map[int64]bool{}
	// The roster's size as this request leaves it, checked against
	// caldav.MaxSharees once a row was added. It is counted here, under the
	// calendar's sharing lock, so concurrent requests cannot each pass.
	total, added := len(current), false
	invited := false // a new invitation row was stored
	for _, sharee := range final {
		match := matchSharee(current, sharee)

		if sharee.Invitation && sharee.Access != caldav.AccessNoAccess {
			change, inserted, err := applyInvitation(ctx, tx, id, owner, sharee, match)
			if err != nil {
				return nil, err
			}
			if inserted {
				total, added, invited = total+1, true, true
			}
			granted[change.InstanceID] = true
			changes = append(changes, change)
			continue
		}

		if sharee.Access == caldav.AccessNoAccess {
			// Removal: only sharee rows (access 2/3) match, so the owner's
			// own row can never be dropped by a share request. An unresolved
			// address also clears any other pre-existing row stored under it,
			// since removal matches by share_href.
			var drop []int64
			if match != nil && !granted[match.id] {
				drop = append(drop, match.id)
			}
			if sharee.Principal == "" {
				for _, r := range current {
					if strings.EqualFold(r.href, sharee.Href) && !granted[r.id] && (match == nil || r.id != match.id) {
						drop = append(drop, r.id)
					}
				}
			}
			for _, rowID := range drop {
				if _, err := tx.ExecContext(ctx,
					`DELETE FROM calendarinstances WHERE id = $1 AND access IN (2, 3)`, rowID); err != nil {
					return nil, err
				}
				total--
				// The share is gone, so the invitation in the sharee's inbox
				// goes with it; it used to stay there for good.
				for _, r := range current {
					if r.id == rowID && r.principal != "" {
						if !sharerKnown {
							var err error
							if sharer, err = shareOwnerOf(ctx, tx, id.Calendar); err != nil {
								return nil, err
							}
							sharerKnown = true
						}
						if err := deleteShareNotification(ctx, tx, id.Calendar, r.principal, sharer); err != nil {
							return nil, err
						}
					}
				}
			}
			continue
		}

		// A resolved principal is accepted outright, an unresolved one (no
		// local principal) is marked invalid. The exception is a sharee who
		// refused this calendar and has not accepted it since
		// (share_declines): they are invited and the share waits for their
		// answer, so a calendar they turned down does not reappear in their
		// home each time it is shared again, whichever row the request
		// happens to match.
		status := caldav.InviteAccepted
		var principal any // NULL for an unresolved sharee
		if sharee.Principal == "" {
			status = caldav.InviteInvalid
		} else {
			principal = sharee.Principal
			declined, err := shareDeclined(ctx, tx, id.Calendar, sharee.Principal)
			if err != nil {
				return nil, err
			}
			if declined {
				status = caldav.InviteNoResponse
			}
		}

		if match != nil {
			// Update in place. Keep the prior display name when the request
			// omits a common-name. An unresolved row that now resolves is
			// bound to its principal; a bound row matched by an address that
			// no longer resolves keeps its principal (only its status becomes
			// invalid).
			displayName := truncateRunes(sharee.CommonName, shareDisplayNameMax)
			if displayName == "" {
				displayName = match.displayName
			}
			res, err := tx.ExecContext(ctx, `
UPDATE calendarinstances
   SET access = $1, share_displayname = $2, share_invitestatus = $3, principaluri = COALESCE($4, principaluri)
 WHERE id = $5 AND access IN (2, 3)`,
				sharee.Access, nullIfEmpty(displayName), status, principal, match.id)
			if err != nil {
				return nil, err
			}
			if n, err := res.RowsAffected(); err != nil {
				return nil, err
			} else if n != 1 {
				return nil, fmt.Errorf("sharing: sharee instance %d vanished under the calendar lock", match.id)
			}
			granted[match.id] = true
			changes = append(changes, caldav.ShareChange{
				Href: sharee.Href, Principal: sharee.Principal,
				InstanceID: match.id, InstanceURI: match.uri,
				Access: sharee.Access, Comment: sharee.Comment,
				Created: match.principal == "" && sharee.Principal != "",
				Pending: status == caldav.InviteNoResponse,
			})
			continue
		}

		// An address that names no principal is never stored anew. It used to
		// get a row with a NULL principal and an "invalid" status, which let
		// the owner tell from the roster whether an address is an account
		// here, and let a request store rows without limit. Rows of that kind
		// made earlier are still matched above, so they can be read, updated
		// and removed.
		if sharee.Principal == "" {
			continue
		}

		// New sharee: clone the owner's instance (its displayname, description,
		// order, color, timezone) into a fresh row keyed to the sharee.
		uri, err := newUUID()
		if err != nil {
			return nil, err
		}
		var instanceID int64
		var instanceURI string
		if err := tx.QueryRowContext(ctx, `
INSERT INTO calendarinstances
    (calendarid, principaluri, access, displayname, uri, description,
     calendarorder, calendarcolor, timezone, transparent,
     share_href, share_displayname, share_invitestatus)
SELECT $1, $2, $3, displayname, $4, description,
       calendarorder, calendarcolor, timezone, 1,
       $5, $6, $7
  FROM calendarinstances WHERE id = $8
RETURNING id, uri`,
			id.Calendar, principal, sharee.Access, uri, sharee.Href,
			nullIfEmpty(truncateRunes(sharee.CommonName, shareDisplayNameMax)), status, id.Instance).Scan(&instanceID, &instanceURI); err != nil {
			return nil, err
		}
		granted[instanceID] = true
		total, added = total+1, true
		changes = append(changes, caldav.ShareChange{
			Href: sharee.Href, Principal: sharee.Principal,
			InstanceID: instanceID, InstanceURI: instanceURI,
			Access: sharee.Access, Comment: sharee.Comment, Created: true,
			Pending: status == caldav.InviteNoResponse,
		})
	}
	// Only a request that adds a sharee is refused, so a calendar already over
	// the cap can still have sharees changed and removed.
	if added && total > caldav.MaxSharees {
		return nil, caldav.TooManySharees()
	}
	if invited {
		n, err := outstandingInvitations(ctx, tx, owner)
		if err != nil {
			return nil, err
		}
		if n > caldav.MaxOutstandingInvitations {
			return nil, caldav.TooManyInvitations()
		}
	}
	return changes, nil
}

// applyInvitation applies one cross-domain set entry
// (docs/cross-domain-sharing.md, 3.1 to 3.5) and reports whether it stored a
// new row.
//
// A row made as an invitation keeps its status: a set changes its access and
// display name, and moves it from unbound to bound when the recipient may now
// get it, but never accepts it and never unbinds it. Its status moves only
// through ShareReply. A row from before (an admin's share, or one made before
// the domain rule) is matched by address too, and only its access and display
// name change.
//
// A new row is pending and marked with share_invited_at. It is bound to the
// entry's principal only when mayBindInvitation allows; otherwise it is stored
// with no principal, which the owner's roster cannot tell apart.
func applyInvitation(ctx context.Context, tx *sql.Tx, id caldav.CalendarID, owner string, sharee caldav.Sharee, match *shareeRow) (caldav.ShareChange, bool, error) {
	if match != nil {
		principal, bind := match.principal, false
		if match.invited && principal == "" && sharee.Principal != "" {
			ok, err := mayBindInvitation(ctx, tx, id.Calendar, owner, sharee.Principal)
			if err != nil {
				return caldav.ShareChange{}, false, err
			}
			if ok {
				principal, bind = sharee.Principal, true
			}
		}
		displayName := truncateRunes(sharee.CommonName, shareDisplayNameMax)
		if displayName == "" {
			displayName = match.displayName
		}
		var newPrincipal any
		if bind {
			newPrincipal = principal
		}
		res, err := tx.ExecContext(ctx, `
UPDATE calendarinstances
   SET access = $1, share_displayname = $2, principaluri = COALESCE($3, principaluri)
 WHERE id = $4 AND access IN (2, 3)`,
			sharee.Access, nullIfEmpty(displayName), newPrincipal, match.id)
		if err != nil {
			return caldav.ShareChange{}, false, err
		}
		if n, err := res.RowsAffected(); err != nil {
			return caldav.ShareChange{}, false, err
		} else if n != 1 {
			return caldav.ShareChange{}, false, fmt.Errorf("sharing: sharee instance %d vanished under the calendar lock", match.id)
		}
		return caldav.ShareChange{
			Href: sharee.Href, Principal: principal,
			InstanceID: match.id, InstanceURI: match.uri,
			Access: sharee.Access, Comment: sharee.Comment,
			Created:    bind,
			Pending:    match.status == caldav.InviteNoResponse,
			Invitation: match.invited,
		}, false, nil
	}

	var principal any // NULL: an invitation that reaches nobody
	bound := ""
	if sharee.Principal != "" {
		ok, err := mayBindInvitation(ctx, tx, id.Calendar, owner, sharee.Principal)
		if err != nil {
			return caldav.ShareChange{}, false, err
		}
		if ok {
			principal, bound = sharee.Principal, sharee.Principal
		}
	}
	uri, err := newUUID()
	if err != nil {
		return caldav.ShareChange{}, false, err
	}
	var instanceID int64
	var instanceURI string
	if err := tx.QueryRowContext(ctx, `
INSERT INTO calendarinstances
    (calendarid, principaluri, access, displayname, uri, description,
     calendarorder, calendarcolor, timezone, transparent,
     share_href, share_displayname, share_invitestatus, share_invited_at)
SELECT $1, $2, $3, displayname, $4, description,
       calendarorder, calendarcolor, timezone, 1,
       $5, $6, $7, $8
  FROM calendarinstances WHERE id = $9
RETURNING id, uri`,
		id.Calendar, principal, sharee.Access, uri, sharee.Href,
		nullIfEmpty(truncateRunes(sharee.CommonName, shareDisplayNameMax)), caldav.InviteNoResponse, time.Now().Unix(),
		id.Instance).Scan(&instanceID, &instanceURI); err != nil {
		return caldav.ShareChange{}, false, err
	}
	return caldav.ShareChange{
		Href: sharee.Href, Principal: bound,
		InstanceID: instanceID, InstanceURI: instanceURI,
		Access: sharee.Access, Comment: sharee.Comment,
		Created: true, Pending: true, Invitation: true,
	}, true, nil
}

// mayBindInvitation reports whether an invitation to calendarID may reach
// principal: they have not refused this calendar (3.2), hold no other row of
// it (one bound row per principal and calendar; the unique index would refuse
// a second), and have fewer than MaxInvitationsPerRecipient unanswered
// invitations from owner (3.5). When it may not, the invitation is stored
// unbound, so the sender cannot tell why.
func mayBindInvitation(ctx context.Context, tx *sql.Tx, calendarID, owner, principal string) (bool, error) {
	var blocked bool
	err := tx.QueryRowContext(ctx, `
SELECT EXISTS (SELECT 1 FROM share_declines WHERE calendarid = $1 AND principaluri = $2)
    OR EXISTS (SELECT 1 FROM calendarinstances WHERE calendarid = $1 AND principaluri = $2)
    OR (SELECT count(*) FROM calendarinstances i
         WHERE i.principaluri = $2 AND i.access IN (2, 3)
           AND i.share_invited_at IS NOT NULL AND i.share_invitestatus = 1
           AND EXISTS (SELECT 1 FROM calendarinstances o
                        WHERE o.calendarid = i.calendarid AND o.access = 1 AND o.principaluri = $3)) >= $4`,
		calendarID, principal, owner, caldav.MaxInvitationsPerRecipient).Scan(&blocked)
	return !blocked, err
}

// outstandingInvitations counts owner's unanswered cross-domain invitations
// across all their calendars, bound or not.
func outstandingInvitations(ctx context.Context, tx *sql.Tx, owner string) (int, error) {
	var n int
	err := tx.QueryRowContext(ctx, `
SELECT count(*)
  FROM calendarinstances o
  JOIN calendarinstances i ON i.calendarid = o.calendarid
 WHERE o.principaluri = $1 AND o.access = 1
   AND i.access IN (2, 3) AND i.share_invited_at IS NOT NULL AND i.share_invitestatus = 1`,
		owner).Scan(&n)
	return n, err
}

// recordShareDecline remembers that principal refused calendarID
// (share_declines; see migration 0007).
func recordShareDecline(ctx context.Context, tx *sql.Tx, calendarID, principal string) error {
	_, err := tx.ExecContext(ctx, `
INSERT INTO share_declines (calendarid, principaluri, declined_at) VALUES ($1, $2, $3)
ON CONFLICT (calendarid, principaluri) DO UPDATE SET declined_at = EXCLUDED.declined_at`,
		calendarID, principal, time.Now().Unix())
	return err
}

// shareDeclined reports whether principal has refused calendarID and not
// accepted it since.
func shareDeclined(ctx context.Context, tx *sql.Tx, calendarID, principal string) (bool, error) {
	var declined bool
	err := tx.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM share_declines WHERE calendarid = $1 AND principaluri = $2)`,
		calendarID, principal).Scan(&declined)
	return declined, err
}

// shareOwner is the owner's side of a shared calendar: who shares it and
// under which path. Old invite notifications are found by it.
type shareOwner struct {
	principal string // "principals/alice"
	uri       string // the calendar's name in the owner's home
}

// shareOwnerOf looks up the owner of calendarID; the zero value when the
// calendar has no owner instance.
func shareOwnerOf(ctx context.Context, tx *sql.Tx, calendarID string) (shareOwner, error) {
	var o shareOwner
	id, err := strconv.ParseInt(calendarID, 10, 64)
	if err != nil {
		return o, nil
	}
	err = tx.QueryRowContext(ctx,
		`SELECT principaluri, uri FROM calendarinstances WHERE calendarid = $1 AND access = 1`,
		id).Scan(&o.principal, &o.uri)
	if errors.Is(err, sql.ErrNoRows) {
		return shareOwner{}, nil
	}
	return o, err
}

// deleteShareNotification removes the invite notifications a share left in
// the sharee's inbox.
//
// A notification is found by its id (caldav.NotificationID) or, for the
// ones stored before the id was derived from the calendar and the sharee,
// by what it is about: an invitation from this owner to this calendar.
// Their ids came from the calendar's path and the address the sharer typed
// and cannot be recomputed, but every notification records the sharer and
// the shared calendar's path (hosturl). That path has been stored bare,
// with slashes around it and as a full URL, with the owner's name written
// plainly or percent-encoded; all of those end in one of two spellings.
func deleteShareNotification(ctx context.Context, tx *sql.Tx, calendarID, principal string, owner shareOwner) error {
	var paths, suffixes []string
	if owner.principal != "" {
		name := strings.TrimPrefix(owner.principal, "principals/")
		for _, p := range []string{
			"calendars/" + name + "/" + owner.uri,
			"calendars/" + url.PathEscape(name) + "/" + url.PathEscape(owner.uri),
		} {
			if !slices.Contains(paths, p) {
				paths = append(paths, p)
				suffixes = append(suffixes, "%/"+escapeLike(p))
			}
		}
	}
	_, err := tx.ExecContext(ctx, `
DELETE FROM notifications
 WHERE principaluri = $1
   AND (entryid = $2
        OR (organizer = $3
            AND (trim(both '/' from hosturl) = ANY($4)
                 OR rtrim(hosturl, '/') LIKE ANY($5))))`,
		principal, caldav.NotificationID(calendarID, principal), owner.principal, paths, suffixes)
	return err
}

// SharedInstance returns principal's current instance of a shared calendar,
// with the owner and the owner's name for the calendar, or nil when they hold
// none. The share-notice worker revalidates against it before every send.
func (b *CalDAV) SharedInstance(ctx context.Context, calendarID, principal string) (*caldav.SharedInstance, error) {
	var (
		inst  caldav.SharedInstance
		owner sql.NullString
	)
	err := b.DB.QueryRowContext(ctx, `
SELECT s.id, s.uri, s.access, o.principaluri, COALESCE(NULLIF(o.displayname, ''), o.uri)
  FROM calendarinstances s
  JOIN calendarinstances o ON o.calendarid = s.calendarid AND o.access = 1
 WHERE s.calendarid = $1 AND s.principaluri = $2 AND s.access IN (2, 3)`,
		calendarID, principal).Scan(&inst.ID, &inst.URI, &inst.Access, &owner, &inst.CalendarName)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	inst.OwnerPrincipal = owner.String
	return &inst, nil
}

// nullIfEmpty maps an empty string to a SQL NULL so cleared display names
// round-trip as NULL rather than "".
func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// newUUID returns a random RFC 4122 v4 UUID for a new instance's uri column.
func newUUID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // variant 10
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

// ShareReply records a sharee's accept/decline of a share invite. The
// sharee's instance already exists, accepted or awaiting an answer; a reply
// confirms it (marking share_invitestatus accepted and returning the sharee's
// calendar path) or, on decline, drops the sharee's own instance row, exactly
// what a sharee deleting their shared calendar does. A cross-domain
// invitation that is declined while it awaits an answer is unbound instead
// (docs/cross-domain-sharing.md, 3.2): the row stays on the owner's roster,
// unchanged to them, until it expires. It touches only the sharee's own
// instance.
//
// href is the invite's hosturl: the owner's calendar path (…/calendars/<owner>/<uri>).
func (b *CalDAV) ShareReply(ctx context.Context, principalURI, href string, status int, calendarURI, inReplyTo, summary string) (string, error) {
	ownerPrincipal, ownerURI, ok := ownerCalendarFromHref(href)
	if !ok {
		return "", nil
	}
	// out stays "" unless the reply is an accept; the calendar segment is
	// returned relative to the replying principal's home (the invite-reply
	// request target). A leading-slash absolute path would be passed through
	// verbatim by resolveHref and drop a non-root BaseURI; a request-relative
	// segment inherits the request's prefix instead.
	var out string
	err := withTx(ctx, b.DB, func(tx *sql.Tx) error {
		// Resolve the shared calendar from the owner's own (access=1) instance,
		// then the replying principal's instance of that calendar.
		// Take the per-calendar sharing lock (the owner's instance row, as
		// UpdateInvites does) before touching the sharee's instance.
		var calendarID int64
		err := tx.QueryRowContext(ctx,
			`SELECT calendarid FROM calendarinstances WHERE principaluri = $1 AND uri = $2 AND access = 1 FOR UPDATE`,
			ownerPrincipal, ownerURI).Scan(&calendarID)
		if err == sql.ErrNoRows {
			return nil
		}
		if err != nil {
			return err
		}

		var instanceID int64
		var shareeURI string
		var pendingInvitation bool
		err = tx.QueryRowContext(ctx, `
SELECT id, uri, share_invited_at IS NOT NULL AND share_invitestatus = 1
  FROM calendarinstances WHERE calendarid = $1 AND principaluri = $2 AND access IN (2, 3)`,
			calendarID, principalURI).Scan(&instanceID, &shareeURI, &pendingInvitation)
		if err == sql.ErrNoRows {
			return nil
		}
		if err != nil {
			return err
		}

		calendar := strconv.FormatInt(calendarID, 10)
		if status == caldav.InviteDeclined {
			drop := `DELETE FROM calendarinstances WHERE id = $1`
			if pendingInvitation {
				drop = `UPDATE calendarinstances SET principaluri = NULL WHERE id = $1`
			}
			if _, err := tx.ExecContext(ctx, drop, instanceID); err != nil {
				return err
			}
			// A declined invitation is answered: take it out of the inbox,
			// and remember the answer for the next time the owner shares.
			if err := deleteShareNotification(ctx, tx, calendar, principalURI,
				shareOwner{principal: ownerPrincipal, uri: ownerURI}); err != nil {
				return err
			}
			return recordShareDecline(ctx, tx, calendar, principalURI)
		}

		if _, err := tx.ExecContext(ctx,
			`UPDATE calendarinstances SET share_invitestatus = $1 WHERE id = $2`,
			caldav.InviteAccepted, instanceID); err != nil {
			return err
		}
		// Accepted: the earlier refusal no longer stands.
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM share_declines WHERE calendarid = $1 AND principaluri = $2`,
			calendarID, principalURI); err != nil {
			return err
		}
		out = shareeURI
		return nil
	})
	if err != nil {
		return "", err
	}
	return out, nil
}

// ownerCalendarFromHref extracts the owning principal and calendar URI from a
// share invite's hosturl (…/calendars/<owner>/<calendar-uri>[/]).
func ownerCalendarFromHref(href string) (principalURI, uri string, ok bool) {
	if i := strings.Index(href, "://"); i >= 0 {
		if j := strings.IndexByte(href[i+3:], '/'); j >= 0 {
			href = href[i+3+j:]
		}
	}
	parts := strings.Split(strings.Trim(href, "/"), "/")
	for i, p := range parts {
		if p == "calendars" && i+2 < len(parts) {
			return "principals/" + parts[i+1], parts[i+2], true
		}
	}
	return "", "", false
}

// NotificationsForPrincipal returns a principal's invite notifications, newest
// last. Read from the calendsd notifications table.
func (b *CalDAV) NotificationsForPrincipal(ctx context.Context, principalURI string) ([]caldav.InviteNotification, error) {
	rows, err := b.DB.QueryContext(ctx, `
SELECT entryid, dtstamp, hosturl, organizer, organizername, access, invitestatus, summary,
       calendarname
  FROM notifications WHERE principaluri = $1 ORDER BY id`, principalURI)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []caldav.InviteNotification
	for rows.Next() {
		var (
			n                          caldav.InviteNotification
			dtstamp                    int64
			organizerName, summaryText sql.NullString
			calendarName               sql.NullString
		)
		if err := rows.Scan(&n.ID, &dtstamp, &n.HostURL, &n.Organizer,
			&organizerName, &n.Access, &n.InviteStatus, &summaryText, &calendarName); err != nil {
			return nil, err
		}
		n.DTStamp = time.Unix(dtstamp, 0).UTC()
		n.OrganizerName = organizerName.String
		n.Summary = summaryText.String
		n.CalendarName = calendarName.String
		out = append(out, n)
	}
	return out, rows.Err()
}

// The widths of calendarinstances.share_displayname and
// notifications.organizername (migration 0011): a longer common-name or
// organizer name is truncated rather than failing the write
// (review-2026-12 P4).
const (
	shareDisplayNameMax = 255
	organizerNameMax    = 320
)

// AddNotification stores (or refreshes) an invite notification in a principal's
// inbox, keyed by its stable entry id.
func (b *CalDAV) AddNotification(ctx context.Context, principalURI string, n caldav.InviteNotification) error {
	_, err := b.DB.ExecContext(ctx, `
INSERT INTO notifications
    (principaluri, entryid, dtstamp, hosturl, organizer, organizername, access, invitestatus, summary,
     calendarname)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
ON CONFLICT (principaluri, entryid) DO UPDATE SET
    dtstamp = EXCLUDED.dtstamp, hosturl = EXCLUDED.hosturl,
    organizer = EXCLUDED.organizer, organizername = EXCLUDED.organizername,
    access = EXCLUDED.access, invitestatus = EXCLUDED.invitestatus,
    summary = EXCLUDED.summary, calendarname = EXCLUDED.calendarname`,
		principalURI, n.ID, n.DTStamp.UTC().Unix(), n.HostURL, n.Organizer,
		nullIfEmpty(truncateRunes(n.OrganizerName, organizerNameMax)), n.Access, n.InviteStatus, nullIfEmpty(n.Summary),
		nullIfEmpty(n.CalendarName))
	return err
}

// DeleteNotification removes a notification from a principal's inbox.
func (b *CalDAV) DeleteNotification(ctx context.Context, principalURI, id string) error {
	_, err := b.DB.ExecContext(ctx,
		`DELETE FROM notifications WHERE principaluri = $1 AND entryid = $2`, principalURI, id)
	return err
}

// SetPublishStatus publishes or unpublishes a calendar. Publishing mints an
// opaque public URI stored in the calendsd calendarpublications table;
// unpublishing removes the row. It backs the calendarserver publish POST.
func (b *CalDAV) SetPublishStatus(ctx context.Context, id caldav.CalendarID, value bool) error {
	if !value {
		_, err := b.DB.ExecContext(ctx, `DELETE FROM calendarpublications WHERE calendarid = $1`, id.Calendar)
		return err
	}
	publicURI, err := newUUID()
	if err != nil {
		return err
	}
	// Keep an existing publication (and its URI) stable across re-publish.
	_, err = b.DB.ExecContext(ctx, `
INSERT INTO calendarpublications (calendarid, publicuri) VALUES ($1, $2)
ON CONFLICT (calendarid) DO NOTHING`, id.Calendar, publicURI)
	return err
}
