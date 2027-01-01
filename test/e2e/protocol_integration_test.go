package e2e

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	sbox "github.com/sagernet/sing-box"
	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/service"
	"github.com/sagernet/sing/service/pause"
	"github.com/stretchr/testify/require"

	box "github.com/getlantern/lantern-box"
	lboption "github.com/getlantern/lantern-box/option"
	"github.com/getlantern/lantern-box/protocol/group/autoselect"
	"github.com/getlantern/lantern-box/tracker/clientcontext"
	tw "github.com/getlantern/twiddle"
)

type protocolPair struct {
	network, in, out string
	cancelHandshake  bool
}

var vlessPair = protocolPair{network: "tcp",
	in:  `{"type":"vless","tag":"in","listen":"127.0.0.1","listen_port":%d,"users":[{"uuid":"84fe59e3-179f-4469-8326-a52cf6487d84"}]}`,
	out: `{"type":"vless","server":"127.0.0.1","server_port":%d,"uuid":"84fe59e3-179f-4469-8326-a52cf6487d84"}`}

func twiddlePair(t *testing.T, typ string) protocolPair {
	t.Helper()
	const host = "www.cloudflare.com"
	key, err := tw.NewTicketKey()
	require.NoError(t, err)
	cover, err := tw.CoverFor(host)
	require.NoError(t, err)
	cred, err := key.Issue(1, cover.TicketLen)
	require.NoError(t, err)
	return protocolPair{network: "tcp", cancelHandshake: true,
		in:  fmt.Sprintf(`{"type":%q,"tag":"in","listen":"127.0.0.1","listen_port":%%d,"ticket_key":"%x","cover_host":%q,"masquerade_upstream":"127.0.0.1:443"}`, typ, key[:], host),
		out: fmt.Sprintf(`{"type":%q,"server":"127.0.0.1","server_port":%%d,"ticket":%q,"psk":"%x","cover_sni":%q}`, typ, base64.StdEncoding.EncodeToString(cred.Ticket), cred.PSK[:], host)}
}

func TestProtocolIntegration(t *testing.T) {
	t.Run("Shadowsocks2022", func(t *testing.T) {
		runProtocolIntegration(t, protocolPair{network: "tcp",
			in:  `{"type":"shadowsocks","tag":"in","listen":"127.0.0.1","listen_port":%d,"method":"2022-blake3-chacha20-poly1305","password":"` + ssPassword + `"}`,
			out: `{"type":"shadowsocks","server":"127.0.0.1","server_port":%d,"method":"2022-blake3-chacha20-poly1305","password":"` + ssPassword + `"}`})
	})
	t.Run("VLESS", func(t *testing.T) { runProtocolIntegration(t, vlessPair) })
	t.Run("Samizdat", func(t *testing.T) {
		in, out := samizdatPair(t, "", "")
		runProtocolIntegration(t, protocolPair{network: "tcp", in: in, out: out, cancelHandshake: true})
	})
	t.Run("Twiddle", func(t *testing.T) { runProtocolIntegration(t, twiddlePair(t, "twiddle")) })
	t.Run("Twiddle2Schedule", func(t *testing.T) { runProtocolIntegration(t, twiddlePair(t, "twiddle2")) })
	t.Run("Mixed", func(t *testing.T) {
		f := newProtocolFixture(t, vlessPair, twiddlePair(t, "twiddle"))
		f.warm(t)
		f.tcp(t)
	})
	t.Run("ColdFailover", func(t *testing.T) {
		f := newProtocolFixture(t, twiddlePair(t, "twiddle"), vlessPair)
		f.relays["a"].reject.Store(true)
		origin := listenLoopbackTCP(t)
		stream := f.open(t, origin, "cold failover")
		require.Positive(t, f.relays["a"].conns.Load())
		require.Equal(t, "b", stream.exit)
		stream.send(t, []byte("delivered once"))
	})
	t.Run("HealthyPause", func(t *testing.T) {
		pair := twiddlePair(t, "twiddle")
		f := newProtocolFixture(t, pair, pair)
		f.warm(t)
		origin := listenLoopbackTCP(t)
		stream := f.open(t, origin, "paused")
		chunk := bytes.Repeat([]byte("progress"), 1024)
		stream.send(t, chunk)
		stream.send(t, chunk)
		stream.expectReadTimeout(t, 5*time.Second)
		stream.send(t, chunk)
		stream.client.Close()
		next := f.open(t, origin, "after pause")
		require.Equal(t, stream.exit, next.exit)
		next.send(t, []byte("same exit"))
		require.Equal(t, stream.exit, f.group.Now())
	})
	t.Run("TunnelLoss", func(t *testing.T) {
		pair := twiddlePair(t, "twiddle")
		f := newProtocolFixture(t, pair, pair)
		origin := listenLoopbackTCP(t)
		first := f.open(t, origin, "first")
		first.send(t, []byte("ready"))
		other := f.open(t, listenLoopbackTCP(t), "second")
		require.Equal(t, first.exit, other.exit)
		other.send(t, []byte("sharing"))
		relay := f.relays[first.exit]
		require.EqualValues(t, 1, relay.conns.Load())
		require.NoError(t, relay.latest.Load().Close())
		for _, stream := range []protocolStream{first, other} {
			n, err := stream.client.Read(make([]byte, 1))
			require.Zero(t, n)
			require.Error(t, err)
			var timeout net.Error
			require.False(t, errors.As(err, &timeout) && timeout.Timeout(), "tunnel loss did not reach stream")
			stream.client.Close()
		}
		retry := f.open(t, origin, "fresh request")
		retry.send(t, []byte("reconnected"))
		require.Equal(t, first.exit, retry.exit)
		require.EqualValues(t, 2, relay.conns.Load())
	})
}

