package twiddle

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/adapter/inbound"
	"github.com/sagernet/sing-box/adapter/outbound"
	"github.com/sagernet/sing-box/log"
	boxoption "github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common/buf"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/stretchr/testify/require"

	"github.com/getlantern/lantern-box/constant"
	"github.com/getlantern/lantern-box/option"
	tw "github.com/getlantern/twiddle"
	"github.com/getlantern/twiddle/shapingmodel"
)

// echoRouter embeds adapter.Router only to satisfy that interface's breadth;
// every method reached in practice is defined below. The two non-Ex ones are
// not decoration: uot.Router.RouteConnection forwards to the wrapped router's
// RoutePacketConnection, so leaving them on the nil embed turns that path into
// a nil-interface panic instead of an echo.
type echoRouter struct {
	adapter.Router
	routed chan adapter.InboundContext
}

func (r *echoRouter) RouteConnection(ctx context.Context, conn net.Conn, metadata adapter.InboundContext) error {
	r.RouteConnectionEx(ctx, conn, metadata, func(error) {})
	return nil
}

func (r *echoRouter) RoutePacketConnection(ctx context.Context, conn N.PacketConn, metadata adapter.InboundContext) error {
	r.RoutePacketConnectionEx(ctx, conn, metadata, func(error) {})
	return nil
}

// onClose is optional in the sing-box contract -- the real router funnels it
// through N.CloseOnHandshakeFailure, which tolerates nil -- and routeStream
// passes nil because a stream has no per-stream close bookkeeping to do. A test
// double that calls it unconditionally turns that into a panic.
func closeHandled(onClose N.CloseHandlerFunc, err error) {
	if onClose != nil {
		onClose(err)
	}
}

func (r *echoRouter) RouteConnectionEx(_ context.Context, conn net.Conn, metadata adapter.InboundContext, onClose N.CloseHandlerFunc) {
	r.routed <- metadata
	_, err := io.Copy(conn, conn)
	conn.Close()
	closeHandled(onClose, err)
}

func (r *echoRouter) RoutePacketConnectionEx(_ context.Context, conn N.PacketConn, metadata adapter.InboundContext, onClose N.CloseHandlerFunc) {
	metadata.Network = N.NetworkUDP
	r.routed <- metadata
	defer conn.Close()
	for {
		packet := buf.NewPacket()
		destination, err := conn.ReadPacket(packet)
		if err == nil {
			err = conn.WritePacket(packet, destination)
		}
		packet.Release()
		if err != nil {
			closeHandled(onClose, err)
			return
		}
	}
}

// versions are the protocol types, each with its constructors.
var versions = []struct {
	name, typ string
	inbound   func(context.Context, adapter.Router, log.ContextLogger, string, option.TwiddleInboundOptions) (adapter.Inbound, error)
	outbound  func(context.Context, adapter.Router, log.ContextLogger, string, option.TwiddleOutboundOptions) (adapter.Outbound, error)
}{
	{constant.TypeTwiddle, constant.TypeTwiddle, NewInbound, NewOutbound},
	{constant.TypeTwiddle2, constant.TypeTwiddle2, NewInbound2, NewOutbound2},
	{constant.TypeTwiddle2 + "-sizes", constant.TypeTwiddle2, inboundShaping("sizes"), outboundShaping("sizes")},
}

func inboundShaping(mode string) func(context.Context, adapter.Router, log.ContextLogger, string, option.TwiddleInboundOptions) (adapter.Inbound, error) {
	return func(ctx context.Context, r adapter.Router, lg log.ContextLogger, tag string, o option.TwiddleInboundOptions) (adapter.Inbound, error) {
		o.StartShaping = mode
		return NewInbound2(ctx, r, lg, tag, o)
	}
}

func outboundShaping(mode string) func(context.Context, adapter.Router, log.ContextLogger, string, option.TwiddleOutboundOptions) (adapter.Outbound, error) {
	return func(ctx context.Context, r adapter.Router, lg log.ContextLogger, tag string, o option.TwiddleOutboundOptions) (adapter.Outbound, error) {
		o.StartShaping = mode
		return NewOutbound2(ctx, r, lg, tag, o)
	}
}

func TestOutboundRoutesTCPAndUDP(t *testing.T) {
	for _, v := range versions {
		for _, mode := range []string{"tcp", "udp", "packet"} {
			t.Run(v.name+"/"+mode, func(t *testing.T) { testOutboundRoutes(t, v.inbound, v.outbound, v.typ, mode) })
		}
	}
}

func testOutboundRoutes(t *testing.T,
	newInbound func(context.Context, adapter.Router, log.ContextLogger, string, option.TwiddleInboundOptions) (adapter.Inbound, error),
	newOutbound func(context.Context, adapter.Router, log.ContextLogger, string, option.TwiddleOutboundOptions) (adapter.Outbound, error),
	typ, mode string, idle ...time.Duration) {
	ctx := context.Background()
	key, ticket, psk := creds(t)
	router := &echoRouter{routed: make(chan adapter.InboundContext, 1)}
	logger := log.NewNOPFactory().Logger()
	ib, err := newInbound(ctx, router, logger, "in", option.TwiddleInboundOptions{
		TicketKey: key, MasqueradeUpstream: "www.cloudflare.com:443",
	})
	require.NoError(t, err)
	require.Equal(t, typ, ib.Type())
	t.Cleanup(func() { ib.Close() })
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { listener.Close() })
	finished := make(chan struct{})
	// serving holds the tunnel open for the body of the test. Under
	// muxing NewConnection hands the session to a goroutine and
	// returns at once, so a bare `defer conn.Close()` would tear the
	// tunnel down before the client could open a stream on it -- and a
	// deadline on conn would now bound the whole session rather than
	// one connection.
	serving := make(chan struct{})
	go func() {
		defer close(finished)
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		ib.(*Inbound).NewConnection(ctx, conn, adapter.InboundContext{}, func(error) {})
		<-serving
	}()
	t.Cleanup(func() {
		close(serving)
		listener.Close()
		select {
		case <-finished:
		case <-time.After(12 * time.Second):
			t.Error("inbound did not close")
		}
	})
	ob, err := newOutbound(ctx, nil, logger, "out", option.TwiddleOutboundOptions{
		ServerOptions: boxoption.ServerOptions{Server: "127.0.0.1", ServerPort: uint16(listener.Addr().(*net.TCPAddr).Port)},
		Ticket:        ticket, PSK: psk, CoverSNI: "www.cloudflare.com",
	})
	require.NoError(t, err)
	require.Equal(t, typ, ob.Type())
	out := ob.(*Outbound)
	require.Contains(t, out.Network(), N.NetworkUDP)
	destination := M.ParseSocksaddr("192.0.2.1:53")
	payloads := [][]byte{[]byte("first datagram"), bytes.Repeat([]byte{0xab}, 4096)}
	if mode == "packet" {
		conn, err := out.ListenPacket(ctx, destination)
		require.NoError(t, err)
		defer conn.Close()
		require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
		for i, target := range []M.Socksaddr{destination, M.ParseSocksaddr("[2001:db8::1]:5353"), M.ParseSocksaddr("192.0.2.2:443")} {
			payload := payloads[i%len(payloads)]
			_, err = conn.WriteTo(payload, target)
			require.NoError(t, err)
			response := make([]byte, 8192)
			n, source, err := conn.ReadFrom(response)
			require.NoError(t, err)
			require.Equal(t, target.String(), source.String())
			require.Equal(t, payload, response[:n])
		}
	} else {
		conn, err := out.DialContext(ctx, mode, destination)
		require.NoError(t, err)
		defer conn.Close()
		for _, d := range idle {
			time.Sleep(d) // the session sits idle before carrying anything
		}
		require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
		for _, payload := range payloads {
			_, err = conn.Write(payload)
			require.NoError(t, err)
			response := make([]byte, 8192)
			var n int
			if mode == "tcp" {
				n, err = io.ReadFull(conn, response[:len(payload)])
			} else {
				n, err = conn.Read(response)
			}
			require.NoError(t, err)
			require.Equal(t, payload, response[:n])
		}
	}
	select {
	case metadata := <-router.routed:
		require.Equal(t, destination, metadata.Destination)
		require.Equal(t, typ, metadata.InboundType)
		if mode != "tcp" {
			require.Equal(t, N.NetworkUDP, metadata.Network)
		}
	case <-time.After(time.Second):
		t.Fatal("connection never reached router")
	}
}

