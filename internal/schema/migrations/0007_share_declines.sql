-- A sharee's refusal of a shared calendar is remembered.
--
-- A resolved sharee is accepted outright when a calendar is first shared
-- with them, and declining (or deleting the calendar from their home) only
-- removed their instance row. Nothing recorded the refusal, so the owner
-- could share the calendar again at once and it was back in the sharee's
-- home, as often as they declined it.
--
-- One row here per (calendar, sharee) that refused. While it exists a new
-- share of that calendar with that sharee is created as an invitation
-- awaiting their answer (share_invitestatus 1) instead of accepted, and such
-- an instance is not listed in their home. Accepting the invitation removes
-- the row. Removing the sharee from the calendar does not: otherwise the
-- owner could remove and re-add them to get around the refusal.
--
-- The table is new and has no foreign keys (like the other calendsd-only
-- tables); storage removes its rows with the calendar and with the principal.
CREATE TABLE IF NOT EXISTS share_declines (
    calendarid   INTEGER      NOT NULL,
    principaluri VARCHAR(100) NOT NULL,
    declined_at  BIGINT       NOT NULL,  -- unix seconds
    PRIMARY KEY (calendarid, principaluri)
);