const protocolTimeout = 15 * time.Second
const integrationDeviceID = "integration"

func installProtocolInjector(t *testing.T, ctx context.Context, tags ...string) {
	t.Helper()
	injector := clientcontext.NewInjector(func() clientcontext.ClientInfo {
		return clientcontext.ClientInfo{DeviceID: integrationDeviceID}
	}, tags...)
	require.NoError(t, injector.Install(ctx))
}

type protocolExit struct {
	*clientcontext.Manager
	tag     string
	fixture *protocolFixture
}

func (p *protocolExit) observe(conn any, port uint16) {
	info, ok := clientcontext.InfoFromConn(conn)
	f := p.fixture
	f.mu.Lock()
	defer f.mu.Unlock()
	if port == f.probePort && !ok {
		f.probes[p.tag] = true
		return
	}
	f.visits[port] = append(f.visits[port], protocolVisit{p.tag, info.DeviceID})
}

func (p *protocolExit) RoutedConnection(ctx context.Context, c net.Conn, m adapter.InboundContext, r adapter.Rule, o adapter.Outbound) net.Conn {
	c = p.Manager.RoutedConnection(ctx, c, m, r, o)
	p.observe(c, m.Destination.Port)
	return c
}

func (p *protocolExit) RoutedPacketConnection(ctx context.Context, c N.PacketConn, m adapter.InboundContext, r adapter.Rule, o adapter.Outbound) N.PacketConn {
	c = p.Manager.RoutedPacketConnection(ctx, c, m, r, o)
	p.observe(c, 0)
	return c
}

type protocolVisit struct{ tag, device string }

type protocolFixture struct {
	group     *autoselect.MutableAutoSelect
	pause     pause.Manager
	relays    map[string]*countingRelay
	mu        sync.Mutex
	probePort uint16
	probes    map[string]bool
	visits    map[uint16][]protocolVisit
}

func runProtocolIntegration(t *testing.T, pair protocolPair) {
	f := newProtocolFixture(t, pair, pair)
	if pair.cancelHandshake {
		t.Run("CancelHandshake", pair.testHandshakeCancellation)
	}
	t.Run("Cold", func(t *testing.T) {
		origin := listenLoopbackTCP(t)
		first := f.open(t, origin, "cold")
		first.send(t, []byte("cold response"))
		require.Equal(t, first.exit, f.group.Now())
		f.mu.Lock()
		defer f.mu.Unlock()
		require.Empty(t, f.probes)
	})
	f.warm(t)
	t.Run("UDP", f.udp)
	t.Run("TCP", f.tcp)
}

