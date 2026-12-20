package push

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"
)

// sendTimeout bounds one delivery to a push service.
const sendTimeout = 30 * time.Second

// internalPrefixes are ranges net/netip does not class as private or
// link-local but that reach internal hosts all the same, or carry an IPv4
// address that might (review-2026-12 A4):
var internalPrefixes = []netip.Prefix{
	netip.MustParsePrefix("100.64.0.0/10"),  // RFC 6598 shared address space (CGNAT)
	netip.MustParsePrefix("192.0.0.0/24"),   // RFC 6890 IETF protocol assignments
	netip.MustParsePrefix("198.18.0.0/15"),  // RFC 2544 benchmarking
	netip.MustParsePrefix("240.0.0.0/4"),    // reserved, and broadcast
	netip.MustParsePrefix("64:ff9b::/96"),   // RFC 6052 NAT64: 64:ff9b::a9fe:a9fe is 169.254.169.254
	netip.MustParsePrefix("64:ff9b:1::/48"), // RFC 8215 local-use NAT64
	netip.MustParsePrefix("2002::/16"),      // RFC 3056 6to4, an IPv4 address in bits 16-47
	netip.MustParsePrefix("2001::/32"),      // RFC 4380 Teredo, an obfuscated IPv4 address
}

// publicAddr reports whether a push service may live at addr: anything but
// loopback, private, link-local, multicast or unspecified addresses and the
// internalPrefixes, so a subscriber cannot aim the server's requests at its
// own network.
func publicAddr(addr netip.Addr) bool {
	addr = addr.Unmap()
	if !addr.IsValid() || !addr.IsGlobalUnicast() || addr.IsPrivate() {
		return false
	}
	for _, p := range internalPrefixes {
		if p.Contains(addr) {
			return false
		}
	}
	return true
}

// validatePushResource checks a subscriber-supplied endpoint before it is
// stored: https only, no credentials, and not a literal internal address or
// localhost. Hostnames are checked again at dial time (pushClient), after
// resolution, so DNS cannot be used to get around this.
func validatePushResource(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return errors.New("push-resource must be an https URL")
	}
	host := u.Hostname()
	if addr, err := netip.ParseAddr(host); err == nil && !publicAddr(addr) {
		return errors.New("push-resource must not point at an internal address")
	}
	if strings.EqualFold(host, "localhost") || strings.HasSuffix(strings.ToLower(host), ".localhost") {
		return errors.New("push-resource must not point at an internal address")
	}
	return nil
}

// pushClient delivers to push services. It refuses to connect to internal
// addresses (checked on the resolved address, per connection), and neither
// follows redirects nor uses an environment proxy, either of which would
// bypass that check.
var pushClient = &http.Client{
	Timeout: sendTimeout,
	Transport: &http.Transport{
		DialContext: (&net.Dialer{
			Timeout: 10 * time.Second,
			Control: func(_, address string, _ syscall.RawConn) error {
				ap, err := netip.ParseAddrPort(address)
				if err != nil || !publicAddr(ap.Addr()) {
					return fmt.Errorf("push: refusing to connect to internal address %s", address)
				}
				return nil
			},
		}).DialContext,
		TLSHandshakeTimeout: 10 * time.Second,
		ForceAttemptHTTP2:   true,
	},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}