// TestVersionsDoNotInteroperate: twiddle2 changes the wire, so a client of
// one type must fail against an egress of the other rather than limp along.
func TestVersionsDoNotInteroperate(t *testing.T) {
	for _, pair := range [][2]int{{0, 1}, {1, 0}, {0, 2}, {2, 0}, {1, 2}, {2, 1}} {
		in, out := versions[pair[0]], versions[pair[1]]
		t.Run(out.name+"->"+in.name, func(t *testing.T) {
			ctx := context.Background()
			key, ticket, psk := creds(t)
			logger := log.NewNOPFactory().Logger()
			ib, err := in.inbound(ctx, &echoRouter{routed: make(chan adapter.InboundContext, 1)}, logger, "in",
				option.TwiddleInboundOptions{TicketKey: key, MasqueradeUpstream: "www.cloudflare.com:443"})
			require.NoError(t, err)
			t.Cleanup(func() { ib.Close() })
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			t.Cleanup(func() { listener.Close() })
			go func() {
				conn, err := listener.Accept()
				if err != nil {
					return
				}
				ib.(*Inbound).NewConnection(ctx, conn, adapter.InboundContext{}, func(error) {})
			}()
			ob, err := out.outbound(ctx, nil, logger, "out", option.TwiddleOutboundOptions{
				ServerOptions: boxoption.ServerOptions{Server: "127.0.0.1", ServerPort: uint16(listener.Addr().(*net.TCPAddr).Port)},
				Ticket:        ticket, PSK: psk, CoverSNI: "www.cloudflare.com",
				ConnectTimeout: "3s",
			})
			require.NoError(t, err)
			t.Cleanup(func() { ob.(*Outbound).Close() })
			conn, err := ob.DialContext(ctx, N.NetworkTCP, M.ParseSocksaddr("192.0.2.1:80"))
			if err == nil {
				defer conn.Close()
				require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
				_, err = conn.Write([]byte("ping"))
				if err == nil {
					_, err = io.ReadFull(conn, make([]byte, 4))
				}
			}
			require.Error(t, err)
		})
	}
}

func creds(t *testing.T) (keyHex, ticketB64, pskHex string) {
	t.Helper()
	k, err := tw.NewTicketKey()
	if err != nil {
		t.Fatal(err)
	}
	c, err := k.Issue(1, tw.DefaultTicketLen)
	if err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(k[:]), base64.StdEncoding.EncodeToString(c.Ticket), hex.EncodeToString(c.PSK[:])
}

func TestInboundRequiresMasqueradeUpstream(t *testing.T) {
	keyHex, _, _ := creds(t)
	_, err := NewInbound(context.Background(), nil, log.NewNOPFactory().Logger(), "t",
		option.TwiddleInboundOptions{TicketKey: keyHex})
	if err == nil {
		t.Fatal("inbound accepted a config with no masquerade_upstream")
	}
	// twiddle cannot complete a real handshake with an unrecognised peer, so an
	// egress without a cover site hands probes a distinguishing reply.
	if !strings.Contains(err.Error(), "masquerade_upstream") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestInboundRejectsBadTicketKey(t *testing.T) {
	for _, k := range []string{"", "zz", hex.EncodeToString(make([]byte, 16))} {
		_, err := NewInbound(context.Background(), nil, log.NewNOPFactory().Logger(), "t",
			option.TwiddleInboundOptions{TicketKey: k, MasqueradeUpstream: "www.example.com:443"})
		if err == nil {
			t.Errorf("inbound accepted ticket_key %q", k)
		}
	}
}

func TestInboundAcceptsAValidConfig(t *testing.T) {
	keyHex, _, _ := creds(t)
	ib, err := NewInbound(context.Background(), nil, log.NewNOPFactory().Logger(), "t",
		option.TwiddleInboundOptions{
			TicketKey:          keyHex,
			MasqueradeUpstream: "www.microsoft.com:443",
			TicketMaxAge:       "24h",
		})
	if err != nil {
		t.Fatal(err)
	}
	if ib == nil {
		t.Fatal("nil inbound")
	}
	if ib.(*Inbound).cfg.Cover.Host != "www.microsoft.com" {
		t.Errorf("cover is %q", ib.(*Inbound).cfg.Cover.Host)
	}
	if ib.(*Inbound).cfg.Cover.BinderLen != 48 {
		t.Errorf("microsoft binder %d, want 48", ib.(*Inbound).cfg.Cover.BinderLen)
	}
}

func TestInboundAppliesDefaultTicketMaxAge(t *testing.T) {
	keyHex, _, _ := creds(t)
	ib, err := NewInbound(context.Background(), nil, log.NewNOPFactory().Logger(), "t",
		option.TwiddleInboundOptions{
			TicketKey: keyHex, MasqueradeUpstream: "www.cloudflare.com:443",
		})
	if err != nil {
		t.Fatal(err)
	}
	if got := ib.(*Inbound).cfg.MaxAge; got != tw.DefaultTicketMaxAge {
		t.Fatalf("default ticket max age is %v, want %v", got, tw.DefaultTicketMaxAge)
	}
}

func TestInboundRejectsMismatchedCoverHost(t *testing.T) {
	keyHex, _, _ := creds(t)
	_, err := NewInbound(context.Background(), nil, log.NewNOPFactory().Logger(), "t",
		option.TwiddleInboundOptions{
			TicketKey: keyHex, MasqueradeUpstream: "www.cloudflare.com:443",
			CoverHost: "www.microsoft.com",
		})
	if err == nil {
		t.Fatal("inbound accepted a cover_host that contradicts masquerade_upstream")
	}
}

func TestInboundAcceptsUnlistedCover(t *testing.T) {
	keyHex, _, _ := creds(t)
	for _, tc := range []struct {
		name     string
		upstream string
		cover    string
	}{
		{name: "inferred", upstream: "www.example.com:443"},
		{name: "explicit IPv4", upstream: "192.0.2.1:443", cover: "www.example.com"},
		{name: "explicit IPv6", upstream: "[2001:db8::1]:443", cover: "www.example.com"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ib, err := NewInbound(context.Background(), nil, log.NewNOPFactory().Logger(), "t",
				option.TwiddleInboundOptions{
					TicketKey: keyHex, MasqueradeUpstream: tc.upstream, CoverHost: tc.cover,
				})
			require.NoError(t, err)
			t.Cleanup(func() { ib.Close() })
			require.Equal(t, "www.example.com", ib.(*Inbound).cfg.Cover.Host)
		})
	}
}

