package fetch

import (
	"errors"
	"net"
	"net/netip"
	"syscall"
)

// ErrPrivateAddress: the connection was refused because its address is not
// on the public internet (config.Config.DenyPrivateFetches).
var ErrPrivateAddress = errors.New("the address is not on the public internet")

// nonPublic are the ranges refused besides what netip classifies as
// loopback, private (RFC 1918, RFC 4193 ULA), link-local, multicast,
// unspecified or not global unicast (broadcast).
var nonPublic = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),       // "this network" (RFC 1122)
	netip.MustParsePrefix("100.64.0.0/10"),   // shared address space, CGNAT (RFC 6598)
	netip.MustParsePrefix("192.0.0.0/24"),    // IETF protocol assignments (RFC 6890)
	netip.MustParsePrefix("198.18.0.0/15"),   // benchmarking (RFC 2544)
	netip.MustParsePrefix("240.0.0.0/4"),     // reserved (RFC 1112)
	netip.MustParsePrefix("64:ff9b:1::/48"),  // local-use NAT64 (RFC 8215)
	netip.MustParsePrefix("2001:db8::/32"),   // documentation (RFC 3849)
	netip.MustParsePrefix("fec0::/10"),       // deprecated site-local (RFC 3879)
	netip.MustParsePrefix("2002::/16"),       // 6to4: embeds any IPv4 address (RFC 3056)
	netip.MustParsePrefix("2001::/32"),       // Teredo: embeds any IPv4 address (RFC 4380)
	netip.MustParsePrefix("100::/64"),        // discard-only (RFC 6666)
	netip.MustParsePrefix("::ffff:0:0:0/96"), // IPv4-translated (RFC 2765)
}

// nat64 is the well-known NAT64 prefix (RFC 6052): the last 32 bits are an
// IPv4 address, checked like one.
var nat64 = netip.MustParsePrefix("64:ff9b::/96")

// isPublic reports whether a is an address on the public internet. IPv4
// addresses written as IPv6 (::ffff:a.b.c.d, or through NAT64) are checked
// as the IPv4 address they reach.
func isPublic(a netip.Addr) bool {
	a = a.WithZone("").Unmap()
	if a.Is6() && nat64.Contains(a) {
		b := a.As16()
		a = netip.AddrFrom4([4]byte(b[12:]))
	}
	if !a.IsValid() || !a.IsGlobalUnicast() || a.IsPrivate() || a.IsLoopback() || a.IsLinkLocalUnicast() ||
		a.IsMulticast() || a.IsUnspecified() {
		return false
	}
	for _, p := range nonPublic {
		if p.Contains(a) {
			return false
		}
	}
	return true
}

// refusePrivate is a net.Dialer Control hook: it runs for every
// connection, after name resolution, with the address actually dialled.
// That covers every redirect hop and a name that resolves to a private
// address (also one that changes between lookups, DNS rebinding).
func refusePrivate(_, address string, _ syscall.RawConn) error {
	if ap, err := netip.ParseAddrPort(address); err == nil && dialAllowed(ap) {
		return nil
	}
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		host = address
	}
	return &reasonError{msg: "refused to connect to " + host + ": " + ErrPrivateAddress.Error(), target: ErrPrivateAddress}
}

// dialAllowed decides for refusePrivate. Tests replace it, since every test
// server listens on loopback.
var dialAllowed = func(ap netip.AddrPort) bool { return isPublic(ap.Addr()) }
