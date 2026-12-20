package admin

import (
	"net/http/httptest"
	"testing"

	"github.com/migadu/calendsd/internal/dav"
)

// A simulation of principals/admin shows what calendsd grants that
// principal; only the panel's own whole-tree view runs with every
// privilege. When calendsd stopped granting principals/admin anything, the
// panel kept granting it in simulations too (review of review-2026-12 O3).
func TestSimulationAndAdminViewAreSeparate(t *testing.T) {
	a := testAppB()
	factory, _ := newMockSimulatorEnv()
	var simulated []string
	views := 0
	a.NewSimulator = func(principal string) *dav.Server {
		simulated = append(simulated, principal)
		return factory(principal)
	}
	a.NewAdminView = func() *dav.Server {
		views++
		return factory(ViewPrincipal)
	}
	r := httptest.NewRequest("GET", "/simulate?principal=principals/admin&path=/calendars/alice/default", nil)
	if _, err := a.simulateData(r); err != nil {
		t.Fatal(err)
	}
	if len(simulated) != 1 || simulated[0] != "principals/admin" {
		t.Errorf("simulations ran as %v, want once as the requested principal", simulated)
	}
	if views != 1 {
		t.Errorf("the effective-ACL view was built %d times through NewAdminView, want 1", views)
	}
}