func newProtocolFixture(t *testing.T, a, b protocolPair) *protocolFixture {
	t.Helper()
	probe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	t.Cleanup(probe.Close)
	clientCtx := pause.WithDefaultManager(box.BaseContext())
	f := &protocolFixture{
		pause:     service.FromContext[pause.Manager](clientCtx),
		relays:    make(map[string]*countingRelay),
		probePort: M.SocksaddrFromNet(probe.Listener.Addr()).Port,
		probes:    make(map[string]bool),
		visits:    make(map[uint16][]protocolVisit),
	}
	f.pause.DevicePause()
	t.Cleanup(func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		require.Empty(t, f.visits, "unexpected requests or attributed probes")
	})
	tags := []string{"a", "b"}
	installProtocolInjector(t, clientCtx, tags...)
	opts := mustOptions(clientCtx, t, fmt.Sprintf(`{"log":{"level":"error"},"outbounds":[{"type":"mutableautoselect","tag":"auto","outbounds":["a","b"],"url":%q}]}`, probe.URL))
	for i, pair := range []protocolPair{a, b} {
		tag := tags[i]
		ctx := box.BaseContext()
		var port uint16
		startBoxOnFreePortsWith(t, ctx, func(free func(string) uint16) option.Options {
			port = free(pair.network)
			return mustOptions(ctx, t, fmt.Sprintf(`{"log":{"level":"error"},"inbounds":[%s],"outbounds":[{"type":"direct","tag":"exit"}]}`, fmt.Sprintf(pair.in, port)))
		}, func(b *sbox.Box) {
			manager := clientcontext.NewManager(clientcontext.MatchBounds{Inbound: []string{"any"}, Outbound: []string{"any"}}, log.NewNOPFactory().NewLogger(""))
			b.Router().AppendTracker(&protocolExit{manager, tag, f})
		})
		member := mustOptions(clientCtx, t, fmt.Sprintf(`{"outbounds":[%s]}`, fmt.Sprintf(pair.out, port))).Outbounds[0]
		member.Tag = tag
		if member.Type == "twiddle" || member.Type == "twiddle2" {
			relay := startCountingRelay(t, port)
			f.relays[tag] = relay
			member.Options.(*lboption.TwiddleOutboundOptions).ServerPort = relay.port
		}
		opts.Outbounds = append(opts.Outbounds, member)
	}
	client := startBoxOnFreePorts(t, clientCtx, func(func(string) uint16) option.Options { return opts })
	outbound, ok := client.Outbound().Outbound("auto")
	require.True(t, ok)
	f.group = outbound.(*autoselect.MutableAutoSelect)
	return f
}

func (f *protocolFixture) warm(t *testing.T) {
	t.Helper()
	f.pause.DeviceWake()
	ctx, cancel := context.WithTimeout(t.Context(), protocolTimeout)
	defer cancel()
	results, err := f.group.URLTest(ctx)
	require.NoError(t, err)
	require.Len(t, results, 2)
	f.mu.Lock()
	defer f.mu.Unlock()
	require.Len(t, f.probes, 2)
	require.Empty(t, f.visits, "probe carried user metadata")
}

func (f *protocolFixture) visit(t *testing.T, port uint16) string {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	events := f.visits[port]
	require.Len(t, events, 1, "expected one request at port %d", port)
	delete(f.visits, port)
	require.Equal(t, integrationDeviceID, events[0].device)
	return events[0].tag
}

