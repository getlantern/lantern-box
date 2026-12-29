package meek

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/miekg/dns"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func noLocalAddrs() ([]net.Addr, error) { return nil, nil }

func TestDestinationGuard_RefusesNonPublicAddresses(t *testing.T) {
	guard := destinationGuard{localAddrs: noLocalAddrs}
	for class, addresses := range map[string][]string{
		"loopback":            {"127.0.0.1:2019", "127.255.255.254:80", "[::1]:80"},
		"IPv4-mapped":         {"[::ffff:127.0.0.1]:80", "[::ffff:10.0.0.1]:80"},
		"link-local":          {"169.254.169.254:80", "169.254.0.1:80", "[fe80::1]:80", "[fe80::1%eth0]:80"},
		"RFC 1918":            {"10.0.0.1:80", "172.16.0.1:80", "172.31.255.255:80", "192.168.1.1:80"},
		"CGNAT":               {"100.64.0.1:80", "100.100.100.200:80", "100.127.255.255:80"},
		"IPv6 unique local":   {"[fc00::1]:80", "[fd00:ec2::254]:80"},
		"IPv6 outside global": {"[5f00::1]:80", "[100:0:0:1::1]:80", "[::2]:80", "[4000::1]:80"},
		"IPv6 transition":     {"[2001::1]:80", "[2002:a00:1::1]:80", "192.88.99.1:80"},
		"unspecified":         {"0.0.0.0:80", "[::]:80"},
		"multicast":           {"224.0.0.1:80", "239.255.255.250:1900", "[ff02::1]:80"},
		"this network":        {"0.1.2.3:80"},
		"reserved":            {"240.0.0.1:80", "255.255.255.255:80"},
		"benchmarking":        {"198.18.0.1:80", "[2001:2::1]:80"},
		"documentation":       {"192.0.2.1:80", "198.51.100.1:80", "203.0.113.1:80", "[2001:db8::1]:80", "[3fff::1]:80"},
		"discard-only":        {"[100::1]:80"},
		"protocol assignment": {"192.0.0.8:80"},
		"platform endpoint":   {"168.63.129.16:80"},
		"NAT64 of non-public": {"[64:ff9b::a00:1]:80", "[64:ff9b::7f00:1]:80", "[64:ff9b:1::1]:80"},
		"site-local":          {"[fec0::1]:80", "[fec0::1%eth0]:80"},
		"zoned":               {"[2001:db8::1%eth0]:80", "[64:ff9b::a00:1%eth0]:80"},
		"not an address":      {"localhost:80", ""},
	} {
		t.Run(class, func(t *testing.T) {
			for _, address := range addresses {
				assert.ErrorIs(t, guard.control("tcp", address, nil), errDestinationNotPublic, address)
			}
		})
	}
}

func TestDestinationGuard_AllowsPublicAddresses(t *testing.T) {
	guard := destinationGuard{localAddrs: noLocalAddrs}
	for _, address := range []string{
		"8.8.8.8:443",
		"[2606:4700:4700::1111]:443",
		"[2a00:1450:4001:81b::200e]:443",
		"[2001:4860:4860::8888]:443",
		// Addresses just outside refused ranges.
		"100.63.255.255:80",
		"100.128.0.0:80",
		"172.32.0.1:80",
		"169.253.255.255:80",
		"168.63.129.17:80",
		// NAT64 form of 8.8.8.8.
		"[64:ff9b::808:808]:443",
	} {
		assert.NoError(t, guard.control("tcp", address, nil), address)
	}
}

