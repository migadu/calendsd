package auth

import (
	"fmt"
	"testing"
	"time"
)

// Parallel requests on one nonce arrive out of order; each count is
// accepted once, within a window below the highest. Requiring every count
// to exceed the last answered such requests 401 (review-2026-12 A8).
func TestNonceCountWindow(t *testing.T) {
	b := &DigestBackend{}
	issued := time.Now()
	use := func(nc int) bool { return b.advanceNonceCount("n", fmt.Sprintf("%08x", nc), issued) }
	for _, tc := range []struct {
		nc   int
		want bool
	}{
		{1, true}, {3, true}, {2, true}, // 2 after 3: out of order, first use
		{2, false}, {3, false}, {1, false}, // replays
		{100, true},
		{40, true},  // within 64 of the highest
		{36, false}, // more than 64 below: too old to tell
		{40, false},
		{101, true},
	} {
		if got := use(tc.nc); got != tc.want {
			t.Errorf("nc %d = %v, want %v", tc.nc, got, tc.want)
		}
	}
}