func TestOutboundRequiresCoverSNI(t *testing.T) {
	_, ticket, psk := creds(t)
	_, err := NewOutbound(context.Background(), nil, log.NewNOPFactory().Logger(), "t",
		option.TwiddleOutboundOptions{
			ServerOptions: boxoption.ServerOptions{Server: "127.0.0.1", ServerPort: 443},
			Ticket:        ticket, PSK: psk,
		})
	if err == nil {
		t.Fatal("outbound accepted a config with no cover_sni")
	}
	if !strings.Contains(err.Error(), "cover_sni") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestOutboundRejectsBadCredentials(t *testing.T) {
	_, ticket, psk := creds(t)
	bad := []option.TwiddleOutboundOptions{
		{Ticket: "not base64!!", PSK: psk, CoverSNI: "a.example"},
		{Ticket: ticket, PSK: "zz", CoverSNI: "a.example"},
		{Ticket: ticket, PSK: hex.EncodeToString(make([]byte, 16)), CoverSNI: "a.example"},
	}
	for i, o := range bad {
		o.ServerOptions = boxoption.ServerOptions{Server: "127.0.0.1", ServerPort: 443}
		if _, err := NewOutbound(context.Background(), nil, log.NewNOPFactory().Logger(), "t", o); err == nil {
			t.Errorf("case %d: outbound accepted bad credentials", i)
		}
	}
}

func testPool(t *testing.T) string {
	t.Helper()
	p, err := tw.LoadPool(tw.Sources{AllowEmbedded: true})
	if err != nil {
		t.Fatal(err)
	}
	return tw.FormatPool(p.Hellos)
}

func TestOutboundUsesTheEmbeddedPoolByDefault(t *testing.T) {
	_, ticket, psk := creds(t)
	ob, err := NewOutbound(context.Background(), nil, log.NewNOPFactory().Logger(), "t",
		option.TwiddleOutboundOptions{
			ServerOptions: boxoption.ServerOptions{Server: "127.0.0.1", ServerPort: 443},
			Ticket:        ticket, PSK: psk, CoverSNI: "www.cloudflare.com",
		})
	if err != nil {
		t.Fatal(err)
	}
	o := ob.(*Outbound)
	if len(o.cfg.Pool) == 0 {
		t.Fatal("outbound has an empty hello pool")
	}
	if o.cfg.Cover.Host != "www.cloudflare.com" {
		t.Errorf("cover is %q", o.cfg.Cover.Host)
	}
}

func TestOutboundAcceptsUnlistedCover(t *testing.T) {
	_, ticket, psk := creds(t)
	ob, err := NewOutbound(context.Background(), nil, log.NewNOPFactory().Logger(), "t",
		option.TwiddleOutboundOptions{
			ServerOptions: boxoption.ServerOptions{Server: "127.0.0.1", ServerPort: 443},
			Ticket:        ticket, PSK: psk, CoverSNI: "www.example.com",
			HelloPool: testPool(t),
		})
	require.NoError(t, err)
	t.Cleanup(func() { ob.(*Outbound).Close() })
	require.Equal(t, "www.example.com", ob.(*Outbound).cfg.Cover.Host)
}

// A corrupt configured pool must DEGRADE to the built-in one, not fail the
// outbound.
//
// A pool arrives by config push, so a bad one reaches every client at once; the
// two candidate failure modes are "every client emits a stale fingerprint" and
// "every client has no outbound at all". The first risks detection,
// probabilistically and recoverably; the second is a certain outage. Both are
// fixed by pushing new config, so the interim state is the whole of the
// difference, and staleness is the better interim state.
//
// The compensating requirement is that the degradation be visible, which is
// what poolOrigin and the logged Skipped errors are for.
func TestOutboundDegradesToEmbeddedOnACorruptPool(t *testing.T) {
	_, ticket, psk := creds(t)
	ob, err := NewOutbound(context.Background(), nil, log.NewNOPFactory().Logger(), "t",
		option.TwiddleOutboundOptions{
			ServerOptions: boxoption.ServerOptions{Server: "127.0.0.1", ServerPort: 443},
			Ticket:        ticket, PSK: psk, CoverSNI: "www.cloudflare.com",
			HelloPool: "not hex at all",
		})
	if err != nil {
		t.Fatalf("a corrupt pool must not brick the outbound: %v", err)
	}
	o := ob.(*Outbound)
	if o.poolOrigin != tw.OriginEmbedded {
		t.Errorf("pool origin is %v, want embedded", o.poolOrigin)
	}
	if len(o.cfg.Pool) == 0 {
		t.Error("degraded outbound has no hellos at all")
	}
}

func TestOutboundRejectsCredentialForAnotherCover(t *testing.T) {
	_, ticket, psk := creds(t)
	_, err := NewOutbound(context.Background(), nil, log.NewNOPFactory().Logger(), "t",
		option.TwiddleOutboundOptions{
			ServerOptions: boxoption.ServerOptions{Server: "127.0.0.1", ServerPort: 443},
			Ticket:        ticket, PSK: psk, CoverSNI: "www.microsoft.com",
			HelloPool: testPool(t),
		})
	if err == nil {
		t.Fatal("outbound accepted a credential with the wrong ticket length for its cover")
	}
}

// The device tap outranks both config tiers, and an inline config pool outranks
// the built-in one. This is the precedence the whole three-tier arrangement
// exists for, so it is asserted here and not just in the twiddle module.
func TestOutboundPoolPrecedence(t *testing.T) {
	_, ticket, psk := creds(t)

	// One real hello, rewritten so each tier is distinguishable by SNI.
	poolFor := func(t *testing.T, name string) string {
		t.Helper()
		h, err := tw.ParseClientHello(tw.DefaultPool()[0])
		if err != nil {
			t.Fatal(err)
		}
		if err := h.SetSNI(name); err != nil {
			t.Fatal(err)
		}
		return tw.FormatPool([][]byte{h.Marshal()})
	}
	write := func(t *testing.T, body string) string {
		t.Helper()
		p := filepath.Join(t.TempDir(), "pool.hex")
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}

	devicePath := write(t, poolFor(t, "device.example"))
	configPath := write(t, poolFor(t, "configfile.example"))
	inline := poolFor(t, "inline.example")

	for _, tc := range []struct {
		name       string
		opts       option.TwiddleOutboundOptions
		wantOrigin tw.Origin
		wantSNI    string
	}{
		{
			name:       "device beats everything",
			opts:       option.TwiddleOutboundOptions{HelloPoolDevicePath: devicePath, HelloPoolPath: configPath, HelloPool: inline},
			wantOrigin: tw.OriginDevice, wantSNI: "device.example",
		},
		{
			name:       "config file beats inline",
			opts:       option.TwiddleOutboundOptions{HelloPoolPath: configPath, HelloPool: inline},
			wantOrigin: tw.OriginConfig, wantSNI: "configfile.example",
		},
		{
			name:       "inline is the config tier",
			opts:       option.TwiddleOutboundOptions{HelloPool: inline},
			wantOrigin: tw.OriginConfig, wantSNI: "inline.example",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := tc.opts
			o.ServerOptions = boxoption.ServerOptions{Server: "127.0.0.1", ServerPort: 443}
			o.Ticket, o.PSK, o.CoverSNI = ticket, psk, "www.cloudflare.com"
			ob, err := NewOutbound(context.Background(), nil, log.NewNOPFactory().Logger(), "t", o)
			if err != nil {
				t.Fatal(err)
			}
			out := ob.(*Outbound)
			if out.poolOrigin != tc.wantOrigin {
				t.Errorf("origin = %v, want %v", out.poolOrigin, tc.wantOrigin)
			}
			if tc.wantSNI == "" {
				return
			}
			h, err := tw.ParseClientHello(out.cfg.Pool[0])
			if err != nil {
				t.Fatal(err)
			}
			if h.SNI() != tc.wantSNI {
				t.Errorf("loaded the wrong tier: SNI %q, want %q", h.SNI(), tc.wantSNI)
			}
		})
	}
}

