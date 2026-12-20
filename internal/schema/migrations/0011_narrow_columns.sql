-- Two columns too narrow for what is written to them (review-2026-12 P4),
-- and an index for the per-request group-membership lookup (P6).
--
--   notifications.organizername          100 → 320  holds the sharer's email
--                                                   address (up to 254), so
--                                                   an invitation from a long
--                                                   address failed to store
--   calendarinstances.share_displayname  100 → 255  holds the uncapped
--                                                   common-name of a share
--                                                   request, which failed with
--                                                   a 500 past 100 characters
--
-- The writers also truncate to these widths now. As in 0009, widening a
-- varchar is a catalog change, only narrower columns are touched, and a re-run
-- does nothing.
DO $$
DECLARE
    target record;
    current_len integer;
BEGIN
    FOR target IN
        SELECT * FROM (VALUES
            ('notifications',     'organizername',     320),
            ('calendarinstances', 'share_displayname', 255)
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

-- Every request reads the requester's group memberships
-- (SELECT … FROM groupmembers WHERE member_id = …); the only index led with
-- principal_id, so that was a sequential scan of the table.
CREATE INDEX IF NOT EXISTS groupmembers_member_ix ON groupmembers (member_id);
