package push

import (
	"net/netip"
	"testing"
)

// Ranges that reach internal hosts though net/netip does not class them as
// private: NAT64 and 6to4 carry an IPv4 address (on a NAT64 host
// 64:ff9b::a9fe:a9fe reaches 169.254.169.254), and several IPv4 blocks are
// reserved. They passed the filter (review-2026-12 A4).
func TestPublicAddrRefusesInternalRanges(t *testing.T) {
	for addr, public := range map[string]bool{
		"64:ff9b::a9fe:a9fe":     false,
		"64:ff9b:1::a9fe:a9fe":   false,
		"2002:a9fe:a9fe::1":      false,
		"2001:0:4136:e378::1":    false,
		"192.0.0.170":            false,
		"198.18.0.1":             false,
		"240.0.0.1":              false,
		"255.255.255.255":        false,
		"100.64.0.1":             false,
		"10.0.0.1":               false,
		"169.254.169.254":        false,
		"::ffff:169.254.169.254": false,
		"8.8.8.8":                true,
		"2a00:1450:4001::200e":   true,
		"142.250.185.78":         true,
	} {
		if got := publicAddr(netip.MustParseAddr(addr)); got != public {
			t.Errorf("publicAddr(%s) = %v, want %v", addr, got, public)
		}
	}
}