// TestPeekConnStopsAndIsBounded covers the leak review found: peekConn recorded
// every byte read and never stopped, so an authenticated session buffered its
// entire lifetime's traffic. It must stop once authentication resolves, and stay
// bounded before that, since an unauthenticated peer chooses how much it sends.
func TestPeekConnStopsAndIsBounded(t *testing.T) {
	server, client := net.Pipe()
	pc := &peekConn{Conn: server}

	go func() {
		buf := make([]byte, 4096)
		for i := 0; i < 40; i++ {
			client.Write(buf)
		}
		client.Close()
	}()

	buf := make([]byte, 4096)
	for i := 0; i < 20; i++ {
		if _, err := pc.Read(buf); err != nil {
			break
		}
	}
	if got := len(pc.replay()); got > maxPeek {
		t.Errorf("replay buffer grew to %d, past the %d cap", got, maxPeek)
	}

	// after stop() nothing more is recorded, however much arrives
	pc.stop()
	before := len(pc.replay())
	for i := 0; i < 20; i++ {
		if _, err := pc.Read(buf); err != nil {
			break
		}
	}
	if after := len(pc.replay()); after != before {
		t.Errorf("recording continued after stop(): %d -> %d", before, after)
	}
	server.Close()
}

// TestPeekConnReleaseDropsTheOpening: on success the opening is never
// replayed, so release must drop what was recorded and record nothing more,
// or every authenticated session holds its ClientHello, and up to maxPeek, for
// its lifetime.
func TestPeekConnReleaseDropsTheOpening(t *testing.T) {
	server, client := net.Pipe()
	defer server.Close()
	pc := &peekConn{Conn: server}
	go func() {
		buf := make([]byte, 4096)
		for i := 0; i < 4; i++ {
			client.Write(buf)
		}
		client.Close()
	}()

	buf := make([]byte, 4096)
	_, err := pc.Read(buf)
	require.NoError(t, err)
	require.NotEmpty(t, pc.replay())

	pc.release()
	require.Nil(t, pc.replay(), "release must drop the recorded opening")
	for {
		if _, err := pc.Read(buf); err != nil {
			break
		}
	}
	require.Nil(t, pc.replay(), "recording continued after release()")
}

// TestPeekConnReplayIsFaithful: what a prober sent must reach the cover site
// intact, so the recorded prefix has to match the bytes byte for byte.
func TestPeekConnReplayIsFaithful(t *testing.T) {
	server, client := net.Pipe()
	defer server.Close()
	pc := &peekConn{Conn: server}
	want := []byte("\x16\x03\x01\x00\x05hello-prober")
	go func() { client.Write(want); client.Close() }()

	buf := make([]byte, 64)
	n, _ := pc.Read(buf)
	if got := pc.replay(); string(got) != string(want[:n]) {
		t.Errorf("replay is %q, want %q", got, want[:n])
	}
}

// A peer hanging up is not a fault. onClose feeds failure telemetry and the
// autoselect health scoring, so reporting an ordinary teardown as an error
// would demote a working outbound every time a client disconnects.
func TestAcceptStreamsReportsACleanCloseAsClean(t *testing.T) {
	serverConn, clientConn := net.Pipe()
	serverSession, err := yamux.Server(serverConn, muxConfig())
	if err != nil {
		t.Fatal(err)
	}
	clientSession, err := yamux.Client(clientConn, muxConfig())
	if err != nil {
		t.Fatal(err)
	}
	closed := make(chan error, 1)
	go (&Inbound{}).acceptStreams(context.Background(), serverSession, adapter.InboundContext{}, func(err error) {
		closed <- err
	})
	if err := clientSession.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("ordinary teardown reported as a failure: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("session close callback did not run")
	}
}

// The other half of the same contract: a genuine transport fault still has to
// reach onClose, or a broken tunnel looks exactly like a client going away.
func TestAcceptStreamsReportsARealFault(t *testing.T) {
	boom := errors.New("transport exploded")
	serverConn, clientConn := net.Pipe()
	defer clientConn.Close()
	serverSession, err := yamux.Server(&faultyConn{Conn: serverConn, readErr: boom}, muxConfig())
	if err != nil {
		t.Fatal(err)
	}
	closed := make(chan error, 1)
	go (&Inbound{}).acceptStreams(context.Background(), serverSession, adapter.InboundContext{}, func(err error) {
		closed <- err
	})
	select {
	case err := <-closed:
		if !errors.Is(err, boom) {
			t.Fatalf("real fault reported as %v, want %v", err, boom)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("session close callback did not run")
	}
}

// faultyConn fails every read with an error that is neither EOF nor a closed
// socket, so it exercises the branch acceptEndError must NOT swallow.
type faultyConn struct {
	net.Conn
	readErr error
}

func (c *faultyConn) Read([]byte) (int, error) { return 0, c.readErr }

func TestDialRetriesAfterRemoteGoAway(t *testing.T) {
	// The replacement dial spends the credential the first opening delivered,
	// which each start-shaping mode delivers at a different point.
	model, err := shapingmodel.Default()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		model tw.StartModel
		mode  tw.StartMode
		opt   string
		dial  func(context.Context, adapter.Router, log.ContextLogger, string, option.TwiddleOutboundOptions) (adapter.Outbound, error)
	}{
		{constant.TypeTwiddle, nil, 0, "", NewOutbound},
		{constant.TypeTwiddle2 + "-sizes", model, tw.StartSizes, "sizes", NewOutbound2},
		{constant.TypeTwiddle2 + "-schedule", model, tw.StartSchedule, "schedule", NewOutbound2},
	} {
		t.Run(tc.name, func(t *testing.T) { testDialRetriesAfterRemoteGoAway(t, tc.model, tc.mode, tc.opt, tc.dial) })
	}
}