func (f *protocolFixture) udp(t *testing.T) {
	echo := echoServer(t, "udp4", "127.0.0.1:0")
	require.NotNil(t, echo)
	ctx, cancel := context.WithTimeout(t.Context(), protocolTimeout)
	defer cancel()
	start := time.Now()
	c, err := f.group.ListenPacket(ctx, M.SocksaddrFromNet(echo.LocalAddr()))
	require.NoError(t, err)
	defer c.Close()
	dial := time.Since(start)
	watchdog := time.AfterFunc(protocolTimeout, func() { c.Close() })
	defer watchdog.Stop()
	payload := []byte("first datagram")
	start = time.Now()
	n, err := c.WriteTo(payload, echo.LocalAddr())
	write := time.Since(start)
	require.NoError(t, err)
	require.Equal(t, len(payload), n)
	buf := make([]byte, 1024)
	n, from, err := c.ReadFrom(buf)
	require.NoError(t, err)
	require.Equal(t, echo.LocalAddr().String(), from.String())
	require.Equal(t, payload, buf[:n])
	t.Logf("setup=%v first write=%v echo from write start=%v exit=%s", dial, write, time.Since(start), f.visit(t, 0))
}

func listenLoopbackTCP(t *testing.T) *net.TCPListener {
	t.Helper()
	origin, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	t.Cleanup(func() { origin.Close() })
	return origin
}

type protocolStream struct {
	client, peer net.Conn
	exit         string
}

func (f *protocolFixture) open(t *testing.T, origin *net.TCPListener, request string) protocolStream {
	t.Helper()
	dest := M.SocksaddrFromNet(origin.Addr())
	ctx, cancel := context.WithTimeout(t.Context(), protocolTimeout)
	t.Cleanup(cancel)
	start := time.Now()
	c, err := f.group.DialContext(ctx, "tcp", dest)
	require.NoError(t, err)
	t.Cleanup(func() { c.Close() })
	dial := time.Since(start)
	watchdog := time.AfterFunc(protocolTimeout, func() { c.Close() })
	t.Cleanup(func() { watchdog.Stop() })
	require.NoError(t, c.SetDeadline(time.Now().Add(protocolTimeout)))
	start = time.Now()
	n, err := c.Write([]byte(request))
	write := time.Since(start)
	require.NoError(t, err)
	require.Equal(t, len(request), n)
	require.NoError(t, origin.SetDeadline(time.Now().Add(protocolTimeout)))
	peer, err := origin.Accept()
	require.NoError(t, err)
	t.Cleanup(func() { peer.Close() })
	require.NoError(t, peer.SetDeadline(time.Now().Add(protocolTimeout)))
	readProtocolBytes(t, peer, []byte(request))
	tag := f.visit(t, dest.Port)
	t.Logf("%s exit=%s dial=%v first write=%v delivered from write start=%v", request, tag, dial, write, time.Since(start))
	return protocolStream{c, peer, tag}
}

func (s protocolStream) send(t *testing.T, payload []byte) {
	t.Helper()
	start := time.Now()
	n, err := s.peer.Write(payload)
	require.NoError(t, err)
	require.Equal(t, len(payload), n)
	first := readProtocolBytes(t, s.client, payload)
	t.Logf("first read=%v delivered %d bytes in %v", first.Sub(start), n, time.Since(start))
}

func (s protocolStream) expectReadTimeout(t *testing.T, wait time.Duration) {
	t.Helper()
	require.NoError(t, s.client.SetReadDeadline(time.Now().Add(wait)))
	n, err := s.client.Read(make([]byte, 1))
	requireReadTimeout(t, n, err)
	require.NoError(t, s.client.SetReadDeadline(time.Now().Add(protocolTimeout)))
}

func requireReadTimeout(t *testing.T, n int, err error) {
	t.Helper()
	var timeout net.Error
	require.ErrorAs(t, err, &timeout)
	require.True(t, timeout.Timeout())
	require.Zero(t, n)
}