func TestDestinationGuard_RefusesThisHostsAddresses(t *testing.T) {
	guard := destinationGuard{localAddrs: func() ([]net.Addr, error) {
		return []net.Addr{
			&net.IPNet{IP: net.ParseIP("93.184.216.34"), Mask: net.CIDRMask(24, 32)},
			&net.IPAddr{IP: net.ParseIP("2606:2800:220:1::7")},
			&net.IPNet{IP: net.ParseIP("64:ff9b::808:808"), Mask: net.CIDRMask(96, 128)},
		}, nil
	}}
	assert.ErrorIs(t, guard.control("tcp", "[64:ff9b::808:808]:8080", nil), errDestinationNotPublic, "a NAT64 address of this host")
	assert.ErrorIs(t, guard.control("tcp", "93.184.216.34:8080", nil), errDestinationNotPublic)
	assert.ErrorIs(t, guard.control("tcp", "[2606:2800:220:1::7]:8080", nil), errDestinationNotPublic)
	assert.ErrorIs(t, guard.control("tcp", "[2606:2800:220:1::7%eth0]:8080", nil), errDestinationNotPublic)
	assert.ErrorIs(t, guard.control("tcp", "[64:ff9b::5db8:d822]:8080", nil), errDestinationNotPublic, "NAT64 form of 93.184.216.34")
	assert.NoError(t, guard.control("tcp", "93.184.216.35:8080", nil), "another host on the same subnet")
}

func TestDestinationGuard_RefusesWhenLocalAddressesAreUnknown(t *testing.T) {
	guard := destinationGuard{localAddrs: func() ([]net.Addr, error) {
		return nil, errors.New("no netlink")
	}}
	assert.Error(t, guard.control("tcp", "8.8.8.8:443", nil))
}

type connectionCounter struct {
	listener net.Listener
	accepted atomic.Int32
}

func newConnectionCounter(t *testing.T) *connectionCounter {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	counter := &connectionCounter{listener: listener}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			counter.accepted.Add(1)
			_ = conn.Close()
		}
	}()
	t.Cleanup(func() { _ = listener.Close() })
	return counter
}

func (c *connectionCounter) port() string {
	_, port, _ := net.SplitHostPort(c.listener.Addr().String())
	return port
}

// resolverAnswering returns a resolver whose every A query yields a and whose
// other queries yield no records, served in memory.
func resolverAnswering(a netip.Addr) *net.Resolver {
	return &net.Resolver{
		PreferGo: true,
		Dial: func(context.Context, string, string) (net.Conn, error) {
			client, server := net.Pipe()
			go func() {
				defer server.Close()
				// A non-packet conn makes the resolver use DNS-over-TCP framing.
				var length [2]byte
				if _, err := io.ReadFull(server, length[:]); err != nil {
					return
				}
				packed := make([]byte, binary.BigEndian.Uint16(length[:]))
				if _, err := io.ReadFull(server, packed); err != nil {
					return
				}
				var query dns.Msg
				if err := query.Unpack(packed); err != nil || len(query.Question) != 1 {
					return
				}
				reply := new(dns.Msg).SetReply(&query)
				if question := query.Question[0]; question.Qtype == dns.TypeA {
					reply.Answer = append(reply.Answer, &dns.A{
						Hdr: dns.RR_Header{Name: question.Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60},
						A:   a.AsSlice(),
					})
				}
				packed, err := reply.Pack()
				if err != nil {
					return
				}
				_, _ = server.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(packed))), packed...))
			}()
			return client, nil
		},
	}
}

func TestPublicDialer_RefusesHostnameResolvingToNonPublicAddress(t *testing.T) {
	target := newConnectionCounter(t)
	dialer := newPublicDialer(resolverAnswering(netip.MustParseAddr("127.0.0.1")), noLocalAddrs)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort("public-looking.example", target.port()))
	if err == nil {
		_ = conn.Close()
	}
	require.ErrorIs(t, err, errDestinationNotPublic)
	assert.Zero(t, target.accepted.Load(), "the refused address must not be connected to")
}

func TestPublicDialer_RefusesLiteralNonPublicAddress(t *testing.T) {
	target := newConnectionCounter(t)
	dialer := newPublicDialer(nil, noLocalAddrs)

	conn, err := dialer.DialContext(context.Background(), "tcp", target.listener.Addr().String())
	if err == nil {
		_ = conn.Close()
	}
	require.ErrorIs(t, err, errDestinationNotPublic)
	assert.Zero(t, target.accepted.Load(), "the refused address must not be connected to")
}