func testDialRetriesAfterRemoteGoAway(t *testing.T, model tw.StartModel, mode tw.StartMode, startShaping string,
	newOutbound func(context.Context, adapter.Router, log.ContextLogger, string, option.TwiddleOutboundOptions) (adapter.Outbound, error)) {
	cover, err := tw.CoverFor("www.cloudflare.com")
	if err != nil {
		t.Fatal(err)
	}
	key, err := tw.NewTicketKey()
	if err != nil {
		t.Fatal(err)
	}
	credential, err := key.Issue(1, cover.TicketLen)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	sessions := make(chan *yamux.Session, 2)
	serverErr := make(chan error, 2)
	// The horizon must be at least the server's MaxAge, which is unset here and
	// so defaults to 24h; a shorter one is refused outright by tw.Server.
	replay := tw.NewReplayCache(8, 0)
	go func() {
		for range 2 {
			raw, err := listener.Accept()
			if err != nil {
				serverErr <- err
				return
			}
			// raw is passed rather than captured: it is already per-iteration,
			// but a parameter leaves nothing to re-derive. Closing is only on
			// the failure paths -- on success the session owns the conn, and
			// closing here would tear down the tunnel the test is about to use.
			go func(raw net.Conn) {
				conn, err := tw.Server(raw, tw.ServerConfig{
					TicketKey: key, Cover: cover, Replay: replay,
					StartShaping: model, StartMode: mode,
				})
				if err != nil {
					raw.Close()
					serverErr <- err
					return
				}
				session, err := yamux.Server(conn, muxConfig())
				if err != nil {
					conn.Close()
					serverErr <- err
					return
				}
				sessions <- session
			}(raw)
		}
	}()

	host, portString, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portString)
	if err != nil {
		t.Fatal(err)
	}
	created, err := newOutbound(context.Background(), nil, log.NewNOPFactory().Logger(), "t",
		option.TwiddleOutboundOptions{
			ServerOptions: boxoption.ServerOptions{Server: host, ServerPort: uint16(port)},
			Ticket:        base64.StdEncoding.EncodeToString(credential.Ticket),
			PSK:           hex.EncodeToString(credential.PSK[:]),
			CoverSNI:      cover.Host,
			HelloPool:     testPool(t),
			StartShaping:  startShaping,
		})
	if err != nil {
		t.Fatal(err)
	}
	outbound := created.(*Outbound)
	defer outbound.Close()

	first, err := outbound.DialContext(context.Background(), "tcp", M.ParseSocksaddr("example.com:443"))
	if err != nil {
		t.Fatal(err)
	}
	firstServerSession := <-sessions
	defer firstServerSession.Close()
	firstServerStream, err := firstServerSession.Accept()
	if err != nil {
		t.Fatal(err)
	}
	firstServerStream.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := readDestination(firstServerStream); err != nil {
		t.Fatal(err)
	}
	first.Close()
	firstServerStream.Close()

	if err := firstServerSession.GoAway(); err != nil {
		t.Fatal(err)
	}
	if _, err := outbound.sess.Ping(); err != nil {
		t.Fatal(err)
	}

	second, err := outbound.DialContext(context.Background(), "tcp", M.ParseSocksaddr("example.org:443"))
	if err != nil {
		t.Fatalf("dial did not replace the GO_AWAY session: %v", err)
	}
	defer second.Close()
	secondServerSession := <-sessions
	defer secondServerSession.Close()
	secondServerStream, err := secondServerSession.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer secondServerStream.Close()
	secondServerStream.SetReadDeadline(time.Now().Add(5 * time.Second))
	if got, err := readDestination(secondServerStream); err != nil {
		t.Fatal(err)
	} else if got != "example.org:443" {
		t.Fatalf("retried destination is %q", got)
	}

	select {
	case err := <-serverErr:
		t.Fatal(err)
	default:
	}
}

func TestConcurrentDialsShareOneMuxedTunnel(t *testing.T) {
	cover, err := tw.CoverFor("www.cloudflare.com")
	if err != nil {
		t.Fatal(err)
	}
	key, err := tw.NewTicketKey()
	if err != nil {
		t.Fatal(err)
	}
	cred, err := key.Issue(1, cover.TicketLen)
	if err != nil {
		t.Fatal(err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var served, tunnels int64
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			atomic.AddInt64(&tunnels, 1)
			go func(c net.Conn) {
				defer c.Close()
				tc, err := tw.Server(c, tw.ServerConfig{
					TicketKey: key, Cover: cover, Replay: tw.NewReplayCache(32, 0),
				})
				if err != nil {
					return
				}
				sess, err := yamux.Server(tc, muxConfig())
				if err != nil {
					return
				}
				for {
					stream, err := sess.Accept()
					if err != nil {
						return
					}
					if _, err := readDestination(stream); err == nil {
						atomic.AddInt64(&served, 1)
					}
					stream.Close()
				}
			}(c)
		}
	}()

	host, portStr, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(portStr)
	ob, err := NewOutbound(context.Background(), nil, log.NewNOPFactory().Logger(), "t",
		option.TwiddleOutboundOptions{
			ServerOptions: boxoption.ServerOptions{Server: host, ServerPort: uint16(port)},
			Ticket:        base64.StdEncoding.EncodeToString(cred.Ticket),
			PSK:           hex.EncodeToString(cred.PSK[:]),
			CoverSNI:      cover.Host,
			HelloPool:     testPool(t),
		})
	if err != nil {
		t.Fatal(err)
	}
	o := ob.(*Outbound)

	const n = 24
	var wg sync.WaitGroup
	var ok int64
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, err := o.DialContext(context.Background(), "tcp", M.ParseSocksaddr("example.com:443"))
			if err == nil {
				atomic.AddInt64(&ok, 1)
				c.Close()
			}
		}()
	}
	wg.Wait()

	if ok == 0 {
		t.Fatal("no dial completed")
	}
	openedTunnels := atomic.LoadInt64(&tunnels)
	if openedTunnels != 1 {
		t.Errorf("opened %d outer tunnels, want 1 muxed session", openedTunnels)
	}
	if ok < n {
		t.Errorf("%d/%d dials completed", ok, n)
	}
	t.Logf("%d/%d dials on %d tunnel, %d streams served", ok, n, openedTunnels, atomic.LoadInt64(&served))
}