func (f *protocolFixture) tcp(t *testing.T) {
	origin := listenLoopbackTCP(t)
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := f.group.DialContext(canceled, "tcp", M.SocksaddrFromNet(origin.Addr()))
	require.ErrorIs(t, err, context.Canceled)
	original := f.open(t, origin, "original")
	primary := original.exit
	require.Equal(t, primary, f.group.Now())
	chunk := bytes.Repeat([]byte("abcdefgh"), 1024)
	original.send(t, chunk)
	original.send(t, chunk)
	healthy := f.open(t, listenLoopbackTCP(t), "healthy")
	require.Equal(t, primary, healthy.exit)
	healthy.send(t, chunk)
	healthy.send(t, chunk)
	// Block in the middle of the selector's 4–8 second freeze window.
	require.NoError(t, original.client.SetReadDeadline(time.Now().Add(6*time.Second)))
	start := time.Now()
	type readResult struct {
		n   int
		err error
	}
	blocked := make(chan readResult, 1)
	go func() {
		n, err := original.client.Read(make([]byte, 1))
		blocked <- readResult{n, err}
	}()
	healthy.expectReadTimeout(t, 250*time.Millisecond)
	healthy.send(t, chunk)
	require.Equal(t, primary, f.group.Now())
	result := <-blocked
	requireReadTimeout(t, result.n, result.err)
	t.Logf("blocked read=%v", time.Since(start))
	original.client.Close()
	require.Equal(t, primary, f.group.Now())
	retry := f.open(t, origin, "retry")
	require.NotEqual(t, primary, retry.exit)
	retry.send(t, chunk)
	retry.send(t, chunk)
	require.Equal(t, primary, f.group.Now())
	retry.send(t, chunk)
	require.Equal(t, retry.exit, f.group.Now())
	healthy.send(t, []byte("still open"))
	require.NoError(t, retry.peer.Close())
	n, err := retry.client.Read(make([]byte, 1))
	require.Zero(t, n)
	require.ErrorIs(t, err, io.EOF)
}

func readProtocolBytes(t *testing.T, c net.Conn, want []byte) time.Time {
	t.Helper()
	buf := make([]byte, len(want))
	n, err := c.Read(buf)
	first := time.Now()
	require.NoError(t, err)
	require.Positive(t, n)
	_, err = io.ReadFull(c, buf[n:])
	require.NoError(t, err)
	require.Equal(t, want, buf)
	return first
}

func (pair protocolPair) testHandshakeCancellation(t *testing.T) {
	var port int
	var waitForHello func()
	if pair.network == "udp" {
		socket, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		require.NoError(t, err)
		defer socket.Close()
		port = socket.LocalAddr().(*net.UDPAddr).Port
		waitForHello = func() {
			require.NoError(t, socket.SetReadDeadline(time.Now().Add(protocolTimeout)))
			_, _, err := socket.ReadFrom(make([]byte, 2048))
			require.NoError(t, err)
		}
	} else {
		l := listenLoopbackTCP(t)
		port = l.Addr().(*net.TCPAddr).Port
		waitForHello = func() {
			require.NoError(t, l.SetDeadline(time.Now().Add(protocolTimeout)))
			c, err := l.Accept()
			require.NoError(t, err)
			t.Cleanup(func() { c.Close() })
			require.NoError(t, c.SetReadDeadline(time.Now().Add(protocolTimeout)))
			_, err = io.ReadFull(c, make([]byte, 1))
			require.NoError(t, err)
		}
	}
	ctx := box.BaseContext()
	installProtocolInjector(t, ctx, "cold")
	client := startBoxOnFreePorts(t, ctx, func(func(string) uint16) option.Options {
		raw := fmt.Sprintf(`{"log":{"level":"error"},"outbounds":[%s]}`, fmt.Sprintf(pair.out, port))
		opts := mustOptions(ctx, t, raw)
		opts.Outbounds[0].Tag = "cold"
		return opts
	})
	member, ok := client.Outbound().Outbound("cold")
	require.True(t, ok)
	dialCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		c, err := member.DialContext(dialCtx, "tcp", M.ParseSocksaddr("127.0.0.1:443"))
		if c != nil {
			c.Close()
		}
		done <- err
	}()
	waitForHello()
	start := time.Now()
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
		t.Logf("handshake canceled in %v", time.Since(start))
	case <-time.After(protocolTimeout):
		t.Fatal("cancellation did not unblock dial")
	}
}
