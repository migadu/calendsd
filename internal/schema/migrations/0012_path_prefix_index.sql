-- An index for the subtree matches on propertystorage.path
-- (path = $1 OR path LIKE 'prefix/%'): every DELETE and MOVE of a resource
-- removes or renames its dead properties that way, and the admin panel reads
-- them so.
--
-- propertystorage_ukey (path, name) serves a LIKE prefix only when the
-- database's collation is C. The dev database is C; production reports
-- C.UTF-8, which as a libc locale is not (PostgreSQL 17's builtin C.UTF-8
-- is), and under such a collation each of those statements reads the whole
-- table (review-2026-12, the note under P8). The pattern operator class
-- compares bytes whatever the collation, so this index serves the prefix
-- everywhere. The equality half of the match keeps
-- using propertystorage_ukey.
--
-- The other prefix matches, on principals.uri, name the principals
-- collection itself and select nearly every row, so no index would help
-- them.
CREATE INDEX IF NOT EXISTS propertystorage_path_prefix
    ON propertystorage (path varchar_pattern_ops);