// TestCredentialPoolHandsOutDistinctCredentials: sequential connections must
// never present the same ticket twice, which is what the pool is for.
func TestCredentialPoolHandsOutDistinctCredentials(t *testing.T) {
	key, _ := tw.NewTicketKey()
	c1, _ := key.Issue(1, tw.DefaultTicketLen)
	c2, _ := key.Issue(1, tw.DefaultTicketLen)
	o := &Outbound{creds: []*tw.Credential{c1, c2}}

	a := o.takeCredential()
	b := o.takeCredential()
	if bytes.Equal(a.Ticket, b.Ticket) {
		t.Error("two takes returned the same credential while the pool held two")
	}
	c := o.takeCredential()
	if c != nil {
		t.Fatal("takeCredential reused a spent ticket")
	}
	o.putCredential(c1)
	o.mu.Lock()
	got := len(o.creds)
	o.mu.Unlock()
	if got != 1 {
		t.Errorf("pool has %d credentials after a put, want 1", got)
	}
}

// TestCredentialPoolIsBounded guards against unbounded growth on a long-lived
// outbound.
func TestCredentialPoolIsBounded(t *testing.T) {
	key, _ := tw.NewTicketKey()
	seed, _ := key.Issue(1, tw.DefaultTicketLen)
	o := &Outbound{creds: []*tw.Credential{seed}}
	for i := 0; i < maxCredPool*3; i++ {
		c, _ := key.Issue(1, tw.DefaultTicketLen)
		o.putCredential(c)
	}
	o.mu.Lock()
	got := len(o.creds)
	o.mu.Unlock()
	if got > maxCredPool {
		t.Errorf("pool grew to %d, past the %d cap", got, maxCredPool)
	}
}

func TestCoverProfileReachesServerConfig(t *testing.T) {
	keyHex, _, _ := creds(t)
	ib, err := NewInbound(context.Background(), nil, log.NewNOPFactory().Logger(), "t",
		option.TwiddleInboundOptions{
			TicketKey: keyHex, MasqueradeUpstream: "www.google.com:443",
		})
	if err != nil {
		t.Fatal(err)
	}
	got := ib.(*Inbound).cfg.Cover
	if !got.PSKFirst || got.TicketLen != 230 || got.BinderLen != 32 {
		t.Errorf("google profile not applied: %+v", got)
	}
}

// fullCreds returns a provisioned credential including the full-handshake
// companion, as lantern-cloud will emit once it provisions full_ticket.
func fullCreds(t *testing.T) (ticketB64, fullTicketB64, pskHex string) {
	t.Helper()
	k, err := tw.NewTicketKey()
	if err != nil {
		t.Fatal(err)
	}
	c, err := k.Issue(1, tw.DefaultTicketLen)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.FullTicket) != tw.FullTicketLen {
		t.Fatalf("issued credential has a %d-byte companion, want %d", len(c.FullTicket), tw.FullTicketLen)
	}
	return base64.StdEncoding.EncodeToString(c.Ticket),
		base64.StdEncoding.EncodeToString(c.FullTicket),
		hex.EncodeToString(c.PSK[:])
}

// full_ticket has to survive the config round trip into the credential. If it
// silently did not, the client would be resumption-only and nothing would say
// so -- the failure is invisible, because resumption-only still works.
func TestOutboundCarriesTheFullHandshakeCompanion(t *testing.T) {
	ticket, fullTicket, psk := fullCreds(t)
	ob, err := NewOutbound(context.Background(), nil, log.NewNOPFactory().Logger(), "t",
		option.TwiddleOutboundOptions{
			ServerOptions: boxoption.ServerOptions{Server: "127.0.0.1", ServerPort: 443},
			Ticket:        ticket, FullTicket: fullTicket, PSK: psk,
			CoverSNI: "www.cloudflare.com",
		})
	if err != nil {
		t.Fatal(err)
	}
	o := ob.(*Outbound)
	if len(o.creds) != 1 {
		t.Fatalf("outbound holds %d credentials, want 1", len(o.creds))
	}
	if got := len(o.creds[0].FullTicket); got != tw.FullTicketLen {
		t.Errorf("credential carries a %d-byte companion, want %d; the client would be resumption-only",
			got, tw.FullTicketLen)
	}
	if o.cfg.Contacts == nil {
		t.Error("no contact memory, so every opening would be a resumption")
	}
}

// Provisioning gained full_ticket after clients were deployed with ticket and
// psk alone, so its absence must degrade rather than fail.
func TestOutboundWithoutAFullTicketIsResumptionOnly(t *testing.T) {
	_, ticket, psk := creds(t)
	ob, err := NewOutbound(context.Background(), nil, log.NewNOPFactory().Logger(), "t",
		option.TwiddleOutboundOptions{
			ServerOptions: boxoption.ServerOptions{Server: "127.0.0.1", ServerPort: 443},
			Ticket:        ticket, PSK: psk, CoverSNI: "www.cloudflare.com",
		})
	if err != nil {
		t.Fatalf("a config without full_ticket was rejected: %v", err)
	}
	if o := ob.(*Outbound); o.creds[0].FullTicket != nil {
		t.Error("a companion ticket appeared from nowhere")
	}
}

func TestOutboundRejectsABadFullTicket(t *testing.T) {
	_, ticket, psk := creds(t)
	for _, bad := range []string{"not base64!!", base64.StdEncoding.EncodeToString([]byte("short"))} {
		_, err := NewOutbound(context.Background(), nil, log.NewNOPFactory().Logger(), "t",
			option.TwiddleOutboundOptions{
				ServerOptions: boxoption.ServerOptions{Server: "127.0.0.1", ServerPort: 443},
				Ticket:        ticket, FullTicket: bad, PSK: psk, CoverSNI: "www.cloudflare.com",
			})
		if err == nil {
			t.Errorf("outbound accepted a bad full_ticket %q", bad)
		}
	}
}

// The kill switch has to actually reach the client config, or it is decoration.
func TestOutboundDisableFullHandshakeDropsTheContactMemory(t *testing.T) {
	ticket, fullTicket, psk := fullCreds(t)
	ob, err := NewOutbound(context.Background(), nil, log.NewNOPFactory().Logger(), "t",
		option.TwiddleOutboundOptions{
			ServerOptions: boxoption.ServerOptions{Server: "127.0.0.1", ServerPort: 443},
			Ticket:        ticket, FullTicket: fullTicket, PSK: psk,
			CoverSNI: "www.cloudflare.com", DisableFullHandshake: true,
		})
	if err != nil {
		t.Fatal(err)
	}
	if o := ob.(*Outbound); o.cfg.Contacts != nil {
		t.Error("disable_full_handshake left the contact memory in place")
	}
}

