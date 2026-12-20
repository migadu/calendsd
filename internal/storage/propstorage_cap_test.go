package storage_test

import (
	"encoding/xml"
	"fmt"
	"strings"
	"testing"

	"github.com/migadu/calendsd/internal/dav"
	"github.com/migadu/calendsd/internal/storage"
	"github.com/migadu/calendsd/internal/storage/storagetest"
)

// Dead properties are outside the quota, so one resource holds at most a
// hundred, of 64 KiB together. Before the caps a PROPPATCH stored any number
// of any size (review-2026-12 P1).
func TestDeadPropertiesAreCapped(t *testing.T) {
	db := storagetest.NewDB(t, "calserver_b_propstorage_cap")
	store := &storage.PropertyStorage{DB: db, MaxProps: 100, MaxBytes: 64 << 10}
	const path = "calendars/a/x"
	patch := func(values map[xml.Name]any) (map[xml.Name]int, bool) {
		pp := dav.NewPropPatch(values)
		if err := store.PropPatch(t.Context(), path, pp); err != nil {
			t.Fatal(err)
		}
		return pp.Commit()
	}
	name := func(i int) xml.Name { return xml.Name{Space: "urn:x", Local: fmt.Sprintf("p%d", i)} }
	stored := func() (n int) {
		if err := db.QueryRow(`SELECT count(*) FROM propertystorage WHERE path = $1`, path).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	big := map[xml.Name]any{name(0): strings.Repeat("v", 70<<10)}
	if res, ok := patch(big); ok || res[name(0)] != 507 {
		t.Errorf("a 70 KiB value: %v, %v", res, ok)
	}
	many := map[xml.Name]any{}
	for i := range 101 {
		many[name(i)] = "v"
	}
	if res, ok := patch(many); ok || res[name(0)] != 507 {
		t.Errorf("101 properties: ok %v, status %d", ok, res[name(0)])
	}
	if n := stored(); n != 0 {
		t.Errorf("%d properties stored by refused patches", n)
	}

	delete(many, name(100))
	if _, ok := patch(many); !ok {
		t.Fatal("100 short properties were refused")
	}
	if res, ok := patch(map[xml.Name]any{name(100): "v", name(101): "v", name(0): nil}); ok || res[name(100)] != 507 || res[name(0)] != 424 {
		t.Errorf("a 101st property: %v, %v", res, ok)
	}
	// One already past the caps (stored before them) can still be trimmed.
	mustExec(t, db, `INSERT INTO propertystorage (path, name, valuetype, value) VALUES ('calendars/a/x', '{urn:x}old', 1, 'v')`)
	if _, ok := patch(map[xml.Name]any{name(0): nil, name(1): nil}); !ok {
		t.Error("removing properties from a resource past the cap was refused")
	}
	if n := stored(); n != 99 {
		t.Errorf("%d properties stored, want 99", n)
	}

	// Past the count cap from before: a patch that adds no property goes
	// through, one that adds one is refused.
	mustExec(t, db, `INSERT INTO propertystorage (path, name, valuetype, value)
SELECT 'calendars/a/x', '{urn:x}legacy' || g, 1, 'v' FROM generate_series(1, 10) g`)
	if _, ok := patch(map[xml.Name]any{name(2): "w"}); !ok {
		t.Error("changing a value without growing a resource past the cap was refused")
	}
	if res, ok := patch(map[xml.Name]any{name(200): "v"}); ok || res[name(200)] != 507 {
		t.Errorf("a new property on a resource past the cap: %v, %v", res, ok)
	}
}
