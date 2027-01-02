package netutil

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
)

// ErrNotPublic is returned by SafeDialContext for a host with an address that
// is not publicly routable.
var ErrNotPublic = errors.New("request to private/internal address denied")

func prefixes(ss ...string) []netip.Prefix {
	out := make([]netip.Prefix, len(ss))
	for i, s := range ss {
		out[i] = netip.MustParsePrefix(s)
	}
	return out
}

var (
	// refusedV4 is the IANA IPv4 special-purpose registry, without the
	// globally reachable entries.
	refusedV4 = prefixes(
		"0.0.0.0/8",       // "this network"; 0.0.0.0 reaches the local host
		"10.0.0.0/8",      // private
		"100.64.0.0/10",   // carrier-grade NAT (RFC 6598)
		"127.0.0.0/8",     // loopback
		"169.254.0.0/16",  // link-local (cloud metadata)
		"172.16.0.0/12",   // private
		"192.0.0.0/24",    // IETF protocol assignments
		"192.0.2.0/24",    // documentation
		"192.88.99.0/24",  // former 6to4 relays
		"192.168.0.0/16",  // private
		"198.18.0.0/15",   // benchmarking
		"198.51.100.0/24", // documentation
		"203.0.113.0/24",  // documentation
		"224.0.0.0/4",     // multicast
		"240.0.0.0/4",     // reserved, broadcast
	)
	// globalV6 is the only range IANA has allocated for global unicast.
	// Everything outside it (loopback, unspecified, unique-local, link-local,
	// multicast, IPv4-compatible/-translated forms) is refused.
	globalV6  = netip.MustParsePrefix("2000::/3")
	refusedV6 = prefixes(
		"2001::/23",     // IETF protocol assignments, incl. Teredo
		"2001:db8::/32", // documentation
		"3fff::/20",     // documentation
	)
	sixToFour = netip.MustParsePrefix("2002::/16")
	nat64     = netip.MustParsePrefix("64:ff9b::/96")
)

func containsAny(ps []netip.Prefix, a netip.Addr) bool {
	for _, p := range ps {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// IsPublicAddr reports whether a is a publicly routable unicast address. It is
// the one check for outbound requests to user-supplied hosts, in the API and
// in dansal-web (#2434). IPv6 forms that carry an IPv4 address (mapped, NAT64,
// 6to4) are judged by that address.
func IsPublicAddr(a netip.Addr) bool {
	// Prefix.Contains is false for zoned addresses, so drop the zone first.
	a = a.WithZone("").Unmap()
	if !a.IsValid() {
		return false
	}
	if a.Is4() {
		return !containsAny(refusedV4, a)
	}
	b := a.As16()
	switch {
	case nat64.Contains(a):
		return IsPublicAddr(netip.AddrFrom4([4]byte(b[12:16])))
	case sixToFour.Contains(a):
		return IsPublicAddr(netip.AddrFrom4([4]byte(b[2:6])))
	}
	return globalV6.Contains(a) && !containsAny(refusedV6, a)
}

// IsPublicIP is IsPublicAddr for a net.IP.
func IsPublicIP(ip net.IP) bool {
	a, ok := netip.AddrFromSlice(ip)
	return ok && IsPublicAddr(a)
}

// SafeDialContext is a DialContext for clients that fetch user-supplied URLs.
// It resolves the host, refuses it when any address is not public, and dials
// exactly the checked addresses, so DNS rebinding can't slip in another one.
// Redirects are covered as well, as they go through the same dialer.
func SafeDialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	for _, ip := range ips {
		if !IsPublicIP(ip.IP) {
			return nil, fmt.Errorf("%w: %s", ErrNotPublic, host)
		}
	}
	return DialAddrsInTurn(ctx, network, port, ips, (&net.Dialer{}).DialContext)
}
