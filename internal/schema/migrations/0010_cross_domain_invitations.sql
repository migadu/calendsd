-- Sharing a calendar with someone in another domain on this server
-- (docs/cross-domain-sharing.md).
--
-- A share across domains is an invitation: it waits for the recipient's
-- answer and is not in their calendar list until they accept it.
-- share_invited_at marks such a row, set when it is created and never
-- cleared, and is the clock for expiry: an invitation still unanswered after
-- 30 days is deleted. Rows made before this migration have it NULL and keep
-- their meaning, so nothing is backfilled.
--
-- Adding a nullable column with no default is a catalog change: the table is
-- not rewritten.
ALTER TABLE calendarinstances ADD COLUMN IF NOT EXISTS share_invited_at BIGINT;  -- unix seconds

-- The outstanding invitations of an owner are counted on every share request
-- that adds one, and the expiry sweep looks for old ones. Only pending
-- invitations are in this index, so it stays small.
--
-- CREATE INDEX takes a SHARE lock on calendarinstances until this migration's
-- transaction ends, as in 0008; the index starts empty.
CREATE INDEX IF NOT EXISTS calendarinstances_pending_invitations
    ON calendarinstances (calendarid)
 WHERE share_invited_at IS NOT NULL AND share_invitestatus = 1;

-- The recipient's domain decides whom its users may be invited by.
-- 'same_domain' (the default, and what a domain with no row gets) admits no
-- invitation from another domain; 'partners' admits the domains listed for it
-- in domain_share_partners. An address the owner types is stored as a pending
-- invitation either way, so the roster does not tell the owner which domains
-- admit them; only an admitted one reaches the recipient.
ALTER TABLE domain_scheduling_policy
    ADD COLUMN IF NOT EXISTS share_from TEXT NOT NULL DEFAULT 'same_domain'
        CHECK (share_from IN ('same_domain', 'partners'));

-- One row per (recipient domain, domain allowed to invite its users). Two
-- domains that work together each list the other. Both are lower-cased.
CREATE TABLE IF NOT EXISTS domain_share_partners (
    domain         TEXT NOT NULL,
    partner_domain TEXT NOT NULL,
    PRIMARY KEY (domain, partner_domain)
);

-- The shared calendar's name as the owner called it when the invitation was
-- made. A recipient in another domain cannot read the owner's calendar before
-- accepting, so the invitation carries it.
ALTER TABLE notifications ADD COLUMN IF NOT EXISTS calendarname TEXT;