// A GO_AWAY reaching one dial must not disturb the streams already running on
// that tunnel.
//
// yamux's Close ends the session AND every stream on it, so retiring the cached
// session has to stop short of closing it: GO_AWAY means "no new streams", not
// "drop the ones in flight". Without that distinction a single late dial takes
// down every unrelated connection the tunnel was carrying.
func TestGoAwayLeavesLiveStreamsAlone(t *testing.T) {
	cover, err := tw.CoverFor("www.cloudflare.com")
	if err != nil {
		t.Fatal(err)
	}
	key, err := tw.NewTicketKey()
	if err != nil {
		t.Fatal(err)
	}
	credential, err := key.Issue(1, cover.TicketLen)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	sessions := make(chan *yamux.Session, 2)
	replay := tw.NewReplayCache(8, 0)
	go func() {
		for range 2 {
			raw, err := listener.Accept()
			if err != nil {
				return
			}
			go func(raw net.Conn) {
				conn, err := tw.Server(raw, tw.ServerConfig{
					TicketKey: key, Cover: cover, Replay: replay,
				})
				if err != nil {
					raw.Close()
					return
				}
				session, err := yamux.Server(conn, muxConfig())
				if err != nil {
					conn.Close()
					return
				}
				sessions <- session
			}(raw)
		}
	}()

	host, portString, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portString)
	if err != nil {
		t.Fatal(err)
	}
	created, err := NewOutbound(context.Background(), nil, log.NewNOPFactory().Logger(), "t",
		option.TwiddleOutboundOptions{
			ServerOptions: boxoption.ServerOptions{Server: host, ServerPort: uint16(port)},
			Ticket:        base64.StdEncoding.EncodeToString(credential.Ticket),
			PSK:           hex.EncodeToString(credential.PSK[:]),
			CoverSNI:      cover.Host,
			HelloPool:     testPool(t),
		})
	if err != nil {
		t.Fatal(err)
	}
	out := created.(*Outbound)
	defer out.Close()

	// A stream that stays open for the whole test: this is the bystander.
	first, err := out.DialContext(context.Background(), "tcp", M.ParseSocksaddr("example.com:443"))
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	firstSession := <-sessions
	defer firstSession.Close()
	firstStream, err := firstSession.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer firstStream.Close()
	if _, err := readDestination(firstStream); err != nil {
		t.Fatal(err)
	}

	if err := firstSession.GoAway(); err != nil {
		t.Fatal(err)
	}
	if _, err := out.sess.Ping(); err != nil {
		t.Fatal(err)
	}

	// The dial that meets GO_AWAY. It must succeed on a replacement tunnel.
	second, err := out.DialContext(context.Background(), "tcp", M.ParseSocksaddr("example.org:443"))
	if err != nil {
		t.Fatalf("dial did not replace the GO_AWAY session: %v", err)
	}
	defer second.Close()
	secondSession := <-sessions
	defer secondSession.Close()
	secondStream, err := secondSession.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer secondStream.Close()
	if _, err := readDestination(secondStream); err != nil {
		t.Fatal(err)
	}

	// The assertion this test exists for: the bystander still carries traffic.
	want := []byte("the bystander is still connected")
	if err := first.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := first.Write(want); err != nil {
		t.Fatalf("a live stream was torn down by an unrelated dial's GO_AWAY: %v", err)
	}
	if err := firstStream.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(want))
	if _, err := io.ReadFull(firstStream, got); err != nil {
		t.Fatalf("the egress side of a live stream did not survive the GO_AWAY: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("bystander carried %q, want %q", got, want)
	}
}

// A stream that opens and never names a destination must be dropped rather than
// held. Mux is what makes this worth bounding: the peer pays once for the
// connection and the egress pays per stream, so an unbounded prologue is a
// goroutine faucet for anyone holding a valid credential.
func TestSilentStreamIsDroppedNotHeld(t *testing.T) {
	prev := destinationReadTimeout
	destinationReadTimeout = 150 * time.Millisecond
	t.Cleanup(func() { destinationReadTimeout = prev })

	serverConn, clientConn := net.Pipe()
	defer clientConn.Close()
	serverSession, err := yamux.Server(serverConn, muxConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer serverSession.Close()
	clientSession, err := yamux.Client(clientConn, muxConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer clientSession.Close()

	ib := &Inbound{logger: log.NewNOPFactory().Logger()}
	go ib.acceptStreams(context.Background(), serverSession, adapter.InboundContext{}, func(error) {})

	stream, err := clientSession.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()

	// Say nothing. The egress must give up and close the stream on its own.
	//
	// The assertion is on ELAPSED TIME, not on the error: yamux returns its own
	// timeout rather than os.ErrDeadlineExceeded, so an error-kind check passes
	// whether the egress dropped the stream or the client's own deadline
	// expired -- which is to say it would pass with no prologue deadline at all.
	// Timing separates them: a dropped stream returns in about
	// destinationReadTimeout, a held one only when the client gives up.
	const clientPatience = 3 * time.Second
	if err := stream.SetReadDeadline(time.Now().Add(clientPatience)); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 1)
	start := time.Now()
	_, err = stream.Read(buf)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("a silent stream was answered rather than dropped")
	}
	if elapsed > clientPatience/3 {
		t.Fatalf("the egress held a silent stream for %v; the %v prologue deadline did not fire",
			elapsed, destinationReadTimeout)
	}
}

// Close must tear down sessions left draining after a GO_AWAY, not just the
// cached one. Retiring without closing is right while the process runs -- live
// streams finish -- but at shutdown "let the peer finish" stops being the trade
// we want, and a drained session is unreferenced so nothing else can reach it.
func TestCloseTearsDownDrainingSessions(t *testing.T) {
	cover, err := tw.CoverFor("www.cloudflare.com")
	if err != nil {
		t.Fatal(err)
	}
	key, err := tw.NewTicketKey()
	if err != nil {
		t.Fatal(err)
	}
	credential, err := key.Issue(1, cover.TicketLen)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	sessions := make(chan *yamux.Session, 2)
	replay := tw.NewReplayCache(8, 0)
	go func() {
		for range 2 {
			raw, err := listener.Accept()
			if err != nil {
				return
			}
			go func(raw net.Conn) {
				conn, err := tw.Server(raw, tw.ServerConfig{
					TicketKey: key, Cover: cover, Replay: replay,
				})
				if err != nil {
					raw.Close()
					return
				}
				session, err := yamux.Server(conn, muxConfig())
				if err != nil {
					conn.Close()
					return
				}
				sessions <- session
			}(raw)
		}
	}()

	host, portString, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portString)
	if err != nil {
		t.Fatal(err)
	}
	created, err := NewOutbound(context.Background(), nil, log.NewNOPFactory().Logger(), "t",
		option.TwiddleOutboundOptions{
			ServerOptions: boxoption.ServerOptions{Server: host, ServerPort: uint16(port)},
			Ticket:        base64.StdEncoding.EncodeToString(credential.Ticket),
			PSK:           hex.EncodeToString(credential.PSK[:]),
			CoverSNI:      cover.Host,
			HelloPool:     testPool(t),
		})
	if err != nil {
		t.Fatal(err)
	}
	out := created.(*Outbound)

	first, err := out.DialContext(context.Background(), "tcp", M.ParseSocksaddr("example.com:443"))
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	firstSession := <-sessions
	defer firstSession.Close()
	firstStream, err := firstSession.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer firstStream.Close()
	if _, err := readDestination(firstStream); err != nil {
		t.Fatal(err)
	}

	// GO_AWAY retires the client session without closing it, then a second dial
	// replaces it -- so the first is now draining and unreferenced.
	if err := firstSession.GoAway(); err != nil {
		t.Fatal(err)
	}
	if _, err := out.sess.Ping(); err != nil {
		t.Fatal(err)
	}
	drained := out.sess
	second, err := out.DialContext(context.Background(), "tcp", M.ParseSocksaddr("example.org:443"))
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	secondSession := <-sessions
	defer secondSession.Close()

	out.sessMu.Lock()
	tracked := len(out.draining)
	out.sessMu.Unlock()
	if tracked != 1 {
		t.Fatalf("%d draining sessions tracked, want 1", tracked)
	}
	if drained.IsClosed() {
		t.Fatal("the drained session was closed before shutdown")
	}

	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	if !drained.IsClosed() {
		t.Fatal("Close left a draining session open")
	}
}

