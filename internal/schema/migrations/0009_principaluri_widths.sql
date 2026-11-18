-- The remaining columns that hold a principal URI or a calendar-user-address
-- get the width of principals.uri.
--
-- 0002 widened principals.uri to 320 ('principals/' plus a 254-character
-- address, with room to spare) and followed up on addressbooks and
-- deleted_principals. These columns were left at sabre's widths, or were
-- created later with the old width copied:
--
--   calendarinstances.principaluri       100
--   calendarsubscriptions.principaluri   100
--   notifications.principaluri           100
--   notifications.organizer              100
--   share_declines.principaluri          100
--   calendarinstances.share_href         100   ('mailto:' plus the address)
--   schedulingobjects.principaluri       255
--
-- An address longer than 89 characters makes a principal URI longer than 100,
-- so such an account can log in and be provisioned, and then fails on its
-- first calendar, subscription, share or invitation.
--
-- Widening a varchar is a catalog change: no table or index is rewritten. It
-- still takes a brief ACCESS EXCLUSIVE lock, so, as in 0002, only the columns
-- that are narrower than the target are touched and a re-run does nothing.
DO $$
DECLARE
    target record;
    current_len integer;
BEGIN
    FOR target IN
        SELECT * FROM (VALUES
            ('calendarinstances',     'principaluri', 320),
            ('calendarsubscriptions', 'principaluri', 320),
            ('notifications',         'principaluri', 320),
            ('notifications',         'organizer',    320),
            ('share_declines',        'principaluri', 320),
            ('calendarinstances',     'share_href',   320),
            ('schedulingobjects',     'principaluri', 320)
        ) AS v(tbl, col, len)
    LOOP
        SELECT a.atttypmod - 4 INTO current_len
          FROM pg_attribute a
         WHERE a.attrelid = to_regclass(target.tbl)
           AND a.attname = target.col
           AND a.attnum > 0 AND NOT a.attisdropped;

        IF current_len IS NULL THEN
            RAISE EXCEPTION 'expected column %.% does not exist', target.tbl, target.col;
        ELSIF current_len < target.len THEN
            EXECUTE format('ALTER TABLE %I ALTER COLUMN %I TYPE VARCHAR(%s)',
                           target.tbl, target.col, target.len);
            RAISE NOTICE 'widened %.% from varchar(%) to varchar(%)',
                         target.tbl, target.col, current_len, target.len;
        END IF;
    END LOOP;
END $$;
