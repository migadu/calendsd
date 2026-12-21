// Package storagetest creates scratch databases on the dev Postgres
// (scripts/dev-db.sh) for tests. Tests that use it skip when PGHOST is unset
// or the server does not answer.
package storagetest

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/stdlib"

	"github.com/migadu/calendsd/internal/pgdial"
	"github.com/migadu/calendsd/internal/schema"
)

// AdminSeed is the account sabre's example schema seeded and many tests
// assume: principals/admin with its proxy principals, and a users row with
// password "admin" in the SabreDAV realm. The migrations leave it out.
const AdminSeed = `
INSERT INTO principals (uri, email, displayname) VALUES
('principals/admin', 'admin@example.org', 'Administrator'),
('principals/admin/calendar-proxy-read', null, null),
('principals/admin/calendar-proxy-write', null, null);
INSERT INTO users (username, digesta1) VALUES ('admin', '87fd274b7b6c01e48d7c2f965da8ddf7');`

// DSN is the connection string for database name on the dev Postgres.
func DSN(name string) string {
	return fmt.Sprintf("postgres:///%s?host=%s", name, os.Getenv("PGHOST"))
}

// CreateDB drops database name if it exists, creates it empty, and returns
// it opened. It skips the test when the dev Postgres is not reachable.
func CreateDB(t testing.TB, name string) *sql.DB {
	t.Helper()
	if os.Getenv("PGHOST") == "" {
		t.Skip("skipping postgres test: PGHOST not set (run scripts/dev-db.sh start)")
	}
	admin, err := open(DSN("postgres"))
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := admin.PingContext(ctx); err != nil {
		t.Skipf("skipping postgres test: dev Postgres not reachable: %v", err)
	}
	for _, q := range []string{
		`DROP DATABASE IF EXISTS "` + name + `" WITH (FORCE)`,
		`CREATE DATABASE "` + name + `"`,
	} {
		if _, err := admin.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	db, err := open(DSN(name))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// NewDB is CreateDB with every migration applied and AdminSeed loaded.
func NewDB(t testing.TB, name string) *sql.DB {
	t.Helper()
	db := CreateDB(t, name)
	if _, err := schema.Apply(context.Background(), db, 0); err != nil {
		t.Fatalf("applying migrations to %s: %v", name, err)
	}
	if os.Getenv(ProductionShapeEnv) != "" {
		if _, err := db.Exec(ProductionShape); err != nil {
			t.Fatalf("giving %s the production column types: %v", name, err)
		}
	}
	if _, err := db.Exec(AdminSeed); err != nil {
		t.Fatalf("seeding %s: %v", name, err)
	}
	return db
}

// ProductionShapeEnv, when set, makes NewDB give its database the column
// types of the production schema (ProductionShape), so the tests run against
// what the server meets there.
const ProductionShapeEnv = "CALENDSD_TEST_PRODUCTION_SCHEMA"

// ProductionShape alters a freshly migrated database to the production
// schema's column types. Production was not created from migration 0001: it
// stores iCalendar, vCard and dead-property data as text where 0001 has
// bytea, and several timestamps as bigint where 0001 has integer (compared
// with pg_dump --schema-only on 2026-12-21; tables, indexes and constraints
// are the same). A text column refuses what bytea takes, bytes that are not
// UTF-8 and NUL, and SQL written for one type can fail on the other.
const ProductionShape = `
ALTER TABLE calendarobjects
    ALTER COLUMN calendardata TYPE text USING convert_from(calendardata, 'UTF8'),
    ALTER COLUMN lastmodified TYPE bigint,
    ALTER COLUMN firstoccurence TYPE bigint,
    ALTER COLUMN lastoccurence TYPE bigint;
ALTER TABLE schedulingobjects
    ALTER COLUMN calendardata TYPE text USING convert_from(calendardata, 'UTF8'),
    ALTER COLUMN lastmodified TYPE bigint;
ALTER TABLE cards
    ALTER COLUMN carddata TYPE text USING convert_from(carddata, 'UTF8'),
    ALTER COLUMN lastmodified TYPE bigint;
ALTER TABLE propertystorage
    ALTER COLUMN value TYPE text USING convert_from(value, 'UTF8');
ALTER TABLE calendarsubscriptions ALTER COLUMN lastmodified TYPE bigint;
ALTER TABLE locks ALTER COLUMN created TYPE bigint;`

// open connects the way storage.Open does, which this package cannot import:
// the jobs tests use it, and storage imports jobs.
func open(dsn string) (*sql.DB, error) {
	cfg, err := pgdial.Config(dsn)
	if err != nil {
		return nil, err
	}
	return stdlib.OpenDB(*cfg), nil
}
