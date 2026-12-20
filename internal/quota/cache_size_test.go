package quota

import "testing"

// SetCacheAccounts bounds the remembered accounts; unset, the default.
func TestCacheAccountsSetting(t *testing.T) {
	e := New(DefaultLimits(), nil)
	if got := e.maxAccounts(); got != maxAccounts {
		t.Errorf("default = %d, want %d", got, maxAccounts)
	}
	if got := e.SetCacheAccounts(50000).maxAccounts(); got != 50000 {
		t.Errorf("configured = %d, want 50000", got)
	}
}
