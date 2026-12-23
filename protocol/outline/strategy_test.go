package outline

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"

	"github.com/sagernet/sing-box/log"
	"golang.getoutline.org/sdk/dns"
	"golang.org/x/net/dns/dnsmessage"

	"github.com/getlantern/lantern-box/option"
)

func newTestOutbound(t *testing.T, options option.OutboundOutlineOptions) *Outbound {
	t.Helper()
	out, err := NewOutbound(context.Background(), nil, log.NewNOPFactory().Logger(), "outline", options)
	if err != nil {
		t.Fatal(err)
	}
	return out.(*Outbound)
}

func firstTLSRecordLen(t *testing.T, strategy string) int {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	got := make(chan int, 1)
	go func() {
		defer close(got)
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		header := make([]byte, 5)
		if _, err := io.ReadFull(c, header); err == nil {
			got <- int(binary.BigEndian.Uint16(header[3:]))
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := newTestOutbound(t, option.OutboundOutlineOptions{Domains: []string{"example.com"}}).
		DialStrategy(ctx, strategy, netip.MustParseAddrPort(ln.Addr().String()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	go func() { _ = tls.Client(conn, &tls.Config{ServerName: "example.com"}).HandshakeContext(ctx) }()
	n, ok := <-got
	if !ok {
		t.Fatal("no TLS record arrived")
	}
	return n
}

func TestDialStrategyAppliesOnlyTheNamedStrategy(t *testing.T) {
	for strategy, want := range map[string]int{"tlsfrag:1": 1, "tlsfrag:5": 5, "split:1|tlsfrag:7": 7, "split:0,2*3|tlsfrag:4": 4} {
		if got := firstTLSRecordLen(t, strategy); got != want {
			t.Errorf("%q: first record is %d bytes, want %d", strategy, got, want)
		}
	}
	for _, strategy := range []string{"", "split:1", "disorder:1|split:200"} {
		if got := firstTLSRecordLen(t, strategy); got < 100 {
			t.Errorf("%q: first record is %d bytes, want a whole ClientHello", strategy, got)
		}
	}
}

func TestStrategiesOutsideTheAllowlistAreRefused(t *testing.T) {
	udp := ""
	o := newTestOutbound(t, option.OutboundOutlineOptions{Domains: []string{"example.com"}, UDP: &udp})
	dest := netip.MustParseAddrPort("127.0.0.1:1")
	for _, s := range []string{
		"socks5://127.0.0.1:1", "override:host=evil.example", "tlsfrag:1|socks5://127.0.0.1:1",
		"override:port=1|tlsfrag:1", "ss://x@127.0.0.1:1", "tls:sni=x.example", "quicprelude:count=1",
		"tlsfrag:x", "tlsfrag:1|", "nonsense", "split:1|disorder:1", "disorder:1|disorder:1",
		"disorder:1", "disorder:-1", "disorder:-1|split:1",
		"tlsfrag:0", "tlsfrag:1000", "tlsfrag:-1000", "split:1000", "split:0,1000,1", "split:9223372036854775807", "disorder:1|split:1000", "split:0", "split:0,3*0", "split:0*5", "split:1|tlsfrag:0",
	} {
		if conn, err := o.DialStrategy(context.Background(), s, dest); !errors.Is(err, ErrUnsupportedStrategy) {
			t.Errorf("DialStrategy(%q) = %v, %v; want ErrUnsupportedStrategy", s, conn, err)
		}
	}
	for _, s := range []string{"socks5://127.0.0.1:1", "ss://x@127.0.0.1:1", "tlsfrag:1", "socks5://127.0.0.1:1|quicprelude:count=1", "quicprelude:count=x",
		"quicprelude:count=0", "quicprelude:count=1|quicprelude:count=1", "quicprelude:mode=random&length=1473", "quicprelude:mode=random&length=999999999"} {
		if conn, err := o.ListenPacketStrategy(context.Background(), s, dest); !errors.Is(err, ErrUnsupportedStrategy) {
			t.Errorf("ListenPacketStrategy(%q) = %v, %v; want ErrUnsupportedStrategy", s, conn, err)
		}
	}
}

// quicInitial returns a QUIC v1 Initial of 1200 bytes, the shortest that
// quicprelude sends preludes ahead of.
func quicInitial() []byte {
	p := make([]byte, 1200)
	p[0] = 0xc3
	binary.BigEndian.PutUint32(p[1:], 1)
	p[5] = 8
	return p
}

func TestListenPacketStrategyIgnoresTheUDPOption(t *testing.T) {
	for _, tc := range []struct {
		strategy string
		preludes int
	}{{"", 0}, {"quicprelude:count=1", 1}, {"quicprelude:count=3", 3}, {"quicprelude:mode=random&length=1200", 1}} {
		t.Run(tc.strategy, func(t *testing.T) {
			sink, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			defer sink.Close()
			udp := "quicprelude:count=2"
			o := newTestOutbound(t, option.OutboundOutlineOptions{Domains: []string{"example.com"}, UDP: &udp})
			pc, err := o.ListenPacketStrategy(context.Background(), tc.strategy, sink.LocalAddr().(*net.UDPAddr).AddrPort())
			if err != nil {
				t.Fatal(err)
			}
			defer pc.Close()
			want := quicInitial()
			if _, err := pc.WriteTo(want, sink.LocalAddr()); err != nil {
				t.Fatal(err)
			}
			_ = sink.SetReadDeadline(time.Now().Add(3 * time.Second))
			buf := make([]byte, 2048)
			for preludes := 0; ; preludes++ {
				n, _, err := sink.ReadFrom(buf)
				if err != nil {
					t.Fatal(err)
				}
				if bytes.Equal(buf[:n], want) {
					if preludes != tc.preludes {
						t.Fatalf("%d preludes, want %d", preludes, tc.preludes)
					}
					return
				}
			}
		})
	}
}

func resolverFunc(delay time.Duration, rcode dnsmessage.RCode, addrs ...[4]byte) dns.Resolver {
	return dns.FuncResolver(func(ctx context.Context, q dnsmessage.Question) (*dnsmessage.Message, error) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(delay):
		}
		m := &dnsmessage.Message{Header: dnsmessage.Header{RCode: rcode}}
		for _, a := range addrs {
			m.Answers = append(m.Answers, dnsmessage.Resource{Header: dnsmessage.ResourceHeader{Type: dnsmessage.TypeA}, Body: &dnsmessage.AResource{A: a}})
		}
		return m, nil
	})
}

func TestLookupIPv4(t *testing.T) {
	ok, late := [4]byte{8, 8, 8, 8}, [4]byte{9, 9, 9, 9}
	o := &Outbound{resolvers: []encryptedResolver{
		{Resolver: resolverFunc(0, dnsmessage.RCodeServerFailure)},
		{Resolver: resolverFunc(0, dnsmessage.RCodeSuccess)},
		{Resolver: resolverFunc(20*time.Millisecond, dnsmessage.RCodeSuccess, ok)},
		{Resolver: resolverFunc(time.Hour, dnsmessage.RCodeSuccess, late)},
	}}
	addrs, err := o.LookupIPv4(context.Background(), "example.com", true)
	if err != nil || len(addrs) != 1 || addrs[0] != netip.AddrFrom4(ok) {
		t.Fatalf("LookupIPv4 = %v, %v; want %v", addrs, err, ok)
	}

	o.resolvers = o.resolvers[:2]
	if addrs, err := o.LookupIPv4(context.Background(), "example.com", true); err == nil {
		t.Fatalf("LookupIPv4 = %v with no resolver answering, want an error", addrs)
	}
	for _, bogus := range [][4]byte{{127, 0, 0, 1}, {10, 10, 34, 35}, {0, 0, 0, 0}, {169, 254, 1, 1}, {100, 64, 0, 1}, {198, 18, 0, 1}, {192, 0, 2, 1}, {240, 0, 0, 1}} {
		o.resolvers = []encryptedResolver{
			{Resolver: resolverFunc(0, dnsmessage.RCodeSuccess, bogus)},
			{Resolver: resolverFunc(20*time.Millisecond, dnsmessage.RCodeSuccess, ok)},
		}
		if addrs, err := o.LookupIPv4(context.Background(), "example.com", true); err != nil || addrs[0] != netip.AddrFrom4(ok) {
			t.Errorf("with a %v answer first: %v, %v; want %v", bogus, addrs, err, ok)
		}
	}
	o.resolvers = nil
	if _, err := o.LookupIPv4(context.Background(), "example.com", true); err == nil {
		t.Fatal("LookupIPv4 succeeded with no resolvers")
	}
}

func TestLookupIPv4EndsWithItsContext(t *testing.T) {
	o := &Outbound{resolvers: []encryptedResolver{{Resolver: resolverFunc(time.Hour, dnsmessage.RCodeSuccess)}}}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := o.LookupIPv4(ctx, "example.com", true); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want DeadlineExceeded", err)
	}
}

func TestEncryptedResolversSkipPlaintext(t *testing.T) {
	d := &recordingDialer{}
	resolvers := encryptedResolvers([]option.DNSEntryConfig{
		{System: &struct{}{}},
		{UDP: &option.UDPEntryConfig{Address: "192.0.2.1"}},
		{TCP: &option.TCPEntryConfig{Address: "192.0.2.2"}},
		{HTTPS: &option.HTTPSEntryConfig{Name: "doh.example", Address: "192.0.2.3"}},
		{HTTPS: &option.HTTPSEntryConfig{Name: "doh.example", Address: "192.0.2.4:8443"}},
		{TLS: &option.TLSEntryConfig{Name: "dot.example", Address: "192.0.2.5"}},
		{HTTPS: &option.HTTPSEntryConfig{Name: "doh2.example"}},
	}, d)
	if len(resolvers) != 4 {
		t.Fatalf("%d resolvers, want 4", len(resolvers))
	}
	q, err := dns.NewQuestion("example.com", dnsmessage.TypeA)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range resolvers {
		_, _ = r.Query(context.Background(), *q)
	}
	for _, addr := range []string{"192.0.2.3:443", "192.0.2.4:8443", "192.0.2.5:853", "doh2.example:443"} {
		if !d.dialed(addr) {
			t.Errorf("%s wasn't dialed; dialed %v", addr, d.addrs)
		}
	}
}

func TestDialStrategyCarriesAFetch(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "hello") }))
	defer srv.Close()
	o := newTestOutbound(t, option.OutboundOutlineOptions{Domains: []string{"example.com"}})
	for _, strategy := range []string{"", "split:1", "split:2,20*5", "disorder:1|split:200", "tlsfrag:1", "tlsfrag:5"} {
		client := srv.Client()
		tr := client.Transport.(*http.Transport).Clone()
		tr.DialContext = func(ctx context.Context, _, addr string) (net.Conn, error) {
			return o.DialStrategy(ctx, strategy, netip.MustParseAddrPort(addr))
		}
		resp, err := (&http.Client{Transport: tr, Timeout: 10 * time.Second}).Get(srv.URL)
		if err != nil {
			t.Errorf("%q: %v", strategy, err)
			continue
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || string(body) != "hello" {
			t.Errorf("%q: body %q, %v", strategy, body, err)
		}
		tr.CloseIdleConnections()
	}
}

