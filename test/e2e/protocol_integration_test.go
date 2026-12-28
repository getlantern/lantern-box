package e2e

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	sbox "github.com/sagernet/sing-box"
	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common/json"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/stretchr/testify/require"

	box "github.com/getlantern/lantern-box"
	"github.com/getlantern/lantern-box/protocol/group/autoselect"
	"github.com/getlantern/lantern-box/tracker/clientcontext"
	tw "github.com/getlantern/twiddle"
)

func TestProtocolIntegration(t *testing.T) {
	t.Run("Shadowsocks2022", func(t *testing.T) {
		runProtocolIntegration(t, "tcp",
			`{"type":"shadowsocks","tag":"in","listen":"127.0.0.1","listen_port":%d,"method":"2022-blake3-chacha20-poly1305","password":"`+ssPassword+`"}`,
			`{"type":"shadowsocks","server":"127.0.0.1","server_port":%d,"method":"2022-blake3-chacha20-poly1305","password":"`+ssPassword+`"}`)
	})
	t.Run("VLESS", func(t *testing.T) {
		runProtocolIntegration(t, "tcp",
			`{"type":"vless","tag":"in","listen":"127.0.0.1","listen_port":%d,"users":[{"uuid":"84fe59e3-179f-4469-8326-a52cf6487d84"}]}`,
			`{"type":"vless","server":"127.0.0.1","server_port":%d,"uuid":"84fe59e3-179f-4469-8326-a52cf6487d84"}`)
	})
	t.Run("Samizdat", func(t *testing.T) {
		in, out := samizdatPair(t, "", "")
		runProtocolIntegration(t, "tcp", in, out)
	})
	t.Run("Twiddle", func(t *testing.T) {
		const host = "www.cloudflare.com"
		key, err := tw.NewTicketKey()
		require.NoError(t, err)
		cover, err := tw.CoverFor(host)
		require.NoError(t, err)
		cred, err := key.Issue(1, cover.TicketLen)
		require.NoError(t, err)
		runProtocolIntegration(t, "tcp",
			fmt.Sprintf(`{"type":"twiddle","tag":"in","listen":"127.0.0.1","listen_port":%%d,"ticket_key":"%x","cover_host":%q,"masquerade_upstream":"127.0.0.1:443"}`, key[:], host),
			fmt.Sprintf(`{"type":"twiddle","server":"127.0.0.1","server_port":%%d,"ticket":%q,"psk":"%x","cover_sni":%q}`, base64.StdEncoding.EncodeToString(cred.Ticket), cred.PSK[:], host))
	})
}

const protocolTimeout = 15 * time.Second

type protocolExit struct {
	*clientcontext.Manager
	tag    string
	visits chan<- string
}

func (p *protocolExit) observe(conn any) {
	if info, ok := clientcontext.InfoFromConn(conn); ok && info.DeviceID == "integration" {
		select {
		case p.visits <- p.tag:
		default:
		}
	}
}

func (p *protocolExit) RoutedConnection(ctx context.Context, c net.Conn, m adapter.InboundContext, r adapter.Rule, o adapter.Outbound) net.Conn {
	c = p.Manager.RoutedConnection(ctx, c, m, r, o)
	p.observe(c)
	return c
}

func (p *protocolExit) RoutedPacketConnection(ctx context.Context, c N.PacketConn, m adapter.InboundContext, r adapter.Rule, o adapter.Outbound) N.PacketConn {
	c = p.Manager.RoutedPacketConnection(ctx, c, m, r, o)
	p.observe(c)
	return c
}

type protocolFixture struct {
	group  *autoselect.MutableAutoSelect
	visits <-chan string
}

