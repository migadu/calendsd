package quota

import (
	"testing"
)

// A size too large for its suffix is refused, not wrapped into another
// number.
func TestParseSizeDoesNotOverflow(t *testing.T) {
	for _, s := range []string{"20000000000G", "9223372036854775807K", "99999999999999999999"} {
		if n, err := ParseSize(s); err == nil {
			t.Errorf("ParseSize(%q) = %d, want an error", s, n)
		}
	}
	if n, err := ParseSize("100G"); err != nil || n != 100<<30 {
		t.Errorf("ParseSize(100G) = %d, %v", n, err)
	}
}