// A dial arriving after Close must not build a new tunnel.
//
// Close nils the cached session, which is exactly what ensureSession reads as
// "no tunnel yet" -- so without a closed flag the outbound quietly resurrects
// itself and holds a connection nothing will ever close.
func TestDialAfterCloseDoesNotResurrectTheOutbound(t *testing.T) {
	_, ticket, psk := creds(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	var accepted int64
	go func() {
		for {
			c, err := listener.Accept()
			if err != nil {
				return
			}
			atomic.AddInt64(&accepted, 1)
			c.Close()
		}
	}()

	host, portString, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portString)
	if err != nil {
		t.Fatal(err)
	}
	created, err := NewOutbound(context.Background(), nil, log.NewNOPFactory().Logger(), "t",
		option.TwiddleOutboundOptions{
			ServerOptions: boxoption.ServerOptions{Server: host, ServerPort: uint16(port)},
			Ticket:        ticket, PSK: psk, CoverSNI: "www.cloudflare.com",
			HelloPool: testPool(t),
		})
	if err != nil {
		t.Fatal(err)
	}
	out := created.(*Outbound)
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}

	if _, err := out.DialContext(context.Background(), "tcp", M.ParseSocksaddr("example.com:443")); err == nil {
		t.Fatal("a dial after Close built a new tunnel")
	} else if !errors.Is(err, net.ErrClosed) {
		t.Fatalf("dial after Close reported %v, want net.ErrClosed", err)
	}
	if n := atomic.LoadInt64(&accepted); n != 0 {
		t.Errorf("a closed outbound opened %d connections", n)
	}
}

func TestStartShapingOption(t *testing.T) {
	ctx := context.Background()
	logger := log.NewNOPFactory().Logger()
	key, ticket, psk := creds(t)
	in := option.TwiddleInboundOptions{TicketKey: key, MasqueradeUpstream: "www.cloudflare.com:443"}
	out := option.TwiddleOutboundOptions{
		ServerOptions: boxoption.ServerOptions{Server: "127.0.0.1", ServerPort: 1},
		Ticket:        ticket, PSK: psk, CoverSNI: "www.cloudflare.com",
	}
	for _, tc := range []struct {
		name        string
		mode        string
		v1, v2Error bool
		v2Mode      tw.StartMode
	}{
		{"unset", "", false, false, tw.StartSchedule},
		{"sizes", "sizes", true, false, tw.StartSizes},
		{"schedule", "schedule", true, false, tw.StartSchedule},
		{"unknown", "lockstep", true, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in.StartShaping, out.StartShaping = tc.mode, tc.mode
			check := func(err error, want bool) {
				t.Helper()
				if want {
					require.Error(t, err)
				} else {
					require.NoError(t, err)
				}
			}
			ib, err := NewInbound(ctx, &echoRouter{}, logger, "in", in)
			check(err, tc.v1)
			if err == nil {
				require.Nil(t, ib.(*Inbound).cfg.StartShaping, "twiddle must not shape")
				ib.Close()
			}
			ob, err := NewOutbound(ctx, nil, logger, "out", out)
			check(err, tc.v1)
			if err == nil {
				require.Nil(t, ob.(*Outbound).cfg.StartShaping, "twiddle must not shape")
				require.Zero(t, ob.(*Outbound).ProbeTimeoutHint(), "twiddle keeps the default probe timeout")
				ob.(*Outbound).Close()
			}
			ib, err = NewInbound2(ctx, &echoRouter{}, logger, "in", in)
			check(err, tc.v2Error)
			if err == nil {
				require.NotNil(t, ib.(*Inbound).cfg.StartShaping)
				require.Equal(t, tc.v2Mode, ib.(*Inbound).cfg.StartMode)
				ib.Close()
			}
			ob, err = NewOutbound2(ctx, nil, logger, "out", out)
			check(err, tc.v2Error)
			if err == nil {
				require.NotNil(t, ob.(*Outbound).cfg.StartShaping)
				require.Equal(t, tc.v2Mode, ob.(*Outbound).cfg.StartMode)
				wantHint := time.Duration(0)
				if tc.v2Mode == tw.StartSchedule {
					wantHint = 10 * time.Second
				}
				require.Equal(t, wantHint, ob.(*Outbound).ProbeTimeoutHint(), "only schedule mode takes turns")
				ob.(*Outbound).Close()
			}
		})
	}
}

// TestTwiddle2RegistersItsOwnConstructors builds twiddle2 through the
// registries a box uses, so a registration pointing at twiddle's constructors
// would fail here.
func TestTwiddle2RegistersItsOwnConstructors(t *testing.T) {
	ctx := context.Background()
	logger := log.NewNOPFactory().Logger()
	key, ticket, psk := creds(t)
	inbounds := inbound.NewRegistry()
	RegisterInbound(inbounds)
	outbounds := outbound.NewRegistry()
	RegisterOutbound(outbounds)

	ib, err := inbounds.Create(ctx, &echoRouter{}, logger, "in", constant.TypeTwiddle2,
		&option.TwiddleInboundOptions{TicketKey: key, MasqueradeUpstream: "www.cloudflare.com:443", StartShaping: "sizes"})
	require.NoError(t, err)
	defer ib.Close()
	require.Equal(t, constant.TypeTwiddle2, ib.Type())
	require.Equal(t, tw.StartSizes, ib.(*Inbound).cfg.StartMode)
	require.NotNil(t, ib.(*Inbound).cfg.StartShaping)

	ob, err := outbounds.CreateOutbound(ctx, nil, logger, "out", constant.TypeTwiddle2,
		&option.TwiddleOutboundOptions{
			ServerOptions: boxoption.ServerOptions{Server: "127.0.0.1", ServerPort: 1},
			Ticket:        ticket, PSK: psk, CoverSNI: "www.cloudflare.com",
		})
	require.NoError(t, err)
	defer ob.(*Outbound).Close()
	require.Equal(t, constant.TypeTwiddle2, ob.Type())
	require.Equal(t, tw.StartSchedule, ob.(*Outbound).cfg.StartMode)
	require.NotNil(t, ob.(*Outbound).cfg.StartShaping)
}