func runProtocolIntegration(t *testing.T, network, in, out string) {
	probe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	t.Cleanup(probe.Close)
	parse := func(ctx context.Context, raw string) option.Options {
		opts, err := json.UnmarshalExtendedContext[option.Options](ctx, []byte(raw))
		require.NoError(t, err)
		return opts
	}
	visits := make(chan string, 8)
	clientCtx := box.BaseContext()
	tags := []string{"a", "b"}
	injector := clientcontext.NewInjector(func() clientcontext.ClientInfo { return clientcontext.ClientInfo{DeviceID: "integration"} }, tags...)
	require.NoError(t, injector.Install(clientCtx))
	opts := parse(clientCtx, fmt.Sprintf(`{"log":{"level":"error"},"outbounds":[{"type":"mutableautoselect","tag":"auto","outbounds":["a","b"],"url":%q}]}`, probe.URL))
	for _, tag := range tags {
		ctx := box.BaseContext()
		var port uint16
		startBoxOnFreePortsWith(t, ctx, func(free func(string) uint16) option.Options {
			port = free(network)
			return parse(ctx, fmt.Sprintf(`{"log":{"level":"error"},"inbounds":[%s],"outbounds":[{"type":"direct","tag":"exit"}]}`, fmt.Sprintf(in, port)))
		}, func(b *sbox.Box) {
			manager := clientcontext.NewManager(clientcontext.MatchBounds{Inbound: []string{"any"}, Outbound: []string{"any"}}, log.NewNOPFactory().NewLogger(""))
			b.Router().AppendTracker(&protocolExit{manager, tag, visits})
		})
		member := parse(clientCtx, fmt.Sprintf(`{"outbounds":[%s]}`, fmt.Sprintf(out, port))).Outbounds[0]
		member.Tag = tag
		opts.Outbounds = append(opts.Outbounds, member)
	}
	switch opts.Outbounds[1].Type {
	case "samizdat", "hysteria2x", "twiddle":
		t.Run("CancelHandshake", func(t *testing.T) { testHandshakeCancellation(t, network, out) })
	}
	client := startBoxOnFreePorts(t, clientCtx, func(func(string) uint16) option.Options { return opts })
	outbound, ok := client.Outbound().Outbound("auto")
	require.True(t, ok)
	group := outbound.(*autoselect.MutableAutoSelect)
	ctx, cancel := context.WithTimeout(t.Context(), protocolTimeout)
	defer cancel()
	results, err := group.URLTest(ctx)
	require.NoError(t, err)
	require.Len(t, results, 2)
	require.Empty(t, visits, "probe carried user metadata")
	f := protocolFixture{group, visits}
	t.Run("UDP", f.udp)
	t.Run("TCP", f.tcp)
}

func (f protocolFixture) visit(t *testing.T) string {
	t.Helper()
	select {
	case tag := <-f.visits:
		return tag
	case <-time.After(protocolTimeout):
		t.Fatal("no decoded ClientInfo at either proxy")
	}
	return ""
}

func (f protocolFixture) udp(t *testing.T) {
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
	t.Logf("setup=%v first write=%v echo from write start=%v exit=%s", dial, write, time.Since(start), f.visit(t))
}

func (f protocolFixture) tcp(t *testing.T) {
	group := f.group
	origin, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer origin.Close()
	dest := M.SocksaddrFromNet(origin.Addr())
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = group.DialContext(canceled, "tcp", dest)
	require.ErrorIs(t, err, context.Canceled)
	open := func(request string) (net.Conn, net.Conn, string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), protocolTimeout)
		t.Cleanup(cancel)
		start := time.Now()
		c, err := group.DialContext(ctx, "tcp", dest)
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
		tag := f.visit(t)
		t.Logf("%s exit=%s dial=%v first write=%v delivered from write start=%v", request, tag, dial, write, time.Since(start))
		return c, peer, tag
	}
	c, peer, tag := open("original")
	primary := group.Now()
	require.Equal(t, primary, tag)
	chunk := bytes.Repeat([]byte("abcdefgh"), 1024)
	send := func(c, peer net.Conn, payload []byte) {
		t.Helper()
		start := time.Now()
		n, err := peer.Write(payload)
		require.NoError(t, err)
		require.Equal(t, len(payload), n)
		first := readProtocolBytes(t, c, payload)
		t.Logf("first read=%v delivered %d bytes in %v", first.Sub(start), n, time.Since(start))
	}
	send(c, peer, chunk)
	send(c, peer, chunk)
	// Block in the middle of the selector's 4–8 second freeze window.
	require.NoError(t, c.SetReadDeadline(time.Now().Add(6*time.Second)))
	var b [1]byte
	start := time.Now()
	n, err := c.Read(b[:])
	var timeout net.Error
	require.ErrorAs(t, err, &timeout)
	require.True(t, timeout.Timeout())
	require.Zero(t, n)
	t.Logf("blocked read=%v", time.Since(start))
	c.Close()
	require.Equal(t, primary, group.Now())
	c, peer, tag = open("retry")
	require.NotEqual(t, primary, tag)
	send(c, peer, chunk)
	send(c, peer, chunk)
	require.Equal(t, primary, group.Now())
	send(c, peer, chunk)
	require.Equal(t, tag, group.Now())
	require.NoError(t, peer.Close())
	n, err = c.Read(b[:])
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

func testHandshakeCancellation(t *testing.T, network, out string) {
	var port int
	var waitForHello func()
	if network == "udp" {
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
		l, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
		require.NoError(t, err)
		defer l.Close()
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
	injector := clientcontext.NewInjector(func() clientcontext.ClientInfo { return clientcontext.ClientInfo{DeviceID: "integration"} }, "cold")
	require.NoError(t, injector.Install(ctx))
	client := startBoxOnFreePorts(t, ctx, func(func(string) uint16) option.Options {
		raw := fmt.Sprintf(`{"log":{"level":"error"},"outbounds":[%s]}`, fmt.Sprintf(out, port))
		opts, err := json.UnmarshalExtendedContext[option.Options](ctx, []byte(raw))
		require.NoError(t, err)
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