func TestLookupIPv4SkipsCensoredResolversForBlockedHosts(t *testing.T) {
	censored, ok := [4]byte{8, 8, 8, 8}, [4]byte{9, 9, 9, 9}
	o := &Outbound{resolvers: []encryptedResolver{
		{Resolver: resolverFunc(0, dnsmessage.RCodeSuccess, censored), censored: true},
		{Resolver: resolverFunc(20*time.Millisecond, dnsmessage.RCodeSuccess, ok)},
	}}
	for mayBeBlocked, want := range map[bool][4]byte{true: ok, false: censored} {
		if addrs, err := o.LookupIPv4(context.Background(), "example.com", mayBeBlocked); err != nil || addrs[0] != netip.AddrFrom4(want) {
			t.Errorf("mayBeBlocked %v: %v, %v; want %v", mayBeBlocked, addrs, err, want)
		}
	}
	o.resolvers = o.resolvers[:1]
	if _, err := o.LookupIPv4(context.Background(), "example.com", true); !errors.Is(err, ErrNoEncryptedResolver) {
		t.Errorf("err = %v, want ErrNoEncryptedResolver", err)
	}
}

func TestEncryptedResolversMarksCensoredOnes(t *testing.T) {
	https := func(name, address string) option.DNSEntryConfig {
		return option.DNSEntryConfig{HTTPS: &option.HTTPSEntryConfig{Name: name, Address: address}}
	}
	for _, tc := range []struct {
		entry option.DNSEntryConfig
		want  bool
	}{
		{https("dns.alidns.com", "223.5.5.5:443"), true},
		{https("DNS.AliDNS.com.", ""), true},
		{https("223.5.5.5", ""), true},
		{https("front.example", "223.6.6.6"), true},
		{option.DNSEntryConfig{TLS: &option.TLSEntryConfig{Name: "common.dot.dns.yandex.net", Address: "77.88.8.8"}}, true},
		{https("dns.google", "8.8.8.8:443"), false},
		{https("notalidns.com", ""), false},
	} {
		got := encryptedResolvers([]option.DNSEntryConfig{tc.entry}, &recordingDialer{})
		if len(got) != 1 || got[0].censored != tc.want {
			t.Errorf("%+v: %+v, want one with censored %v", tc.entry, got, tc.want)
		}
	}
}
