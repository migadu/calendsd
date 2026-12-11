package storage

// Per-recipient-domain notification policy (the domain_scheduling_policy
// table, internal/schema/migrations/0002_extension.sql). A domain operator opts its users
// in to calendsd emails that are not part of CalDAV itself; an absent row
// means every setting is at its default ("off"). share_notify drives the
// calendar-share notice (docs/share-invite-email.md); local_notify is reserved
// for docs/local-attendee-email.md; share_from, with domain_share_partners,
// says which other domains may invite the domain's users to calendars
// (docs/cross-domain-sharing.md).

import (
	"context"
	"database/sql"
	"strings"
	"sync"
	"time"

	"github.com/migadu/calendsd/internal/caldav"
)

// DomainPolicy reads domain_scheduling_policy.
type DomainPolicy struct {
	DB *sql.DB
}

var (
	_ caldav.SharePolicy      = (*DomainPolicy)(nil)
	_ caldav.InvitationPolicy = (*DomainPolicy)(nil)
)

// AdmitsInvitation reports whether users of recipientDomain may be invited to
// calendars by users of senderDomain (docs/cross-domain-sharing.md, 3.3): the
// domain's share_from is 'partners' and senderDomain is listed for it in
// domain_share_partners. A domain with no row admits none.
func (d *DomainPolicy) AdmitsInvitation(ctx context.Context, recipientDomain, senderDomain string) (bool, error) {
	var ok bool
	err := d.DB.QueryRowContext(ctx, `
SELECT p.share_from = 'partners'
       AND EXISTS (SELECT 1 FROM domain_share_partners s
                    WHERE s.domain = p.domain AND s.partner_domain = $2)
  FROM domain_scheduling_policy p WHERE p.domain = $1`,
		strings.ToLower(recipientDomain), strings.ToLower(senderDomain)).Scan(&ok)
	if err == sql.ErrNoRows {
		return false, nil
	}
	return ok, err
}

// CachedInvitationPolicy memoizes an InvitationPolicy per pair of domains for
// TTL, like CachedSharePolicy: a change takes effect within one TTL, and
// errors are not cached.
type CachedInvitationPolicy struct {
	Source caldav.InvitationPolicy
	TTL    time.Duration

	mu      sync.Mutex
	entries map[[2]string]invitationEntry
	now     func() time.Time // tests
}

type invitationEntry struct {
	admits  bool
	expires time.Time
}

// maxInvitationEntries bounds the cache: past it, it starts over.
const maxInvitationEntries = 10000

// AdmitsInvitation implements caldav.InvitationPolicy.
func (c *CachedInvitationPolicy) AdmitsInvitation(ctx context.Context, recipientDomain, senderDomain string) (bool, error) {
	key := [2]string{strings.ToLower(recipientDomain), strings.ToLower(senderDomain)}
	now := time.Now
	if c.now != nil {
		now = c.now
	}
	c.mu.Lock()
	if e, ok := c.entries[key]; ok && now().Before(e.expires) {
		c.mu.Unlock()
		return e.admits, nil
	}
	c.mu.Unlock()

	v, err := c.Source.AdmitsInvitation(ctx, key[0], key[1])
	if err != nil {
		return false, err
	}
	c.mu.Lock()
	if c.entries == nil || len(c.entries) >= maxInvitationEntries {
		c.entries = map[[2]string]invitationEntry{}
	}
	c.entries[key] = invitationEntry{admits: v, expires: now().Add(c.TTL)}
	c.mu.Unlock()
	return v, nil
}

// ShareNotify returns the domain's share_notify setting, "off" when the
// domain has no row.
func (d *DomainPolicy) ShareNotify(ctx context.Context, domain string) (string, error) {
	var v string
	err := d.DB.QueryRowContext(ctx,
		`SELECT share_notify FROM domain_scheduling_policy WHERE domain = $1`,
		strings.ToLower(domain)).Scan(&v)
	if err == sql.ErrNoRows {
		return "off", nil
	}
	return v, err
}

// CachedSharePolicy memoizes a SharePolicy per domain for TTL. Policies change
// rarely and correctness does not depend on instant propagation, so a change
// takes effect within one TTL. Errors are not cached: the next lookup retries.
type CachedSharePolicy struct {
	Source caldav.SharePolicy
	TTL    time.Duration

	mu      sync.Mutex
	entries map[string]policyEntry
	now     func() time.Time // tests
}

type policyEntry struct {
	value   string
	expires time.Time
}

// ShareNotify implements caldav.SharePolicy.
func (c *CachedSharePolicy) ShareNotify(ctx context.Context, domain string) (string, error) {
	domain = strings.ToLower(domain)
	now := time.Now
	if c.now != nil {
		now = c.now
	}
	c.mu.Lock()
	if e, ok := c.entries[domain]; ok && now().Before(e.expires) {
		c.mu.Unlock()
		return e.value, nil
	}
	c.mu.Unlock()

	v, err := c.Source.ShareNotify(ctx, domain)
	if err != nil {
		return "", err
	}
	c.mu.Lock()
	if c.entries == nil {
		c.entries = map[string]policyEntry{}
	}
	c.entries[domain] = policyEntry{value: v, expires: now().Add(c.TTL)}
	c.mu.Unlock()
	return v, nil
}
