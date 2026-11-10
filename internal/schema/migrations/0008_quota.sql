-- Storage quotas: the overrides of a user's total, and the two indexes the
-- limits are checked through.
--
-- How much a user may store is a server setting ([limits] max_user_bytes).
-- A row here replaces it for one user or for every user of one email domain:
-- scope 'user' with the principal URI as name, or scope 'domain' with the
-- lower-cased domain. A user's own row wins over their domain's, and either
-- wins over the setting. A domain row is a limit for each of its users, not
-- a pool they share. max_bytes 0 means unlimited. calctl quota set/unset
-- writes the rows; the server reads them through a one-minute cache, so a
-- change needs no restart.
--
-- Usage has no table. It is summed from calendarobjects.size and cards.size
-- when needed (internal/storage/quota.go): a counter would have to be kept
-- exact by every write path, and one that drifted would stay wrong.
--
-- The table is new and has no foreign keys (like the other calendsd-only
-- tables); storage removes a user's row with the principal.
CREATE TABLE IF NOT EXISTS quota_overrides (
    scope      TEXT        NOT NULL CHECK (scope IN ('user', 'domain')),
    name       TEXT        NOT NULL,
    max_bytes  BIGINT      NOT NULL CHECK (max_bytes >= 0),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (scope, name)
);

-- A write into a calendar counts toward the calendar's owner, who is found
-- by the calendar id. calendarinstances had no index leading with it (both
-- of sabre's start with the principal), so that lookup, like the existing
-- ones by calendar id in sharing, read the whole table.
--
-- The scheduling inbox is capped per user and trimmed at each delivery, the
-- oldest items first; schedulingobjects had no index at all beyond its key.
--
-- CREATE INDEX takes a SHARE lock on its table until this migration's
-- transaction ends: writes to calendarinstances (creating, sharing and
-- deleting calendars) and deliveries to inboxes wait for the two builds,
-- reads do not. Both tables hold a few narrow rows per user. CONCURRENTLY
-- is not available inside the migration transaction.
CREATE INDEX IF NOT EXISTS calendarinstances_calendarid ON calendarinstances (calendarid);
CREATE INDEX IF NOT EXISTS schedulingobjects_principaluri ON schedulingobjects (principaluri, id);
