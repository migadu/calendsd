// Transaction plumbing shared by every backend in this package.
package storage

import (
	"context"
	"database/sql"

	"github.com/migadu/calendsd/internal/dav"
)

// ErrNotFound is returned when an update or delete matched no row — the
// object went away between the caller's lookup and the write. It is a
// *dav.Error, so the DAV layer answers 404.
var ErrNotFound error = dav.ErrNotFound("the resource no longer exists")

// affectedOne turns an Exec result into ErrNotFound when it matched no row,
// so a write against a vanished row records no change.
func affectedOne(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// withTx runs fn inside a transaction: commit when fn returns nil, roll back
// when it errors. Every multi-statement write in this package goes through
// here so no path can forget the rollback. The BEGIN, including any
// connection the pool has to dial for it, honours ctx, and database/sql rolls
// the transaction back when ctx ends, so the statements fn runs stop with it.
//
// Under Transact, on the same pool, fn joins the transaction ctx carries
// instead: it commits or rolls back with the whole request.
func withTx(ctx context.Context, db *sql.DB, fn func(tx *sql.Tx) error) error {
	if a, ok := ctx.Value(ambientTxKey{}).(*ambientTx); ok && a.db == db {
		return fn(a.tx)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

type ambientTxKey struct{}

// ambientTx is the transaction Transact runs a request's writes in.
type ambientTx struct {
	db *sql.DB
	tx *sql.Tx
}

// Transact returns a dav.Server Transact for db: it runs apply with one
// transaction that every withTx on db under its ctx joins, and commits it
// only when apply reports success. A PROPPATCH's handlers (calendar and
// address-book columns, dead and per-user properties) so take effect
// together or not at all (review-2026-12 D4).
func Transact(db *sql.DB) func(ctx context.Context, apply func(ctx context.Context) (bool, error)) error {
	return func(ctx context.Context, apply func(ctx context.Context) (bool, error)) error {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		ok, err := apply(context.WithValue(ctx, ambientTxKey{}, &ambientTx{db: db, tx: tx}))
		if err != nil || !ok {
			return err
		}
		return tx.Commit()
	}
}
