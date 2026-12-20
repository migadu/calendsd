package storage

import (
	"context"
	"database/sql"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/migadu/calendsd/internal/dav"
	davxml "github.com/migadu/calendsd/internal/dav/xml"
)

type xmlName = xml.Name

// Property storage value types of the sabre-derived propertystorage table
// (docs/design/PLAN.md §5). Type 3 (PHP-serialized objects) is
// language-specific: never written, treated as opaque on read.
const (
	vtString = 1
	vtXML    = 2
	vtObject = 3
)

// PropertyStorage persists arbitrary dead properties in the propertystorage
// table, limited to the value types 1 (string) and 2 (XML).
type PropertyStorage struct {
	DB *sql.DB
	// MaxProps and MaxBytes bound one resource's dead properties ([limits]
	// max_dead_properties, max_dead_property_bytes); zero leaves that
	// bound off.
	MaxProps, MaxBytes int
}

var _ dav.PropStorageBackend = (*PropertyStorage)(nil)

var _ dav.PropPrefetcher = (*PropertyStorage)(nil)

func (p *PropertyStorage) PropFind(ctx context.Context, path string, pf *dav.PropFind) error {
	rows, err := p.DB.QueryContext(ctx,
		`SELECT name, value, valuetype FROM propertystorage WHERE path = $1`, path)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		var value []byte
		var valuetype sql.NullInt64
		if err := rows.Scan(&name, &value, &valuetype); err != nil {
			return err
		}
		if prop, ok := storedProp(name, value, valuetype.Int64); ok {
			pf.Set(prop.Name, prop.Value, http.StatusOK)
		}
	}
	return rows.Err()
}

// PropFindMany reads the stored properties of many paths in one query.
// Implements dav.PropPrefetcher, for the Depth:1 listings and reports that
// otherwise read propertystorage once per node.
func (p *PropertyStorage) PropFindMany(ctx context.Context, paths []string) (map[string][]dav.StoredProp, error) {
	rows, err := p.DB.QueryContext(ctx,
		`SELECT path, name, value, valuetype FROM propertystorage WHERE path = ANY($1)`, paths)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]dav.StoredProp{}
	for rows.Next() {
		var path, name string
		var value []byte
		var valuetype sql.NullInt64
		if err := rows.Scan(&path, &name, &value, &valuetype); err != nil {
			return nil, err
		}
		if prop, ok := storedProp(name, value, valuetype.Int64); ok {
			out[path] = append(out[path], prop)
		}
	}
	return out, rows.Err()
}

// storedProp turns a propertystorage row into the property a PropFind
// serves: false for a name that cannot round-trip (not clark) or a value
// type this server does not read (PHP-serialized objects left by sabre/dav,
// docs/design/PLAN.md §5).
func storedProp(name string, value []byte, valuetype int64) (dav.StoredProp, bool) {
	xmlName, err := davxml.ParseClark(name)
	if err != nil {
		return dav.StoredProp{}, false
	}
	switch valuetype {
	case vtString:
		return dav.StoredProp{Name: xmlName, Value: string(value)}, true
	case vtXML:
		return dav.StoredProp{Name: xmlName, Value: davxml.Raw(value)}, true
	}
	return dav.StoredProp{}, false
}

// Dead properties are not charged to the quota, so what one resource may
// hold is capped (PropertyStorage.MaxProps, MaxBytes): a number of
// properties and their bytes, name and value (review-2026-12 P1). Clients
// store a handful of short values (a colour, an order, calweb's
// preferences); the default caps are far above that.

// errDeadPropsFull refuses a PROPPATCH that would take a resource past the
// dead-property caps.
var errDeadPropsFull = errors.New("dead properties over the per-resource cap")

func (p *PropertyStorage) PropPatch(ctx context.Context, path string, pp *dav.PropPatch) error {
	pp.HandleRemaining(func(values map[xmlName]any) (map[xmlName]int, bool) {
		// PROPPATCH is all-or-nothing (RFC 4918 §9.2): apply every property
		// write in one transaction so a failure midway leaves nothing
		// half-committed.
		err := withTx(ctx, p.DB, func(tx *sql.Tx) error {
			// Serializes PROPPATCHes of one path, so two cannot each pass
			// the cap check below without seeing the other.
			if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('propertystorage:' || $1, 0))`, path); err != nil {
				return err
			}
			usage := func() (count, size int64, err error) {
				err = tx.QueryRowContext(ctx, `
SELECT count(*), coalesce(sum(octet_length(name) + octet_length(value)), 0)
  FROM propertystorage WHERE path = $1`, path).Scan(&count, &size)
				return count, size, err
			}
			countBefore, sizeBefore, err := usage()
			if err != nil {
				return err
			}
			for name, value := range values {
				clark := davxml.Clark(name)
				if value == nil {
					if _, err := tx.ExecContext(ctx,
						`DELETE FROM propertystorage WHERE path = $1 AND name = $2`,
						path, clark); err != nil {
						return err
					}
					continue
				}
				var stored []byte
				valuetype := vtString
				switch v := value.(type) {
				case string:
					stored = []byte(v)
				case []byte:
					// A raw XML fragment from the PROPPATCH body.
					stored, valuetype = v, vtXML
				default:
					return fmt.Errorf("unsupported property value type %T", value)
				}
				if _, err := tx.ExecContext(ctx, `
INSERT INTO propertystorage (path, name, valuetype, value) VALUES ($1, $2, $3, $4)
ON CONFLICT (path, name) DO UPDATE SET valuetype = $3, value = $4`,
					path, clark, valuetype, stored); err != nil {
					return err
				}
			}
			// A patch is refused only for taking a resource past a cap, or
			// further past it: one already past the caps from before can be
			// trimmed, and change what does not grow it.
			count, size, err := usage()
			if err != nil {
				return err
			}
			if (p.MaxProps > 0 && count > int64(p.MaxProps) && count > countBefore) ||
				(p.MaxBytes > 0 && size > int64(p.MaxBytes) && size > sizeBefore) {
				return errDeadPropsFull
			}
			return nil
		})
		if errors.Is(err, errDeadPropsFull) {
			// 507 for what would be stored, 424 for the rest (RFC 4918 §9.2.1).
			statuses := make(map[xmlName]int, len(values))
			for name, value := range values {
				statuses[name] = http.StatusFailedDependency
				if value != nil {
					statuses[name] = http.StatusInsufficientStorage
				}
			}
			return statuses, false
		}
		if err != nil {
			// A storage failure, not a refusal: 500, where nil, false
			// answered 403 (review-2026-12 D4).
			statuses := make(map[xmlName]int, len(values))
			for name := range values {
				statuses[name] = http.StatusInternalServerError
			}
			return statuses, false
		}
		return nil, true
	})
	return nil
}

func (p *PropertyStorage) Delete(ctx context.Context, path string) error {
	_, err := p.DB.ExecContext(ctx,
		`DELETE FROM propertystorage WHERE path = $1 OR path LIKE $2 ESCAPE '\'`,
		path, escapeLike(path)+"/%")
	return err
}

// Move renames the exact path and all children in one statement, so a
// failure cannot leave the property subtree half-renamed.
func (p *PropertyStorage) Move(ctx context.Context, source, destination string) error {
	_, err := p.DB.ExecContext(ctx, `
UPDATE propertystorage SET path = $2 || substr(path, length($1) + 1)
 WHERE path = $1 OR path LIKE $3 ESCAPE '\'`,
		source, destination, escapeLike(source)+"/%")
	return err
}

func escapeLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}
