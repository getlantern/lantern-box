package meek

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"syscall"
	"time"
)

const destinationDialTimeout = 10 * time.Second

// errDestinationNotPublic marks a destination address that is invalid, not
// public, or one of this host's own.
var errDestinationNotPublic = errors.New("destination is not a public address")

// nonPublicIPv4 lists the special-purpose, multicast and platform ranges
// refused as destinations.
var nonPublicIPv4 = []netip.Prefix{
	// "This network"; Linux delivers 0.0.0.0 to the local host.
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("10.0.0.0/8"),
	// Shared address space (RFC 6598), where carriers and cloud providers put
	// internal services.
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("127.0.0.0/8"),
	// Link-local, which holds the cloud metadata address 169.254.169.254.
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("172.16.0.0/12"),
	// IETF protocol assignments.
	netip.MustParsePrefix("192.0.0.0/24"),
	// Documentation (RFC 5737).
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	// 6to4 relay anycast (deprecated by RFC 7526).
	netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("192.168.0.0/16"),
	// Benchmarking (RFC 2544).
	netip.MustParsePrefix("198.18.0.0/15"),
	// Multicast.
	netip.MustParsePrefix("224.0.0.0/4"),
	// Reserved, including limited broadcast.
	netip.MustParsePrefix("240.0.0.0/4"),
	// Azure platform services, reachable only from inside a VM despite the
	// public range.
	netip.MustParsePrefix("168.63.129.16/32"),
}

// IANA allocates global unicast addresses only from 2000::/3.
var globalUnicastIPv6 = netip.MustParsePrefix("2000::/3")

var nonPublicIPv6 = []netip.Prefix{
	// IETF protocol assignments, which include Teredo and benchmarking.
	netip.MustParsePrefix("2001::/23"),
	// Documentation (RFC 3849, RFC 9637).
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("3fff::/20"),
	// 6to4, which embeds an arbitrary IPv4 address.
	netip.MustParsePrefix("2002::/16"),
}

// nat64Prefix is the well-known NAT64 prefix (RFC 6052): a translator forwards
// such an address to the IPv4 address in its last four bytes.
var nat64Prefix = netip.MustParsePrefix("64:ff9b::/96")

// effectiveAddr removes addr's zone and extracts the IPv4 address from an
// IPv4-mapped address or one in the well-known NAT64 prefix.
func effectiveAddr(addr netip.Addr) netip.Addr {
	// A prefix never contains a zoned address, so the zone has to go first.
	addr = addr.Unmap().WithZone("")
	if nat64Prefix.Contains(addr) {
		raw := addr.As16()
		return netip.AddrFrom4([4]byte(raw[12:]))
	}
	return addr
}

// isPublic reports whether addr, as returned by effectiveAddr, passes the
// public-address filter.
func isPublic(addr netip.Addr) bool {
	contains := func(prefix netip.Prefix) bool { return prefix.Contains(addr) }
	if addr.Is4() {
		return !slices.ContainsFunc(nonPublicIPv4, contains)
	}
	return globalUnicastIPv6.Contains(addr) && !slices.ContainsFunc(nonPublicIPv6, contains)
}

// destinationGuard refuses connections to addresses that are not public or that
// are assigned to one of this host's interfaces.
type destinationGuard struct {
	localAddrs func() ([]net.Addr, error)
}

// control is a net.Dialer.Control hook: it runs on the resolved address of each
// connection attempt, just before connect.
func (g destinationGuard) control(_, address string, _ syscall.RawConn) error {
	addrPort, err := netip.ParseAddrPort(address)
	if err != nil {
		return fmt.Errorf("%w: %s", errDestinationNotPublic, address)
	}
	addr := effectiveAddr(addrPort.Addr())
	if !isPublic(addr) {
		return fmt.Errorf("%w: %s", errDestinationNotPublic, addr)
	}
	local, err := g.localAddrs()
	if err != nil {
		return fmt.Errorf("list local addresses: %w", err)
	}
	for _, l := range local {
		var ip net.IP
		switch l := l.(type) {
		case *net.IPNet:
			ip = l.IP
		case *net.IPAddr:
			ip = l.IP
		}
		if localAddr, ok := netip.AddrFromSlice(ip); ok && effectiveAddr(localAddr) == addr {
			return fmt.Errorf("%w: %s is this host", errDestinationNotPublic, addr)
		}
	}
	return nil
}

// newPublicDialer returns a dialer that connects only to public addresses other
// than this host's own. A nil resolver uses net.DefaultResolver.
func newPublicDialer(resolver *net.Resolver, localAddrs func() ([]net.Addr, error)) *net.Dialer {
	return &net.Dialer{
		Timeout:  destinationDialTimeout,
		Resolver: resolver,
		Control:  destinationGuard{localAddrs: localAddrs}.control,
	}
}
