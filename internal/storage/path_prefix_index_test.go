package storage_test

import (
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/migadu/calendsd/internal/storage/storagetest"
)

// Deleting or moving a resource matches its dead properties by path prefix.
// Under a collation other than C the (path, name) index cannot serve that,
// and the statement read the whole table; the dev database is C, so nothing
// showed it (review-2026-12, the note under P8). The column is given another
// collation here, and the match has to use the pattern index of migration
// 0012.
func TestPropertySubtreeMatchUsesPrefixIndexUnderAnyCollation(t *testing.T) {
	db := storagetest.NewDB(t, "calserver_path_prefix_ix")
	conn, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	var collation string
	err = conn.QueryRowContext(t.Context(), `SELECT collname FROM pg_collation
		 WHERE collprovider = 'c' AND collname NOT IN ('C', 'POSIX')
		   AND collencoding IN (-1, pg_char_to_encoding('UTF8'))
		 ORDER BY collname = 'C.UTF-8' DESC, collname LIMIT 1`).Scan(&collation)
	if errors.Is(err, sql.ErrNoRows) {
		t.Skip("this Postgres has no collation but C")
	}
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`ALTER TABLE propertystorage ALTER COLUMN path TYPE varchar(1024) COLLATE "` + collation + `"`,
		`INSERT INTO propertystorage (path, name, valuetype, value)
		 SELECT 'calendars/user' || g || '/cal', '{DAV:}displayname', 1, 'x' FROM generate_series(1, 20000) g`,
		`ANALYZE propertystorage`,
	} {
		if _, err := conn.ExecContext(t.Context(), stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	rows, err := conn.QueryContext(t.Context(),
		`EXPLAIN DELETE FROM propertystorage WHERE path = 'calendars/user77' OR path LIKE 'calendars/user77/%' ESCAPE '\'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan strings.Builder
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		plan.WriteString(line + "\n")
	}
	if !strings.Contains(plan.String(), "propertystorage_path_prefix") || strings.Contains(plan.String(), "Seq Scan") {
		t.Errorf("under collation %s the subtree match does not use propertystorage_path_prefix:\n%s", collation, plan.String())
	}
}
