package group

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing/common/buf"
	"github.com/sagernet/sing/common/json/badoption"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	lAdapter "github.com/getlantern/lantern-box/adapter"
	"github.com/getlantern/lantern-box/option"
	"github.com/getlantern/lantern-box/protocol/group/internal/dataplane"
	"github.com/getlantern/lantern-box/protocol/group/internal/grouptest"
)

// fakeOutbound hands out conns from server functions, so a test decides how
// each leg behaves.
type fakeOutbound struct {
	adapter.Outbound
	tag      string
	networks []string
	// stream, when set, runs the server side of each dialed conn.
	stream func(server net.Conn)
	// dialErr fails every dial.
	dialErr error
	// packet answers each datagram; nil drops it.
	packet func(p []byte) []byte
	// headroom, when set, makes packet conns require that much front
	// headroom in every buffer written to them, as SOCKS5 UDP does.
	headroom int
	// hang makes every dial wait for its context and return its error.
	hang bool
	// delay holds each stream dial this long before it succeeds.
	delay time.Duration
	// ctxBound closes each dialed conn when its dial context ends, as meek's
	// conns do.
	ctxBound bool
	// wrap, when set, wraps each dialed stream conn.
	wrap     func(net.Conn) net.Conn
	dialCtxs chan context.Context
	dials    atomic.Int32
	listens  atomic.Int32
}

func (f *fakeOutbound) hangUntilDone(ctx context.Context) error {
	if f.dialCtxs != nil {
		f.dialCtxs <- ctx
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(5 * time.Second): // fail a test that never cancels, rather than hang it
		return errors.New("fake dial was never cancelled")
	}
}

func (f *fakeOutbound) Tag() string  { return f.tag }
func (f *fakeOutbound) Type() string { return "fake" }
func (f *fakeOutbound) Network() []string {
	if f.networks != nil {
		return f.networks
	}
	return []string{"tcp", "udp"}
}

func (f *fakeOutbound) DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	f.dials.Add(1)
	if f.hang {
		return nil, f.hangUntilDone(ctx)
	}
	if f.dialErr != nil {
		return nil, f.dialErr
	}
	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	client, server := net.Pipe()
	go f.stream(server)
	if f.ctxBound {
		go func() {
			<-ctx.Done()
			client.Close()
		}()
	}
	if f.wrap != nil {
		return f.wrap(client), nil
	}
	return client, nil
}

func (f *fakeOutbound) ListenPacket(ctx context.Context, destination M.Socksaddr) (net.PacketConn, error) {
	f.listens.Add(1)
	if f.hang {
		return nil, f.hangUntilDone(ctx)
	}
	if f.dialErr != nil {
		return nil, f.dialErr
	}
	if f.headroom > 0 {
		return &headroomPacketConn{fakePacketConn: newFakePacketConn(f.packet), front: f.headroom}, nil
	}
	return newFakePacketConn(f.packet), nil
}

// answer replies to each read with prefix plus what it read.
func answer(prefix string) func(net.Conn) {
	return func(c net.Conn) {
		defer c.Close()
		buf := make([]byte, 4096)
		for {
			n, err := c.Read(buf)
			if err != nil {
				return
			}
			if _, err := c.Write(append([]byte(prefix), buf[:n]...)); err != nil {
				return
			}
		}
	}
}

// blackhole reads everything and never answers, like a censor dropping the
// flow after the ClientHello.
func blackhole(c net.Conn) {
	_, _ = io.Copy(io.Discard, c)
}

// reset closes the conn after the first read, like an injected RST.
func reset(c net.Conn) {
	buf := make([]byte, 4096)
	_, _ = c.Read(buf)
	c.Close()
}

type fakePacketConn struct {
	reply  func([]byte) []byte
	in     chan []byte
	closed chan struct{}
	once   sync.Once
	mu     sync.Mutex
	dl     time.Time
}

func newFakePacketConn(reply func([]byte) []byte) *fakePacketConn {
	return &fakePacketConn{reply: reply, in: make(chan []byte, 64), closed: make(chan struct{})}
}

func (c *fakePacketConn) ReadFrom(p []byte) (int, net.Addr, error) {
	c.mu.Lock()
	dl := c.dl
	c.mu.Unlock()
	var timeout <-chan time.Time
	if !dl.IsZero() {
		timer := time.NewTimer(time.Until(dl))
		defer timer.Stop()
		timeout = timer.C
	}
	select {
	case b := <-c.in:
		return copy(p, b), &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 443}, nil
	case <-c.closed:
		return 0, nil, net.ErrClosed
	case <-timeout:
		return 0, nil, os.ErrDeadlineExceeded
	}
}

func (c *fakePacketConn) WriteTo(p []byte, _ net.Addr) (int, error) {
	select {
	case <-c.closed:
		return 0, net.ErrClosed
	default:
	}
	if c.reply != nil {
		c.in <- c.reply(append([]byte(nil), p...))
	}
	return len(p), nil
}

func (c *fakePacketConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return nil
}
func (c *fakePacketConn) LocalAddr() net.Addr                { return &net.UDPAddr{} }
func (c *fakePacketConn) SetDeadline(t time.Time) error      { return c.SetReadDeadline(t) }
func (c *fakePacketConn) SetWriteDeadline(t time.Time) error { return nil }
func (c *fakePacketConn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	c.dl = t
	c.mu.Unlock()
	return nil
}

// headroomPacketConn panics, as sing's SOCKS5 and Shadowsocks packet conns
// do, when a buffer lacks the front headroom it declares.
type headroomPacketConn struct {
	*fakePacketConn
	front int
}

func (c *headroomPacketConn) FrontHeadroom() int { return c.front }

func (c *headroomPacketConn) WritePacket(buffer *buf.Buffer, destination M.Socksaddr) error {
	defer buffer.Release()
	buffer.ExtendHeader(c.front) // panics without room
	_, err := c.WriteTo(buffer.From(c.front), destination.UDPAddr())
	return err
}

func (c *headroomPacketConn) ReadPacket(buffer *buf.Buffer) (M.Socksaddr, error) {
	_, addr, err := buffer.ReadPacketFrom(c)
	return M.SocksaddrFromNet(addr), err
}

// dropBeforeRead closes the conn before reading, so the client's first
// write fails.
func dropBeforeRead(c net.Conn) { c.Close() }

func echoPacket(prefix string) func([]byte) []byte {
	return func(p []byte) []byte { return append([]byte(prefix), p...) }
}

type hedgeFixture struct {
	ctx   context.Context
	hedge *Hedge
	first *fakeOutbound
	then  *fakeOutbound
	mgr   *grouptest.Manager
}

func newHedgeFixture(t *testing.T, first, then *fakeOutbound, mutate func(*option.HedgeOutboundOptions)) *hedgeFixture {
	t.Helper()
	first.tag, then.tag = "first", "then"
	mgr := &grouptest.Manager{Members: map[string]adapter.Outbound{"first": first, "then": then}}
	ctx := service.ContextWithDefaultRegistry(context.Background())
	service.MustRegister[adapter.OutboundManager](ctx, mgr)
	opts := option.HedgeOutboundOptions{First: "first", Then: "then", CommitTimeout: badoption.Duration(100 * time.Millisecond)}
	if mutate != nil {
		mutate(&opts)
	}
	out, err := NewHedge(ctx, nil, log.NewNOPFactory().Logger(), "hedge", opts)
	require.NoError(t, err)
	require.NoError(t, out.(*Hedge).Start())
	return &hedgeFixture{ctx: ctx, hedge: out.(*Hedge), first: first, then: then, mgr: mgr}
}

// exchange writes req and returns the reply.
func exchange(t *testing.T, c net.Conn, req string) string {
	t.Helper()
	require.NoError(t, c.SetDeadline(time.Now().Add(5*time.Second)))
	_, err := c.Write([]byte(req))
	require.NoError(t, err)
	buf := make([]byte, 4096)
	n, err := c.Read(buf)
	require.NoError(t, err)
	return string(buf[:n])
}

var hedgeDest = M.ParseSocksaddr("www.youtube.com:443")

// tlsRecord and quicPacket dress a payload as the opening of a TLS or QUIC
// handshake, the only connections a hedge replays.
func tlsRecord(s string) string  { return "\x16\x03\x01" + s }
func quicPacket(s string) string { return "\xc0\x00\x00\x00\x01" + s }

func (f *hedgeFixture) verdict(host string) hedgeVerdict {
	return f.hedge.cache.verdict(hedgeKeyFor(context.Background(), "tcp", M.ParseSocksaddr(host)))
}

func TestHedgeCommitsToFirst(t *testing.T) {
	f := newHedgeFixture(t, &fakeOutbound{stream: answer("first:")}, &fakeOutbound{stream: answer("then:")}, nil)
	c, err := f.hedge.DialContext(f.ctx, "tcp", hedgeDest)
	require.NoError(t, err)
	defer c.Close()
	require.Equal(t, "first:hello", exchange(t, c, "hello"))
	require.Equal(t, "first:again", exchange(t, c, "again"))
	require.Zero(t, f.then.dials.Load())
	require.Equal(t, hedgeGood, f.verdict("www.youtube.com:443"))
}

func TestHedgeMovesWhenFirstNeverAnswers(t *testing.T) {
	f := newHedgeFixture(t, &fakeOutbound{stream: blackhole}, &fakeOutbound{stream: answer("then:")}, nil)
	c, err := f.hedge.DialContext(f.ctx, "tcp", hedgeDest)
	require.NoError(t, err)
	defer c.Close()

	start := time.Now()
	_, err = c.Write([]byte(tlsRecord("client-hello")))
	require.NoError(t, err)
	buf := make([]byte, 4096)
	require.NoError(t, c.SetReadDeadline(time.Now().Add(5*time.Second)))
	n, err := c.Read(buf)
	require.NoError(t, err)
	require.Equal(t, "then:"+tlsRecord("client-hello"), string(buf[:n]), "Then must receive the replayed bytes")
	require.Less(t, time.Since(start), 2*time.Second)
	require.Equal(t, "then:more", exchange(t, c, "more"), "later writes go to Then")
	require.EqualValues(t, 1, f.then.dials.Load())

	// Another host of the same site now skips First entirely.
	require.Equal(t, hedgeBad, f.verdict("rr3---sn-abc.youtube.com:443"))
	c2, err := f.hedge.DialContext(f.ctx, "tcp", M.ParseSocksaddr("rr3---sn-abc.youtube.com:443"))
	require.NoError(t, err)
	defer c2.Close()
	require.Equal(t, "then:x", exchange(t, c2, "x"))
	require.EqualValues(t, 1, f.first.dials.Load(), "a site known bad must not try First")
}

func TestHedgeMovesOnResetWithoutWaiting(t *testing.T) {
	f := newHedgeFixture(t, &fakeOutbound{stream: reset}, &fakeOutbound{stream: answer("then:")},
		func(o *option.HedgeOutboundOptions) { o.CommitTimeout = badoption.Duration(time.Minute) })
	c, err := f.hedge.DialContext(f.ctx, "tcp", hedgeDest)
	require.NoError(t, err)
	defer c.Close()
	start := time.Now()
	require.Equal(t, "then:"+tlsRecord("hi"), exchange(t, c, tlsRecord("hi")))
	require.Less(t, time.Since(start), 2*time.Second, "a reset must move at once, not after the commit timeout")
	require.Equal(t, hedgeBad, f.verdict("www.youtube.com:443"))
}

func TestHedgeMovesOnDialError(t *testing.T) {
	f := newHedgeFixture(t, &fakeOutbound{dialErr: errors.New("no strategy")}, &fakeOutbound{stream: answer("then:")}, nil)
	c, err := f.hedge.DialContext(f.ctx, "tcp", hedgeDest)
	require.NoError(t, err)
	defer c.Close()
	require.Equal(t, "then:hi", exchange(t, c, "hi"))
	require.Equal(t, hedgeBad, f.verdict("www.youtube.com:443"))
}

func TestHedgeProbesBypassFirst(t *testing.T) {
	f := newHedgeFixture(t, &fakeOutbound{stream: answer("first:")}, &fakeOutbound{stream: answer("then:")}, nil)
	probe := lAdapter.ContextWithProbe(f.ctx)
	c, err := f.hedge.DialContext(probe, "tcp", hedgeDest)
	require.NoError(t, err)
	defer c.Close()
	require.Equal(t, "then:probe", exchange(t, c, "probe"))
	pc, err := f.hedge.ListenPacket(probe, hedgeDest)
	require.NoError(t, err)
	pc.Close()
	require.Zero(t, f.first.dials.Load()+f.first.listens.Load(), "a probe must never touch First")
	require.Equal(t, hedgeUnknown, f.verdict("www.youtube.com:443"), "a probe must not teach the cache")
}

func TestHedgeProbesBypassNestedHedges(t *testing.T) {
	f := newHedgeFixture(t, &fakeOutbound{stream: answer("first:")}, &fakeOutbound{stream: answer("then:")}, nil)
	outer := &fakeOutbound{stream: answer("outer-first:")}
	f.mgr.Members["outer-first"] = outer
	f.mgr.Members["inner"] = f.hedge
	o, err := NewHedge(f.ctx, nil, log.NewNOPFactory().Logger(), "outer",
		option.HedgeOutboundOptions{First: "outer-first", Then: "inner"})
	require.NoError(t, err)
	c, err := o.DialContext(lAdapter.ContextWithProbe(f.ctx), "tcp", hedgeDest)
	require.NoError(t, err)
	defer c.Close()
	require.Equal(t, "then:probe", exchange(t, c, "probe"))
	require.Zero(t, outer.dials.Load())
	require.Zero(t, f.first.dials.Load())
}

func TestHedgeSkipsFirstWithoutTheNetwork(t *testing.T) {
	f := newHedgeFixture(t, &fakeOutbound{networks: []string{"tcp"}, packet: echoPacket("first:")},
		&fakeOutbound{packet: echoPacket("then:")}, nil)
	pc, err := f.hedge.ListenPacket(f.ctx, hedgeDest)
	require.NoError(t, err)
	defer pc.Close()
	require.Zero(t, f.first.listens.Load())
	require.EqualValues(t, 1, f.then.listens.Load())
}

func TestHedgeOverflowStaysOnFirst(t *testing.T) {
	f := newHedgeFixture(t, &fakeOutbound{stream: blackhole}, &fakeOutbound{stream: answer("then:")},
		func(o *option.HedgeOutboundOptions) { o.MaxHeldBytes = 4 })
	c, err := f.hedge.DialContext(f.ctx, "tcp", hedgeDest)
	require.NoError(t, err)
	defer c.Close()
	_, err = c.Write([]byte(tlsRecord("more than four bytes")))
	require.NoError(t, err)
	require.NoError(t, c.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, err = c.Read(make([]byte, 64))
	require.Error(t, err, "an unreplayable connection fails so the client retries")
	require.Zero(t, f.then.dials.Load(), "bytes that weren't kept can't be replayed to Then")
	require.Equal(t, hedgeBad, f.verdict("www.youtube.com:443"), "the retry must go to Then")
}

func TestHedgeFailureAfterCommitOnlyMarksBad(t *testing.T) {
	f := newHedgeFixture(t, &fakeOutbound{stream: answer("first:")}, &fakeOutbound{stream: answer("then:")}, nil)
	c, err := f.hedge.DialContext(f.ctx, "tcp", hedgeDest)
	require.NoError(t, err)
	defer c.Close()
	require.Equal(t, "first:hi", exchange(t, c, "hi"))
	s := c.(*hedgeStream)
	s.firstFailed(lAdapter.UserFailureStall, s.move)
	require.Equal(t, hedgeBad, f.verdict("www.youtube.com:443"))
	require.Zero(t, f.then.dials.Load(), "the client saw First's bytes, so the conn can't move")
}

func TestHedgeUDPMovesAndReplays(t *testing.T) {
	f := newHedgeFixture(t, &fakeOutbound{}, &fakeOutbound{packet: echoPacket("then:")}, nil)
	pc, err := f.hedge.ListenPacket(f.ctx, hedgeDest)
	require.NoError(t, err)
	defer pc.Close()
	dest := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 443}
	for _, p := range []string{quicPacket("initial-1"), quicPacket("initial-2")} {
		_, err = pc.WriteTo([]byte(p), dest)
		require.NoError(t, err)
	}
	require.NoError(t, pc.SetReadDeadline(time.Now().Add(5*time.Second)))
	buf := make([]byte, 64)
	for _, want := range []string{"then:" + quicPacket("initial-1"), "then:" + quicPacket("initial-2")} {
		n, _, err := pc.ReadFrom(buf)
		require.NoError(t, err)
		require.Equal(t, want, string(buf[:n]))
	}
	require.EqualValues(t, 1, f.then.listens.Load())
	require.Equal(t, hedgeBad, f.hedge.cache.verdict(hedgeKeyFor(context.Background(), "udp", hedgeDest)))
	require.Equal(t, hedgeUnknown, f.verdict("www.youtube.com:443"), "UDP and TCP results are kept apart")
}

func TestHedgeUDPCommitsToFirst(t *testing.T) {
	f := newHedgeFixture(t, &fakeOutbound{packet: echoPacket("first:")}, &fakeOutbound{packet: echoPacket("then:")}, nil)
	pc, err := f.hedge.ListenPacket(f.ctx, hedgeDest)
	require.NoError(t, err)
	defer pc.Close()
	_, err = pc.WriteTo([]byte("initial"), &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 443})
	require.NoError(t, err)
	require.NoError(t, pc.SetReadDeadline(time.Now().Add(5*time.Second)))
	buf := make([]byte, 64)
	n, _, err := pc.ReadFrom(buf)
	require.NoError(t, err)
	require.Equal(t, "first:initial", string(buf[:n]))
	time.Sleep(200 * time.Millisecond) // past the commit timeout
	require.Zero(t, f.then.listens.Load())
	require.Equal(t, hedgeGood, f.hedge.cache.verdict(hedgeKeyFor(context.Background(), "udp", hedgeDest)))
}

func TestHedgeInterfaceUpdatedForgets(t *testing.T) {
	f := newHedgeFixture(t, &fakeOutbound{dialErr: errors.New("blocked")}, &fakeOutbound{stream: answer("then:")}, nil)
	c, err := f.hedge.DialContext(f.ctx, "tcp", hedgeDest)
	require.NoError(t, err)
	c.Close()
	require.Equal(t, hedgeBad, f.verdict("www.youtube.com:443"))
	f.hedge.InterfaceUpdated(context.Background())
	require.Equal(t, hedgeUnknown, f.verdict("www.youtube.com:443"))
}

func TestHedgeCacheSharedAcrossHedges(t *testing.T) {
	f := newHedgeFixture(t, &fakeOutbound{dialErr: errors.New("blocked")}, &fakeOutbound{stream: answer("then:")}, nil)
	other, err := NewHedge(f.ctx, nil, log.NewNOPFactory().Logger(), "other", option.HedgeOutboundOptions{First: "first", Then: "then"})
	require.NoError(t, err)
	require.Same(t, f.hedge.cache, other.(*Hedge).cache)
}

func TestNewHedgeRejectsBadTags(t *testing.T) {
	ctx := service.ContextWithDefaultRegistry(context.Background())
	for _, opts := range []option.HedgeOutboundOptions{{First: "a"}, {Then: "b"}, {First: "a", Then: "a"}} {
		_, err := NewHedge(ctx, nil, log.NewNOPFactory().Logger(), "h", opts)
		require.Error(t, err, "%+v", opts)
	}
}

func TestHedgeKeyFor(t *testing.T) {
	ip := netip.MustParseAddr("142.250.1.7")
	sniffed := adapter.WithContext(context.Background(), &adapter.InboundContext{
		Domain: "rr4---sn-q4f.googlevideo.com", Destination: M.Socksaddr{Addr: ip, Port: 443}})
	other := adapter.WithContext(context.Background(), &adapter.InboundContext{
		Domain: "unrelated.example", Destination: M.ParseSocksaddr("192.0.2.9:443")})
	for _, tc := range []struct {
		name string
		ctx  context.Context
		dest M.Socksaddr
		site string
	}{
		{"hostname", context.Background(), M.ParseSocksaddr("RR1---sn-x.GoogleVideo.com.:443"), "googlevideo.com"},
		{"multi-part suffix", context.Background(), M.ParseSocksaddr("news.bbc.co.uk:443"), "bbc.co.uk"},
		{"sniffed name for this address", sniffed, M.Socksaddr{Addr: ip, Port: 443}, "googlevideo.com"},
		{"another connection's name is ignored", other, M.Socksaddr{Addr: ip, Port: 443}, "ip/142.250.1.0/24"},
		{"IPv6 without a name", context.Background(), M.ParseSocksaddr("[2001:db8:1:2::5]:443"), "ip/2001:db8:1::/48"},
		{"no host", context.Background(), M.Socksaddr{Port: 443}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.site, hedgeKeyFor(tc.ctx, "tcp", tc.dest).site)
		})
	}
}

func TestHedgeCacheAddressBlockPrior(t *testing.T) {
	c := newHedgeCache()
	now := time.Unix(1_000_000, 0)
	c.now = func() time.Time { return now }
	block := func(site string) hedgeKey {
		return hedgeKey{site: site, network: "udp", prefix: netip.MustParsePrefix("142.250.1.0/24")}
	}

	c.mark(block("googlevideo.com"), hedgeBad, time.Minute)
	require.Equal(t, hedgeUnknown, c.verdict(block("ytimg.com")), "one bad site is not enough to judge a block")
	c.mark(block("youtube.com"), hedgeBad, time.Minute)
	require.Equal(t, hedgeBad, c.verdict(block("ggpht.com")), "two bad sites mark the block")
	require.Equal(t, hedgeUnknown, c.verdict(hedgeKey{site: "ggpht.com", network: "tcp",
		prefix: netip.MustParsePrefix("142.250.1.0/24")}), "the prior is per network")

	c.mark(block("ggpht.com"), hedgeGood, time.Hour)
	require.Equal(t, hedgeGood, c.verdict(block("ggpht.com")), "a site's own result beats the block's")

	now = now.Add(2 * time.Minute)
	require.Equal(t, hedgeUnknown, c.verdict(block("youtube.com")), "failures expire")
	require.Equal(t, hedgeUnknown, c.verdict(block("other.com")), "expired failures stop marking the block")
	require.Equal(t, hedgeUnknown, c.verdict(hedgeKey{network: "udp"}), "no site, no verdict")
}

// TestHedgeReplyRacingMoveIsDiscarded covers a reply from First that lands
// after a move began: the client must not see it, since the replay to Then
// will draw its own, and First must not be marked good for it.
func TestHedgeReplyRacingMoveIsDiscarded(t *testing.T) {
	f := newHedgeFixture(t, &fakeOutbound{stream: blackhole}, &fakeOutbound{stream: answer("then:")}, nil)
	c, err := f.hedge.DialContext(f.ctx, "tcp", hedgeDest)
	require.NoError(t, err)
	defer c.Close()
	s := c.(*hedgeStream)
	s.mu.Lock()
	s.moving = true
	s.mu.Unlock()
	require.False(t, s.commit(s.releaseLocked), "a reply racing a move must be discarded")
	require.Equal(t, hedgeUnknown, f.verdict("www.youtube.com:443"))
}

func TestHedgeKeepsPlaintextOnFirst(t *testing.T) {
	f := newHedgeFixture(t, &fakeOutbound{stream: blackhole}, &fakeOutbound{stream: answer("then:")}, nil)
	c, err := f.hedge.DialContext(f.ctx, "tcp", hedgeDest)
	require.NoError(t, err)
	defer c.Close()
	_, err = c.Write([]byte("POST /pay HTTP/1.1\r\n\r\n"))
	require.NoError(t, err)
	require.NoError(t, c.SetReadDeadline(time.Now().Add(400*time.Millisecond)))
	_, err = c.Read(make([]byte, 64))
	require.ErrorIs(t, err, os.ErrDeadlineExceeded, "a slow plaintext reply is left to the client's own timeout")
	require.Zero(t, f.then.dials.Load(), "plaintext must never be replayed to Then")
	require.Equal(t, hedgeUnknown, f.verdict("www.youtube.com:443"), "a slow reply is not a block")
}

func TestHedgePlaintextResetMarksBadWithoutMoving(t *testing.T) {
	f := newHedgeFixture(t, &fakeOutbound{stream: reset}, &fakeOutbound{stream: answer("then:")}, nil)
	c, err := f.hedge.DialContext(f.ctx, "tcp", hedgeDest)
	require.NoError(t, err)
	defer c.Close()
	// net.Pipe refuses deadlines once its peer closed, so none is set; the
	// peer's close ends the Read.
	_, err = c.Write([]byte("GET / HTTP/1.1\r\n\r\n"))
	require.NoError(t, err)
	_, err = c.Read(make([]byte, 64))
	require.Error(t, err)
	require.Zero(t, f.then.dials.Load())
	require.Eventually(t, func() bool { return f.verdict("www.youtube.com:443") == hedgeBad },
		time.Second, 10*time.Millisecond, "the client's retry must go to Then")
}

func TestHedgeMovesWhenWriteToFirstFails(t *testing.T) {
	f := newHedgeFixture(t, &fakeOutbound{stream: dropBeforeRead}, &fakeOutbound{stream: answer("then:")},
		func(o *option.HedgeOutboundOptions) { o.CommitTimeout = badoption.Duration(time.Minute) })
	c, err := f.hedge.DialContext(f.ctx, "tcp", hedgeDest)
	require.NoError(t, err)
	defer c.Close()
	time.Sleep(20 * time.Millisecond) // let First's peer close
	n, err := c.Write([]byte(tlsRecord("hello")))
	require.NoError(t, err, "a failed write moves the connection; the replay delivers it")
	require.Equal(t, len(tlsRecord("hello")), n)
	require.NoError(t, c.SetReadDeadline(time.Now().Add(5*time.Second)))
	buf := make([]byte, 64)
	n, err = c.Read(buf)
	require.NoError(t, err)
	require.Equal(t, "then:"+tlsRecord("hello"), string(buf[:n]))
	require.EqualValues(t, 1, f.then.dials.Load())
}

func TestHedgeReturnsThenDialError(t *testing.T) {
	errThen := errors.New("then unreachable")
	f := newHedgeFixture(t, &fakeOutbound{stream: blackhole}, &fakeOutbound{dialErr: errThen}, nil)
	c, err := f.hedge.DialContext(f.ctx, "tcp", hedgeDest)
	require.NoError(t, err)
	defer c.Close()
	_, err = c.Write([]byte(tlsRecord("hello")))
	require.NoError(t, err)
	require.NoError(t, c.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, err = c.Read(make([]byte, 64))
	require.ErrorIs(t, err, errThen)
	_, err = c.Write([]byte("more"))
	require.ErrorIs(t, err, errThen)
}

// startMoveToHangingThen starts a move whose dial to Then hangs, and returns
// the hedged conn and the dial's context.
func startMoveToHangingThen(t *testing.T) (*hedgeFixture, net.Conn, context.Context) {
	t.Helper()
	then := &fakeOutbound{hang: true, dialCtxs: make(chan context.Context, 1)}
	f := newHedgeFixture(t, &fakeOutbound{stream: blackhole}, then, nil)
	c, err := f.hedge.DialContext(f.ctx, "tcp", hedgeDest)
	require.NoError(t, err)
	_, err = c.Write([]byte(tlsRecord("hello")))
	require.NoError(t, err)
	select {
	case ctx := <-then.dialCtxs:
		return f, c, ctx
	case <-time.After(5 * time.Second):
		t.Fatal("the move never dialed Then")
	}
	return nil, nil, nil
}

func TestHedgeCloseDuringMoveCancelsThenDial(t *testing.T) {
	_, c, dialCtx := startMoveToHangingThen(t)
	done := make(chan error, 1)
	go func() { done <- c.Close() }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Close blocked on a move in progress")
	}
	select {
	case <-dialCtx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not cancel the dial to Then")
	}
	_, err := c.Write([]byte("x"))
	require.ErrorIs(t, err, net.ErrClosed)
}

func TestHedgeReadDeadlineBoundsWaitForMove(t *testing.T) {
	_, c, _ := startMoveToHangingThen(t)
	defer c.Close()
	require.NoError(t, c.SetReadDeadline(time.Now().Add(100*time.Millisecond)))
	start := time.Now()
	_, err := c.Read(make([]byte, 64))
	require.ErrorIs(t, err, os.ErrDeadlineExceeded)
	require.Less(t, time.Since(start), 2*time.Second, "a Read must not outlive its deadline waiting for Then")
	require.NoError(t, c.SetWriteDeadline(time.Now().Add(100*time.Millisecond)))
	_, err = c.Write([]byte("x"))
	require.ErrorIs(t, err, os.ErrDeadlineExceeded)
}

func TestHedgeReappliesReadDeadlineToThen(t *testing.T) {
	f := newHedgeFixture(t, &fakeOutbound{stream: blackhole}, &fakeOutbound{stream: blackhole}, nil)
	c, err := f.hedge.DialContext(f.ctx, "tcp", hedgeDest)
	require.NoError(t, err)
	defer c.Close()
	require.NoError(t, c.SetReadDeadline(time.Now().Add(600*time.Millisecond)))
	_, err = c.Write([]byte(tlsRecord("hello")))
	require.NoError(t, err)
	start := time.Now()
	_, err = c.Read(make([]byte, 64))
	require.True(t, dataplane.IsTimeout(err), "got %v", err)
	require.Less(t, time.Since(start), 3*time.Second, "Then's leg must carry the caller's read deadline")
	require.EqualValues(t, 1, f.then.dials.Load())
}

func TestHedgeReleasesCopyAtCommit(t *testing.T) {
	f := newHedgeFixture(t, &fakeOutbound{stream: answer("first:")}, &fakeOutbound{stream: answer("then:")}, nil)
	c, err := f.hedge.DialContext(f.ctx, "tcp", hedgeDest)
	require.NoError(t, err)
	defer c.Close()
	require.Equal(t, "first:"+tlsRecord("hi"), exchange(t, c, tlsRecord("hi")))
	s := c.(*hedgeStream)
	s.mu.Lock()
	defer s.mu.Unlock()
	require.Nil(t, s.held, "a committed connection must not keep its copy")
}

func TestHedgeUDPReplayGivesThenHeadroom(t *testing.T) {
	f := newHedgeFixture(t, &fakeOutbound{}, &fakeOutbound{packet: echoPacket("then:"), headroom: 10}, nil)
	pc, err := f.hedge.ListenPacket(f.ctx, hedgeDest)
	require.NoError(t, err)
	defer pc.Close()
	dest := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 443}
	_, err = pc.WriteTo([]byte(quicPacket("initial")), dest)
	require.NoError(t, err)
	require.NoError(t, pc.SetReadDeadline(time.Now().Add(5*time.Second)))
	buf := make([]byte, 64)
	n, _, err := pc.ReadFrom(buf)
	require.NoError(t, err)
	require.Equal(t, "then:"+quicPacket("initial"), string(buf[:n]))
	_, err = pc.WriteTo([]byte("after"), dest)
	require.NoError(t, err, "writes after the move need headroom too")
}

func TestHedgeSlowFirstDialFallsBackWithoutMarkingBad(t *testing.T) {
	f := newHedgeFixture(t, &fakeOutbound{hang: true}, &fakeOutbound{stream: answer("then:")}, nil)
	start := time.Now()
	c, err := f.hedge.DialContext(f.ctx, "tcp", hedgeDest)
	require.NoError(t, err)
	defer c.Close()
	require.Less(t, time.Since(start), 2*time.Second, "First's dial is bounded by the commit timeout")
	require.Equal(t, "then:hi", exchange(t, c, "hi"))
	require.Equal(t, hedgeUnknown, f.verdict("www.youtube.com:443"), "a slow dial is not a block")
}

func TestHedgeCacheBoundsAddressBlockIndex(t *testing.T) {
	c := newHedgeCache()
	for i := range hedgeMaxEntries + 500 {
		addr := netip.AddrFrom4([4]byte{10, byte(i >> 8), byte(i), 1})
		prefix, _ := addr.Prefix(24)
		c.mark(hedgeKey{site: "flaky.example", network: "tcp", prefix: prefix}, hedgeBad, time.Hour)
	}
	records := 0
	for _, sites := range c.badSites {
		records += len(sites)
	}
	require.LessOrEqual(t, records, hedgeMaxEntries, "one site failing across many blocks must stay bounded")
}

func TestHedgeSwitch(t *testing.T) {
	f := newHedgeFixture(t, &fakeOutbound{stream: answer("first:")}, &fakeOutbound{stream: answer("then:")},
		func(o *option.HedgeOutboundOptions) { o.Disabled = true })
	var sw lAdapter.Switchable = f.hedge
	require.False(t, sw.Enabled(), "disabled starts the hedge off")
	dial := func() string {
		c, err := f.hedge.DialContext(f.ctx, "tcp", hedgeDest)
		require.NoError(t, err)
		defer c.Close()
		return exchange(t, c, tlsRecord("hi"))
	}

	require.Equal(t, "then:"+tlsRecord("hi"), dial())
	require.Zero(t, f.first.dials.Load(), "a hedge switched off must not try First")
	require.Equal(t, hedgeUnknown, f.verdict("www.youtube.com:443"), "nor touch the cache")

	sw.SetEnabled(true)
	require.Equal(t, "first:"+tlsRecord("hi"), dial())
	require.EqualValues(t, 1, f.first.dials.Load())

	sw.SetEnabled(false)
	require.Equal(t, "then:"+tlsRecord("hi"), dial())
	pc, err := f.hedge.ListenPacket(f.ctx, hedgeDest)
	require.NoError(t, err)
	pc.Close()
	require.EqualValues(t, 1, f.first.dials.Load())
	require.Zero(t, f.first.listens.Load(), "switching off covers UDP too")
}

// doneCtx is a context whose Done channel the context package can't see
// into, so a child that is never cancelled costs a goroutine for as long as
// the parent lives.
type doneCtx struct {
	context.Context
	done chan struct{}
}

func (c *doneCtx) Done() <-chan struct{} { return c.done }

func (c *doneCtx) Err() error {
	select {
	case <-c.done:
		return context.Canceled
	default:
		return nil
	}
}

func TestHedgeFirstDialLeavesNothingOnTheParent(t *testing.T) {
	f := newHedgeFixture(t, &fakeOutbound{stream: answer("first:")}, &fakeOutbound{stream: answer("then:")}, nil)
	parent := &doneCtx{Context: f.ctx, done: make(chan struct{})}
	defer close(parent.done)
	before := runtime.NumGoroutine()
	for range 50 {
		c, err := f.hedge.DialContext(parent, "tcp", hedgeDest)
		require.NoError(t, err)
		require.Equal(t, "first:"+tlsRecord("hi"), exchange(t, c, tlsRecord("hi")))
		c.Close()
	}
	require.Eventually(t, func() bool { return runtime.NumGoroutine() <= before+5 },
		2*time.Second, 20*time.Millisecond, "each successful dial left something waiting on the parent context")
}

func TestHedgeClearedWriteDeadlineDuringReplay(t *testing.T) {
	release := make(chan struct{})
	slowThen := func(c net.Conn) {
		<-release // hold the replay until the test has cleared the deadline
		answer("then:")(c)
	}
	f := newHedgeFixture(t, &fakeOutbound{stream: blackhole}, &fakeOutbound{stream: slowThen}, nil)
	c, err := f.hedge.DialContext(f.ctx, "tcp", hedgeDest)
	require.NoError(t, err)
	defer c.Close()
	require.NoError(t, c.SetWriteDeadline(time.Now().Add(400*time.Millisecond)))
	_, err = c.Write([]byte(tlsRecord("hello")))
	require.NoError(t, err)
	s := c.(*hedgeStream)
	require.Eventually(t, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.pending != nil
	}, 2*time.Second, 5*time.Millisecond, "the replay never started")
	require.NoError(t, c.SetWriteDeadline(time.Time{}))
	close(release)
	require.NoError(t, c.SetReadDeadline(time.Now().Add(5*time.Second)))
	buf := make([]byte, 64)
	n, err := c.Read(buf)
	require.NoError(t, err)
	require.Equal(t, "then:"+tlsRecord("hello"), string(buf[:n]))
	time.Sleep(500 * time.Millisecond) // past the deadline that was cleared
	_, err = c.Write([]byte("later"))
	require.NoError(t, err, "a deadline cleared during the replay must not survive on Then's leg")
}

// earlyConn waits for a first write before it can be read from, like the
// client-info frame conn or a deferred-handshake proxy.
type earlyConn struct {
	net.Conn
	wrote atomic.Bool
}

func (c *earlyConn) NeedHandshakeForWrite() bool { return !c.wrote.Load() }

// Read waits for the first write, as a deferred-handshake conn does, up to a
// bound that fails a test rather than hanging it.
func (c *earlyConn) Read(p []byte) (int, error) {
	for deadline := time.Now().Add(3 * time.Second); !c.wrote.Load(); {
		if time.Now().After(deadline) {
			return 0, os.ErrDeadlineExceeded
		}
		time.Sleep(5 * time.Millisecond)
	}
	return c.Conn.Read(p)
}
func (c *earlyConn) Write(p []byte) (int, error) {
	c.wrote.Store(true)
	if len(p) == 0 {
		return 0, nil
	}
	return c.Conn.Write(p)
}

func TestHedgeForwardsDeferredHandshake(t *testing.T) {
	var early *earlyConn
	first := &fakeOutbound{stream: blackhole, wrap: func(c net.Conn) net.Conn { early = &earlyConn{Conn: c}; return early }}
	f := newHedgeFixture(t, first, &fakeOutbound{stream: answer("then:")}, nil)
	c, err := f.hedge.DialContext(f.ctx, "tcp", hedgeDest)
	require.NoError(t, err)
	defer c.Close()
	require.True(t, N.NeedHandshakeForWrite(c), "the router must see First's pending handshake")
	_, err = c.Write(nil) // the router's kick for a server-first protocol
	require.NoError(t, err)
	require.False(t, N.NeedHandshakeForWrite(c))
	require.True(t, early.wrote.Load(), "the kick must reach First")
	// The kick must not decide replayability: a handshake written next still moves.
	require.Equal(t, "then:"+tlsRecord("hi"), exchange(t, c, tlsRecord("hi")))
}

// halfCloser records CloseWrite.
type halfCloser struct {
	net.Conn
	closedWrite atomic.Bool
}

func (c *halfCloser) CloseWrite() error { c.closedWrite.Store(true); return nil }

func TestHedgeHalfCloseOnFirst(t *testing.T) {
	var hc *halfCloser
	first := &fakeOutbound{stream: answer("first:"), wrap: func(c net.Conn) net.Conn { hc = &halfCloser{Conn: c}; return hc }}
	f := newHedgeFixture(t, first, &fakeOutbound{stream: answer("then:")}, nil)
	c, err := f.hedge.DialContext(f.ctx, "tcp", hedgeDest)
	require.NoError(t, err)
	defer c.Close()
	require.Equal(t, "first:"+tlsRecord("hi"), exchange(t, c, tlsRecord("hi")))
	wc, ok := c.(N.WriteCloser)
	require.True(t, ok)
	require.NoError(t, wc.CloseWrite())
	require.True(t, hc.closedWrite.Load())
}

func TestHedgeHalfCloseCarriesAcrossMove(t *testing.T) {
	var thenConn *halfCloser
	then := &fakeOutbound{stream: answer("then:"), wrap: func(c net.Conn) net.Conn { thenConn = &halfCloser{Conn: c}; return thenConn }}
	first := &fakeOutbound{stream: blackhole, wrap: func(c net.Conn) net.Conn { return &halfCloser{Conn: c} }}
	f := newHedgeFixture(t, first, then, nil)
	c, err := f.hedge.DialContext(f.ctx, "tcp", hedgeDest)
	require.NoError(t, err)
	defer c.Close()
	_, err = c.Write([]byte(tlsRecord("request")))
	require.NoError(t, err)
	require.NoError(t, c.(N.WriteCloser).CloseWrite(), "half-close while still on First")
	require.NoError(t, c.SetReadDeadline(time.Now().Add(5*time.Second)))
	buf := make([]byte, 64)
	n, err := c.Read(buf)
	require.NoError(t, err)
	require.Equal(t, "then:"+tlsRecord("request"), string(buf[:n]))
	require.True(t, thenConn.closedWrite.Load(), "the half-close must be repeated on Then after the replay")
}

func TestHedgeCloseWriteUnsupported(t *testing.T) {
	f := newHedgeFixture(t, &fakeOutbound{stream: answer("first:")}, &fakeOutbound{stream: answer("then:")}, nil)
	c, err := f.hedge.DialContext(f.ctx, "tcp", hedgeDest)
	require.NoError(t, err)
	defer c.Close()
	require.ErrorIs(t, c.(N.WriteCloser).CloseWrite(), errors.ErrUnsupported,
		"a leg that can't half-close must say so, so the relay closes instead")
}

// noDeadlineConn ignores deadlines, as samizdat-reverse's pipe does.
type noDeadlineConn struct{ net.Conn }

func (noDeadlineConn) SetDeadline(time.Time) error      { return os.ErrInvalid }
func (noDeadlineConn) SetReadDeadline(time.Time) error  { return os.ErrInvalid }
func (noDeadlineConn) SetWriteDeadline(time.Time) error { return os.ErrInvalid }

func TestHedgeReplayBoundedWithoutDeadlines(t *testing.T) {
	old := hedgeFailoverDialTimeout
	hedgeFailoverDialTimeout = 300 * time.Millisecond
	t.Cleanup(func() { hedgeFailoverDialTimeout = old })
	stuck := func(c net.Conn) { time.Sleep(10 * time.Second); c.Close() } // never reads the replay
	then := &fakeOutbound{stream: stuck, wrap: func(c net.Conn) net.Conn { return noDeadlineConn{c} }}
	f := newHedgeFixture(t, &fakeOutbound{stream: blackhole}, then, nil)
	c, err := f.hedge.DialContext(f.ctx, "tcp", hedgeDest)
	require.NoError(t, err)
	defer c.Close()
	_, err = c.Write([]byte(tlsRecord("hello")))
	require.NoError(t, err)
	start := time.Now()
	_, err = c.Read(make([]byte, 64))
	require.Error(t, err)
	require.Less(t, time.Since(start), 3*time.Second, "a replay to a conn without deadlines must still end")
}

func TestHedgeWriteErrorMoveHonorsDeadline(t *testing.T) {
	dropNow := make(chan struct{})
	first := &fakeOutbound{stream: func(c net.Conn) { <-dropNow; c.Close() }}
	f := newHedgeFixture(t, first, &fakeOutbound{hang: true},
		func(o *option.HedgeOutboundOptions) { o.CommitTimeout = badoption.Duration(time.Minute) })
	c, err := f.hedge.DialContext(f.ctx, "tcp", hedgeDest)
	require.NoError(t, err)
	defer c.Close()
	// Set before First's peer closes: net.Pipe refuses deadlines after that.
	require.NoError(t, c.SetWriteDeadline(time.Now().Add(150*time.Millisecond)))
	close(dropNow)
	time.Sleep(20 * time.Millisecond)
	start := time.Now()
	_, err = c.Write([]byte(tlsRecord("hello")))
	require.ErrorIs(t, err, os.ErrDeadlineExceeded)
	require.Less(t, time.Since(start), 2*time.Second, "the write that triggers a move is bound by its deadline")
}

func TestHedgeWaitersSeeDeadlineChanges(t *testing.T) {
	_, c, _ := startMoveToHangingThen(t)
	defer c.Close()
	require.NoError(t, c.SetReadDeadline(time.Now().Add(150*time.Millisecond)))
	done := make(chan error, 1)
	go func() {
		_, err := c.Read(make([]byte, 64))
		done <- err
	}()
	time.Sleep(50 * time.Millisecond)
	require.NoError(t, c.SetReadDeadline(time.Time{}), "clearing the deadline must reach a waiting Read")
	select {
	case err := <-done:
		t.Fatalf("Read returned %v at the old deadline", err)
	case <-time.After(400 * time.Millisecond):
	}
	require.NoError(t, c.SetReadDeadline(time.Now().Add(50*time.Millisecond)))
	select {
	case err := <-done:
		require.ErrorIs(t, err, os.ErrDeadlineExceeded, "shortening it must too")
	case <-time.After(2 * time.Second):
		t.Fatal("Read missed the new deadline")
	}
}

// A write deadline set during the replay doesn't cut it short, since it
// carries writes already taken, but a stalled replay still can't hang the
// connection: the failover timeout ends it, as a move failure, not a
// timeout.
func TestHedgeStalledReplayEndsAtTheFailoverTimeout(t *testing.T) {
	old := hedgeFailoverDialTimeout
	hedgeFailoverDialTimeout = 300 * time.Millisecond
	t.Cleanup(func() { hedgeFailoverDialTimeout = old })
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	slowThen := func(c net.Conn) {
		<-release
		c.Close()
	}
	f := newHedgeFixture(t, &fakeOutbound{stream: blackhole}, &fakeOutbound{stream: slowThen}, nil)
	c, err := f.hedge.DialContext(f.ctx, "tcp", hedgeDest)
	require.NoError(t, err)
	defer c.Close()
	_, err = c.Write([]byte(tlsRecord("hello")))
	require.NoError(t, err)
	s := c.(*hedgeStream)
	require.Eventually(t, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.pending != nil
	}, 2*time.Second, 5*time.Millisecond, "the replay never started")
	require.NoError(t, c.SetWriteDeadline(time.Now().Add(10*time.Millisecond)))
	require.NoError(t, c.SetReadDeadline(time.Now().Add(5*time.Second)))
	start := time.Now()
	_, err = c.Read(make([]byte, 64))
	require.Error(t, err, "the stalled replay fails the move")
	require.Less(t, time.Since(start), 2*time.Second, "at the failover timeout, not the read deadline")
	var me *hedgeMoveError
	require.ErrorAs(t, err, &me)
	require.NotErrorIs(t, err, os.ErrDeadlineExceeded, "a failed move doesn't read as a timeout")
}

// quicInitial builds a long-header packet with the given connection IDs.
func quicInitial(dcid, scid []byte, payload string) []byte {
	b := []byte{0xc0, 0, 0, 0, 1, byte(len(dcid))}
	b = append(b, dcid...)
	b = append(b, byte(len(scid)))
	b = append(b, scid...)
	return append(b, payload...)
}

// versionNegotiation builds a Version Negotiation packet addressed to dcid.
func versionNegotiation(dcid []byte) []byte {
	b := []byte{0x80, 0, 0, 0, 0, byte(len(dcid))}
	b = append(b, dcid...)
	return append(b, 0, 0, 0, 1)
}

func TestHedgeDecoyVersionNegotiationDoesNotCommit(t *testing.T) {
	decoyCID := []byte{9, 9, 9, 9, 9, 9, 9, 9}
	first := &fakeOutbound{packet: func([]byte) []byte { return versionNegotiation(decoyCID) }}
	f := newHedgeFixture(t, first, &fakeOutbound{packet: echoPacket("then:")}, nil)
	pc, err := f.hedge.ListenPacket(f.ctx, hedgeDest)
	require.NoError(t, err)
	defer pc.Close()
	initial := quicInitial([]byte{1, 2, 3, 4, 5, 6, 7, 8}, []byte{7, 7, 7, 7}, "hello")
	_, err = pc.WriteTo(initial, &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 443})
	require.NoError(t, err)
	require.NoError(t, pc.SetReadDeadline(time.Now().Add(5*time.Second)))
	buf := make([]byte, 256)
	n, _, err := pc.ReadFrom(buf)
	require.NoError(t, err)
	require.Equal(t, "then:"+string(initial), string(buf[:n]),
		"a Version Negotiation answering only a decoy must not keep the flow on First")
	require.EqualValues(t, 1, f.then.listens.Load())
}

func TestHedgeOwnVersionNegotiationIsDelivered(t *testing.T) {
	scid := []byte{7, 7, 7, 7}
	first := &fakeOutbound{packet: func([]byte) []byte { return versionNegotiation(scid) }}
	f := newHedgeFixture(t, first, &fakeOutbound{packet: echoPacket("then:")}, nil)
	pc, err := f.hedge.ListenPacket(f.ctx, hedgeDest)
	require.NoError(t, err)
	defer pc.Close()
	_, err = pc.WriteTo(quicInitial([]byte{1, 2, 3, 4}, scid, "hello"), &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 443})
	require.NoError(t, err)
	require.NoError(t, pc.SetReadDeadline(time.Now().Add(5*time.Second)))
	buf := make([]byte, 256)
	n, _, err := pc.ReadFrom(buf)
	require.NoError(t, err)
	require.Equal(t, string(versionNegotiation(scid)), string(buf[:n]), "the client's own Version Negotiation reaches it")
	require.Zero(t, f.then.listens.Load())
}

func TestHedgeCacheDropsResultsFromBeforeANetworkChange(t *testing.T) {
	c := newHedgeCache()
	key := hedgeKey{site: "youtube.com", network: "tcp", gen: c.generation()}
	c.clear()
	c.mark(key, hedgeBad, time.Hour)
	key.gen = c.generation()
	require.Equal(t, hedgeUnknown, c.verdict(key), "a result learned on the old network must be dropped")
	c.mark(key, hedgeBad, time.Hour)
	require.Equal(t, hedgeBad, c.verdict(key))
}

func TestHedgeConnFromBeforeANetworkChangeDoesNotMark(t *testing.T) {
	f := newHedgeFixture(t, &fakeOutbound{stream: blackhole}, &fakeOutbound{stream: answer("then:")}, nil)
	c, err := f.hedge.DialContext(f.ctx, "tcp", hedgeDest)
	require.NoError(t, err)
	defer c.Close()
	f.hedge.InterfaceUpdated(context.Background())
	require.Equal(t, "then:"+tlsRecord("hi"), exchange(t, c, tlsRecord("hi")))
	require.Equal(t, hedgeUnknown, f.verdict("www.youtube.com:443"),
		"First failing for a connection made on the old network says nothing about the new one")
}

func TestHedgeCacheDropsEmptyAddressBlocks(t *testing.T) {
	c := newHedgeCache()
	now := time.Now()
	c.now = func() time.Time { return now }
	for i := range 100 {
		prefix, _ := netip.AddrFrom4([4]byte{10, 0, byte(i), 1}).Prefix(24)
		k := hedgeKey{site: "flaky.example", network: "tcp", prefix: prefix}
		c.mark(k, hedgeBad, time.Minute)
		now = now.Add(2 * time.Minute) // a failure recovers when it expires
		c.mark(k, hedgeGood, time.Hour)
	}
	require.Empty(t, c.badSites, "a block whose last bad site recovered must be removed")
}

// udpOutbound returns real UDP sockets, which accept only *net.UDPAddr.
type udpOutbound struct {
	adapter.Outbound
	tag string
}

func (u *udpOutbound) Tag() string       { return u.tag }
func (u *udpOutbound) Type() string      { return "udp" }
func (u *udpOutbound) Network() []string { return []string{"udp"} }
func (u *udpOutbound) ListenPacket(context.Context, M.Socksaddr) (net.PacketConn, error) {
	return net.ListenUDP("udp4", nil)
}

func TestHedgeDialUDPBypassingFirstToPlainSocket(t *testing.T) {
	echo, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer echo.Close()
	go func() {
		buf := make([]byte, 2048)
		for {
			n, from, err := echo.ReadFrom(buf)
			if err != nil {
				return
			}
			_, _ = echo.WriteTo(buf[:n], from)
		}
	}()
	f := newHedgeFixture(t, &fakeOutbound{}, &fakeOutbound{}, func(o *option.HedgeOutboundOptions) { o.Disabled = true })
	f.mgr.Members["then"] = &udpOutbound{tag: "then"}
	c, err := f.hedge.DialContext(f.ctx, "udp", M.SocksaddrFromNet(echo.LocalAddr()))
	require.NoError(t, err)
	defer c.Close()
	_, err = c.Write([]byte("ping"))
	require.NoError(t, err, "a plain UDP socket must get a *net.UDPAddr")
	require.NoError(t, c.SetReadDeadline(time.Now().Add(3*time.Second)))
	buf := make([]byte, 64)
	n, err := c.Read(buf)
	require.NoError(t, err)
	require.Equal(t, "ping", string(buf[:n]))
}

func TestHedgeMoveKeepsThenAliveOnItsDialContext(t *testing.T) {
	old := hedgeFailoverDialTimeout
	hedgeFailoverDialTimeout = 200 * time.Millisecond
	t.Cleanup(func() { hedgeFailoverDialTimeout = old })
	then := &fakeOutbound{stream: answer("then:"), ctxBound: true}
	f := newHedgeFixture(t, &fakeOutbound{stream: blackhole}, then, nil)
	c, err := f.hedge.DialContext(f.ctx, "tcp", hedgeDest)
	require.NoError(t, err)
	defer c.Close()
	require.Equal(t, "then:"+tlsRecord("hi"), exchange(t, c, tlsRecord("hi")))
	require.Equal(t, "then:again", exchange(t, c, "again"),
		"a successful move must not cancel the context Then's connection lives on")
	time.Sleep(3 * hedgeFailoverDialTimeout)
	require.Equal(t, "then:later", exchange(t, c, "later"),
		"nor may that context expire with the failover timeout")
}

func TestHedgeRecognisesASplitTLSHeader(t *testing.T) {
	f := newHedgeFixture(t, &fakeOutbound{stream: blackhole}, &fakeOutbound{stream: answer("then:")}, nil)
	c, err := f.hedge.DialContext(f.ctx, "tcp", hedgeDest)
	require.NoError(t, err)
	defer c.Close()
	record := tlsRecord("client-hello")
	_, err = c.Write([]byte(record[:1]))
	require.NoError(t, err)
	_, err = c.Write([]byte(record[1:]))
	require.NoError(t, err)
	require.NoError(t, c.SetReadDeadline(time.Now().Add(5*time.Second)))
	buf := make([]byte, 64)
	n, err := c.Read(buf)
	require.NoError(t, err)
	require.Equal(t, "then:"+record, string(buf[:n]),
		"a TLS header split over writes must still move, replaying both writes in one")
}

func TestHedgeNeverReplaysAnUndecidedPrefix(t *testing.T) {
	f := newHedgeFixture(t, &fakeOutbound{stream: blackhole}, &fakeOutbound{stream: answer("then:")}, nil)
	c, err := f.hedge.DialContext(f.ctx, "tcp", hedgeDest)
	require.NoError(t, err)
	defer c.Close()
	_, err = c.Write([]byte{0x16}) // too short to tell a handshake from anything else
	require.NoError(t, err)
	require.NoError(t, c.SetReadDeadline(time.Now().Add(400*time.Millisecond)))
	_, err = c.Read(make([]byte, 64))
	require.ErrorIs(t, err, os.ErrDeadlineExceeded)
	require.Zero(t, f.then.dials.Load(), "a prefix too short to classify must not be replayed")
}

func TestHedgeMoveWithNothingHeldKicksThensHandshake(t *testing.T) {
	banner := func(c net.Conn) { _, _ = c.Write([]byte("220 banner")); blackhole(c) }
	then := &fakeOutbound{stream: banner, wrap: func(c net.Conn) net.Conn { return &earlyConn{Conn: c} }}
	f := newHedgeFixture(t, &fakeOutbound{stream: dropBeforeRead}, then, nil)
	c, err := f.hedge.DialContext(f.ctx, "tcp", hedgeDest)
	require.NoError(t, err)
	defer c.Close()
	// A server-first protocol reads before writing anything; First drops.
	buf := make([]byte, 64)
	n, err := c.Read(buf)
	require.NoError(t, err, "Then's deferred handshake must be kicked when there is nothing to replay")
	require.Equal(t, "220 banner", string(buf[:n]))
}

func TestHedgeCommitTimeoutBoundsABlockedWrite(t *testing.T) {
	stuck := func(c net.Conn) { time.Sleep(10 * time.Second); c.Close() } // never reads
	f := newHedgeFixture(t, &fakeOutbound{stream: stuck}, &fakeOutbound{stream: answer("then:")}, nil)
	c, err := f.hedge.DialContext(f.ctx, "tcp", hedgeDest)
	require.NoError(t, err)
	defer c.Close()
	start := time.Now()
	n, err := c.Write([]byte(tlsRecord("hello")))
	require.NoError(t, err, "a write blocked on First must be moved by the commit timeout")
	require.Equal(t, len(tlsRecord("hello")), n)
	require.Less(t, time.Since(start), 2*time.Second)
	require.NoError(t, c.SetReadDeadline(time.Now().Add(5*time.Second)))
	buf := make([]byte, 64)
	n, err = c.Read(buf)
	require.NoError(t, err)
	require.Equal(t, "then:"+tlsRecord("hello"), string(buf[:n]))
}

func TestHedgeFailedHalfCloseOnThenFailsTheMove(t *testing.T) {
	first := &fakeOutbound{stream: blackhole, wrap: func(c net.Conn) net.Conn { return &halfCloser{Conn: c} }}
	f := newHedgeFixture(t, first, &fakeOutbound{stream: answer("then:")}, nil) // Then can't half-close
	c, err := f.hedge.DialContext(f.ctx, "tcp", hedgeDest)
	require.NoError(t, err)
	defer c.Close()
	_, err = c.Write([]byte(tlsRecord("request")))
	require.NoError(t, err)
	require.NoError(t, c.(N.WriteCloser).CloseWrite())
	require.NoError(t, c.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, err = c.Read(make([]byte, 64))
	require.ErrorIs(t, err, errors.ErrUnsupported,
		"a Then that can't repeat the client's half-close must fail the move, not hide the EOF")
}

func TestHedgeRearmsCommitTimeoutOnceAPrefixClassifies(t *testing.T) {
	f := newHedgeFixture(t, &fakeOutbound{stream: blackhole}, &fakeOutbound{stream: answer("then:")}, nil)
	c, err := f.hedge.DialContext(f.ctx, "tcp", hedgeDest)
	require.NoError(t, err)
	defer c.Close()
	record := tlsRecord("client-hello")
	_, err = c.Write([]byte(record[:1]))
	require.NoError(t, err)
	time.Sleep(250 * time.Millisecond) // the first commit timeout expires while undecided
	_, err = c.Write([]byte(record[1:]))
	require.NoError(t, err)
	require.NoError(t, c.SetReadDeadline(time.Now().Add(3*time.Second)))
	buf := make([]byte, 64)
	n, err := c.Read(buf)
	require.NoError(t, err, "a connection that became replayable must get a fresh commit timeout")
	require.Equal(t, "then:"+record, string(buf[:n]))
}

// deadlineRecorder records the last read deadline set on it.
type deadlineRecorder struct {
	net.Conn
	mu   sync.Mutex
	last time.Time
}

func (d *deadlineRecorder) SetReadDeadline(t time.Time) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.last = t
	return d.Conn.SetReadDeadline(t)
}

func TestHedgeConcurrentDeadlineSettersAgree(t *testing.T) {
	var rec *deadlineRecorder
	first := &fakeOutbound{stream: blackhole, wrap: func(c net.Conn) net.Conn { rec = &deadlineRecorder{Conn: c}; return rec }}
	f := newHedgeFixture(t, first, &fakeOutbound{stream: answer("then:")}, nil)
	c, err := f.hedge.DialContext(f.ctx, "tcp", hedgeDest)
	require.NoError(t, err)
	defer c.Close()
	s := c.(*hedgeStream)
	base := time.Now().Add(time.Hour)
	for round := range 50 {
		var wg sync.WaitGroup
		for i := range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_ = c.SetReadDeadline(base.Add(time.Duration(round*8+i) * time.Millisecond))
			}()
		}
		wg.Wait()
		s.mu.Lock()
		stored := s.readDeadline
		s.mu.Unlock()
		rec.mu.Lock()
		applied := rec.last
		rec.mu.Unlock()
		require.True(t, stored.Equal(applied), "round %d: stored %v but First holds %v", round, stored, applied)
	}
}

func TestNewHedgeRejectsItselfAsFirstOrThen(t *testing.T) {
	ctx := service.ContextWithDefaultRegistry(context.Background())
	for _, opts := range []option.HedgeOutboundOptions{
		{First: "h", Then: "then"},
		{First: "first", Then: "h"},
	} {
		_, err := NewHedge(ctx, nil, log.NewNOPFactory().Logger(), "h", opts)
		require.Error(t, err, "%+v", opts)
	}
}

// Two hedges whose First names the other would recurse forever; the loop is
// caught, and each falls back to its Then.
func TestHedgeLoopThroughFirstEnds(t *testing.T) {
	thenA := &fakeOutbound{tag: "then-a", stream: answer("then-a:"), packet: func(p []byte) []byte { return append([]byte("then-a:"), p...) }}
	thenB := &fakeOutbound{tag: "then-b", stream: answer("then-b:")}
	mgr := &grouptest.Manager{Members: map[string]adapter.Outbound{"then-a": thenA, "then-b": thenB}}
	ctx := service.ContextWithDefaultRegistry(context.Background())
	service.MustRegister[adapter.OutboundManager](ctx, mgr)
	newHedge := func(tag, first, then string) *Hedge {
		out, err := NewHedge(ctx, nil, log.NewNOPFactory().Logger(), tag,
			option.HedgeOutboundOptions{First: first, Then: then, CommitTimeout: badoption.Duration(time.Minute)})
		require.NoError(t, err)
		return out.(*Hedge)
	}
	a := newHedge("a", "b", "then-a")
	mgr.Members["a"] = a
	mgr.Members["b"] = newHedge("b", "a", "then-b")

	type result struct {
		reply string
		err   error
	}
	got := make(chan result, 1)
	go func() {
		c, err := a.DialContext(ctx, "tcp", hedgeDest)
		if err != nil {
			got <- result{err: err}
			return
		}
		defer c.Close()
		// Before any reply commits: the inner hedge's loop error didn't
		// mark the site bad.
		if v := a.cache.verdict(hedgeKeyFor(context.Background(), "tcp", hedgeDest)); v == hedgeBad {
			got <- result{err: errors.New("a hedge loop marked the site bad")}
			return
		}
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		if _, err := c.Write([]byte(tlsRecord("hi"))); err != nil {
			got <- result{err: err}
			return
		}
		buf := make([]byte, 64)
		n, err := c.Read(buf)
		got <- result{reply: string(buf[:n]), err: err}
	}()
	select {
	case r := <-got:
		require.NoError(t, r.err)
		// a's First is b; b's First (a) fails as a loop, so b uses then-b.
		require.Equal(t, "then-b:"+tlsRecord("hi"), r.reply)
	case <-time.After(5 * time.Second):
		t.Fatal("dialing a hedge loop never returned")
	}

	pc, err := a.DialContext(ctx, "udp", hedgeDest)
	require.NoError(t, err, "a UDP dial through DialContext isn't mistaken for a loop")
	pc.Close()
}

// commitThenReset opens a connection, lets First reply, then has a reset
// reach it as a failure after the commit, as the watchdog's would.
func commitThenReset(t *testing.T, f *hedgeFixture, viaMove bool) net.Conn {
	t.Helper()
	c, err := f.hedge.DialContext(f.ctx, "tcp", hedgeDest)
	require.NoError(t, err)
	require.Equal(t, "first:"+tlsRecord("hi"), exchange(t, c, tlsRecord("hi")))
	s := c.(*hedgeStream)
	if viaMove {
		// A failure that saw the connection uncommitted, then lost the
		// race to the reply.
		s.beginMove(lAdapter.UserFailureReset, func() error { return nil })
	} else {
		s.firstFailed(lAdapter.UserFailureReset, s.move)
	}
	return c
}

// A reset after First replied is a strike against the site: one is usually
// teardown, so only the second, with no clean connection between, marks it
// bad. Both ways a reset after the commit arrives count.
func TestHedgeResetsAfterAReplyTakeTwoStrikes(t *testing.T) {
	for _, viaMove := range []bool{false, true} {
		f := newHedgeFixture(t, &fakeOutbound{stream: answer("first:")}, &fakeOutbound{stream: answer("then:")}, longCommit)
		c := commitThenReset(t, f, viaMove)
		require.Equal(t, hedgeGood, f.verdict(hedgeDest.String()), "one reset after a reply is a strike, not a block")
		c.Close()
		c = commitThenReset(t, f, viaMove)
		require.Equal(t, hedgeBad, f.verdict(hedgeDest.String()), "the second marks the site bad")
		c.Close()
	}
}

// A connection that closes cleanly after First replied clears the strikes.
func TestHedgeCleanConnectionClearsStrikes(t *testing.T) {
	f := newHedgeFixture(t, &fakeOutbound{stream: answer("first:")}, &fakeOutbound{stream: answer("then:")}, longCommit)
	commitThenReset(t, f, false).Close()
	c, err := f.hedge.DialContext(f.ctx, "tcp", hedgeDest)
	require.NoError(t, err)
	require.Equal(t, "first:"+tlsRecord("ok"), exchange(t, c, tlsRecord("ok")))
	c.Close() // clean
	commitThenReset(t, f, false).Close()
	require.Equal(t, hedgeGood, f.verdict(hedgeDest.String()), "the clean connection wiped the first strike")
}

// One connection strikes once, however many paths see its reset.
func TestHedgeOneConnectionStrikesOnce(t *testing.T) {
	f := newHedgeFixture(t, &fakeOutbound{stream: answer("first:")}, &fakeOutbound{stream: answer("then:")}, longCommit)
	c := commitThenReset(t, f, true)
	s := c.(*hedgeStream)
	s.firstFailed(lAdapter.UserFailureReset, s.move) // the same reset, handled
	require.Equal(t, hedgeGood, f.verdict(hedgeDest.String()))
	c.Close()
}

// A stall after a reply isn't teardown: it marks the site bad at once.
func TestHedgeStallAfterAReplyMarksBad(t *testing.T) {
	f := newHedgeFixture(t, &fakeOutbound{stream: answer("first:")}, &fakeOutbound{stream: answer("then:")}, longCommit)
	c, err := f.hedge.DialContext(f.ctx, "tcp", hedgeDest)
	require.NoError(t, err)
	defer c.Close()
	require.Equal(t, "first:"+tlsRecord("hi"), exchange(t, c, tlsRecord("hi")))
	s := c.(*hedgeStream)
	s.firstFailed(lAdapter.UserFailureStall, s.move)
	require.Equal(t, hedgeBad, f.verdict(hedgeDest.String()))
}

// Strikes expire with the failure TTL.
func TestHedgeCacheStrikesExpire(t *testing.T) {
	c := newHedgeCache()
	now := time.Now()
	c.now = func() time.Time { return now }
	k := hedgeKey{site: "example.com", network: "tcp"}
	require.False(t, c.strike(k, time.Minute))
	now = now.Add(2 * time.Minute)
	require.False(t, c.strike(k, time.Minute), "the first strike expired, so this is the first again")
	require.True(t, c.strike(k, time.Minute))
	require.False(t, c.strike(k, time.Minute), "the count starts over after marking")
	c.clearStrikes(k)
	require.False(t, c.strike(k, time.Minute))
}

// A reply that lands after a failure doesn't mark the site good again.
func TestHedgeReplyAfterAFailureKeepsItBad(t *testing.T) {
	f := newHedgeFixture(t, &fakeOutbound{stream: answer("first:")}, &fakeOutbound{stream: answer("then:")}, longCommit)
	c, err := f.hedge.DialContext(f.ctx, "tcp", hedgeDest)
	require.NoError(t, err)
	defer c.Close()
	require.NoError(t, c.SetDeadline(time.Now().Add(5*time.Second)))
	_, err = c.Write([]byte("hello")) // not a handshake, so a failure can't move it
	require.NoError(t, err)
	s := c.(*hedgeStream)
	s.beginMove(lAdapter.UserFailureReset, func() error { return nil })
	require.Equal(t, hedgeBad, f.verdict(hedgeDest.String()))
	s.commit(s.releaseLocked) // the reply that was on its way
	require.Equal(t, hedgeBad, f.verdict(hedgeDest.String()), "the late reply doesn't mark it good")
}

// A reply doesn't clear a failure that hasn't expired: it can come from a
// connection opened before the site failed. Once it expires, good sticks.
func TestHedgeCacheGoodDoesNotClearALiveFailure(t *testing.T) {
	c := newHedgeCache()
	now := time.Now()
	c.now = func() time.Time { return now }
	k := hedgeKey{site: "example.com", network: "tcp"}
	c.mark(k, hedgeBad, time.Minute)
	c.mark(k, hedgeGood, time.Hour)
	require.Equal(t, hedgeBad, c.verdict(k))
	now = now.Add(2 * time.Minute)
	c.mark(k, hedgeGood, time.Hour)
	require.Equal(t, hedgeGood, c.verdict(k))
}

// clearStrikes from a connection on a network the cache has forgotten
// leaves the new network's strikes alone.
func TestHedgeCacheClearStrikesIgnoresAnOldNetwork(t *testing.T) {
	c := newHedgeCache()
	old := hedgeKey{site: "example.com", network: "tcp", gen: c.generation()}
	c.clear()
	cur := hedgeKey{site: "example.com", network: "tcp", gen: c.generation()}
	require.False(t, c.strike(cur, time.Minute))
	c.clearStrikes(old)
	require.True(t, c.strike(cur, time.Minute), "the old connection's clean close didn't wipe the strike")
}

// A post-commit report of no reply is ignored: a reply committed while the
// watchdog's report was on its way.
func TestHedgeNoReplyReportAfterACommitIsIgnored(t *testing.T) {
	f := newHedgeFixture(t, &fakeOutbound{stream: answer("first:")}, &fakeOutbound{stream: answer("then:")},
		func(o *option.HedgeOutboundOptions) { o.CommitTimeout = badoption.Duration(time.Minute) })
	c, err := f.hedge.DialContext(f.ctx, "tcp", hedgeDest)
	require.NoError(t, err)
	defer c.Close()
	require.Equal(t, "first:"+tlsRecord("hi"), exchange(t, c, tlsRecord("hi")))
	s := c.(*hedgeStream)
	s.firstFailed(lAdapter.UserFailureNoResponse, s.move)
	require.Equal(t, hedgeGood, f.verdict(hedgeDest.String()))
}

// A write that runs out the caller's deadline isn't a reset by First.
func TestHedgeWriteDeadlineIsNotAReset(t *testing.T) {
	f := newHedgeFixture(t, &fakeOutbound{stream: blackhole, wrap: func(c net.Conn) net.Conn {
		return &grouptest.FailingConn{Conn: c, Err: grouptest.TimeoutErr{}, FailWrite: true}
	}}, &fakeOutbound{stream: answer("then:")},
		func(o *option.HedgeOutboundOptions) { o.CommitTimeout = badoption.Duration(time.Minute) })
	c, err := f.hedge.DialContext(f.ctx, "tcp", hedgeDest)
	require.NoError(t, err)
	defer c.Close()
	_, err = c.Write([]byte(tlsRecord("hi")))
	require.Error(t, err)
	require.NotEqual(t, hedgeBad, f.verdict(hedgeDest.String()))
	require.EqualValues(t, 0, f.then.dials.Load(), "no move to Then for the caller's own timeout")
}

// The watchdog's synchronous reset note strikes before the client sees the
// error, so a close that follows at once isn't taken as clean.
func TestHedgeResetNotedBeforeTheCloseStrikes(t *testing.T) {
	f := newHedgeFixture(t, &fakeOutbound{stream: answer("first:")}, &fakeOutbound{stream: answer("then:")},
		func(o *option.HedgeOutboundOptions) { o.CommitTimeout = badoption.Duration(time.Minute) })
	for _, want := range []hedgeVerdict{hedgeGood, hedgeBad} {
		c, err := f.hedge.DialContext(f.ctx, "tcp", hedgeDest)
		require.NoError(t, err)
		require.Equal(t, "first:"+tlsRecord("hi"), exchange(t, c, tlsRecord("hi")))
		c.(*hedgeStream).noteReset() // as the watchdog does
		c.Close()                    // before firstFailed would have run
		require.Equal(t, want, f.verdict(hedgeDest.String()))
	}
}

// longCommit keeps the commit timer out of tests that need First to reply.
func longCommit(o *option.HedgeOutboundOptions) { o.CommitTimeout = badoption.Duration(time.Minute) }

// A real reset after First replied, through the watchdog, with the client
// closing as soon as it sees the error: the strikes still add up.
func TestHedgeRealResetsAfterAReplyStrikeBeforeTheClose(t *testing.T) {
	f := newHedgeFixture(t, &fakeOutbound{stream: blackhole, wrap: func(c net.Conn) net.Conn {
		return &grouptest.FailingConn{Conn: c, Err: grouptest.ConnResetErr(), FirstN: 8}
	}}, &fakeOutbound{stream: answer("then:")}, longCommit)
	for i := range 2 {
		c, err := f.hedge.DialContext(f.ctx, "tcp", hedgeDest)
		require.NoError(t, err)
		require.NoError(t, c.SetDeadline(time.Now().Add(5*time.Second)))
		_, err = c.Write([]byte(tlsRecord("hi")))
		require.NoError(t, err)
		buf := make([]byte, 16)
		n, err := c.Read(buf)
		require.NoError(t, err, "First's reply commits")
		require.Equal(t, 8, n)
		_, err = c.Read(buf)
		require.Error(t, err, "then First resets")
		c.Close()
		if i == 0 {
			require.NotEqual(t, hedgeBad, f.verdict(hedgeDest.String()), "one strike")
		}
	}
	require.Equal(t, hedgeBad, f.verdict(hedgeDest.String()), "two strikes, though each client closed at once")
}

// partialTimeoutConn sends the first k bytes of its first write and reports
// the caller's deadline expiring; later writes go through whole.
type partialTimeoutConn struct {
	net.Conn
	k    int
	done bool
}

func (c *partialTimeoutConn) Write(p []byte) (int, error) {
	if !c.done {
		c.done = true
		n := min(c.k, len(p))
		return n, grouptest.TimeoutErr{}
	}
	return len(p), nil
}

// A write that times out partway, then the caller's retry of the rest, then
// a fallback: Then gets the opening once, not with its tail twice.
func TestHedgeTimedOutPartialWriteReplaysOnce(t *testing.T) {
	f := newHedgeFixture(t, &fakeOutbound{stream: blackhole, wrap: func(c net.Conn) net.Conn {
		return &partialTimeoutConn{Conn: c, k: 4}
	}}, &fakeOutbound{stream: answer("then:")}, nil)
	c, err := f.hedge.DialContext(f.ctx, "tcp", hedgeDest)
	require.NoError(t, err)
	defer c.Close()
	require.NoError(t, c.SetDeadline(time.Now().Add(5*time.Second)))
	opening := []byte(tlsRecord("client hello"))
	n, err := c.Write(opening)
	require.Error(t, err)
	require.Equal(t, 4, n)
	_, err = c.Write(opening[n:]) // the caller retries the rest
	require.NoError(t, err)
	buf := make([]byte, 64)
	got, err := c.Read(buf) // First never answers, so the hedge moves
	require.NoError(t, err)
	require.Equal(t, "then:"+string(opening), string(buf[:got]))
}

// A write whose failure moves the connection, with Then's dial outlasting
// the caller's write deadline: the write reports all of p taken, since the
// move replays it, so the caller doesn't resend any and Then gets the
// opening once.
func TestHedgeWriteDeadlineDuringAMoveReportsTheWriteTaken(t *testing.T) {
	f := newHedgeFixture(t, &fakeOutbound{stream: blackhole, wrap: func(c net.Conn) net.Conn {
		return &grouptest.FailingConn{Conn: c, Err: grouptest.ConnResetErr(), FailWrite: true}
	}}, &fakeOutbound{stream: answer("then:"), delay: 300 * time.Millisecond}, longCommit)
	c, err := f.hedge.DialContext(f.ctx, "tcp", hedgeDest)
	require.NoError(t, err)
	defer c.Close()
	opening := []byte(tlsRecord("client hello"))
	require.NoError(t, c.SetWriteDeadline(time.Now().Add(50*time.Millisecond)))
	n, err := c.Write(opening)
	require.Error(t, err, "the caller's deadline ran out during the move")
	require.Equal(t, len(opening), n, "the move replays all of it")
	var ne net.Error
	require.ErrorAs(t, err, &ne)
	require.True(t, ne.Timeout())
	// Only a read deadline: the replay mustn't depend on the caller
	// extending the write deadline that ran out.
	require.NoError(t, c.SetReadDeadline(time.Now().Add(5*time.Second)))
	buf := make([]byte, 64)
	got, err := c.Read(buf)
	require.NoError(t, err)
	require.Equal(t, "then:"+string(opening), string(buf[:got]))
}

// A move that fails because Then's dial timed out isn't reported as a
// timeout, so a caller that retries timeouts sees the connection is dead.
func TestHedgeFailedMoveIsNotATimeout(t *testing.T) {
	old := hedgeFailoverDialTimeout
	hedgeFailoverDialTimeout = 200 * time.Millisecond
	t.Cleanup(func() { hedgeFailoverDialTimeout = old })
	f := newHedgeFixture(t, &fakeOutbound{stream: blackhole}, &fakeOutbound{hang: true}, nil)
	c, err := f.hedge.DialContext(f.ctx, "tcp", hedgeDest)
	require.NoError(t, err)
	defer c.Close()
	_, err = c.Write([]byte(tlsRecord("hi")))
	require.NoError(t, err)
	require.NoError(t, c.SetReadDeadline(time.Now().Add(hedgeFailoverDialTimeout+5*time.Second)))
	_, err = c.Read(make([]byte, 16))
	require.Error(t, err)
	var ne net.Error
	if errors.As(err, &ne) {
		require.False(t, ne.Timeout(), "a failed move isn't a timeout: %v", err)
	}
	var me *hedgeMoveError
	require.ErrorAs(t, err, &me, "the move's failure, with its cause")
	require.NotErrorIs(t, err, context.Canceled, "a Then dial that timed out isn't a cancellation")
}

// A deadline the caller sets while the move is under way, even one already
// passed, doesn't fail the replay of writes it took.
func TestHedgeDeadlineSetDuringTheMoveSparesTheReplay(t *testing.T) {
	// Then reads late, so the replay's write is blocked when the deadline
	// is set.
	slowReader := func(c net.Conn) {
		time.Sleep(300 * time.Millisecond)
		answer("then:")(c)
	}
	f := newHedgeFixture(t, &fakeOutbound{stream: blackhole}, &fakeOutbound{stream: slowReader}, nil)
	c, err := f.hedge.DialContext(f.ctx, "tcp", hedgeDest)
	require.NoError(t, err)
	defer c.Close()
	opening := []byte(tlsRecord("hello"))
	_, err = c.Write(opening)
	require.NoError(t, err)
	s := c.(*hedgeStream)
	require.Eventually(t, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.pending != nil
	}, 2*time.Second, 5*time.Millisecond, "the replay never started")
	require.NoError(t, c.SetWriteDeadline(time.Now().Add(-time.Second))) // already passed
	require.NoError(t, c.SetReadDeadline(time.Now().Add(5*time.Second)))
	buf := make([]byte, 64)
	n, err := c.Read(buf)
	require.NoError(t, err, "the replay went through")
	require.Equal(t, "then:"+string(opening), string(buf[:n]))
}

// The client closing while Then is still dialing ends the move as a close,
// not as a failure of Then.
func TestHedgeCloseDuringTheMoveIsNotAMoveFailure(t *testing.T) {
	f := newHedgeFixture(t, &fakeOutbound{stream: blackhole}, &fakeOutbound{stream: answer("then:"), delay: time.Minute}, nil)
	c, err := f.hedge.DialContext(f.ctx, "tcp", hedgeDest)
	require.NoError(t, err)
	_, err = c.Write([]byte(tlsRecord("hi")))
	require.NoError(t, err)
	s := c.(*hedgeStream)
	var moved chan struct{}
	require.Eventually(t, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		moved = s.moved
		return s.moving
	}, 2*time.Second, 5*time.Millisecond, "the move never started")
	c.Close()
	select {
	case <-moved:
	case <-time.After(5 * time.Second):
		t.Fatal("the move didn't end on close")
	}
	s.mu.Lock()
	moveErr := s.moveErr
	s.mu.Unlock()
	require.Error(t, moveErr)
	var me *hedgeMoveError
	require.False(t, errors.As(moveErr, &me), "a close isn't a move failure: %v", moveErr)
	require.ErrorIs(t, moveErr, net.ErrClosed, "it reads as the close it was")
}

// A failed move whose cause is a deadline doesn't read as a timeout to
// errors.Is either.
func TestHedgeMoveErrorHidesADeadlineCause(t *testing.T) {
	for _, cause := range []error{os.ErrDeadlineExceeded, context.DeadlineExceeded} {
		err := error(newHedgeMoveError(cause))
		require.NotErrorIs(t, err, os.ErrDeadlineExceeded)
		require.NotErrorIs(t, err, context.DeadlineExceeded)
	}
	require.ErrorIs(t, newHedgeMoveError(errors.ErrUnsupported), errors.ErrUnsupported, "other causes stay reachable")
	var opReset *net.OpError
	require.True(t, errors.As(newHedgeMoveError(&net.OpError{Op: "write", Err: syscall.ECONNRESET}), &opReset),
		"a cause that isn't a timeout keeps its details")
	var opTimeout *net.OpError
	require.False(t, errors.As(newHedgeMoveError(&net.OpError{Op: "dial", Err: syscall.ETIMEDOUT}), &opTimeout),
		"any cause that is a timeout is hidden, not only the deadline sentinels")
	var op *net.OpError
	require.False(t, errors.As(newHedgeMoveError(&net.OpError{Op: "write", Err: os.ErrDeadlineExceeded}), &op),
		"nor through a cause's own timeout")
}

// notTimeoutWrapper is an error that isn't a timeout itself but wraps one.
type notTimeoutWrapper struct{ err error }

func (w notTimeoutWrapper) Error() string   { return "permanent: " + w.err.Error() }
func (w notTimeoutWrapper) Unwrap() error   { return w.err }
func (w notTimeoutWrapper) Timeout() bool   { return false }
func (w notTimeoutWrapper) Temporary() bool { return false }

// A timeout anywhere beneath a move failure stays hidden: under a wrapper
// that isn't a timeout itself, or in one branch of a joined error.
func TestHedgeMoveErrorHidesANestedTimeout(t *testing.T) {
	nested := notTimeoutWrapper{&net.OpError{Op: "write", Err: syscall.ETIMEDOUT}}
	joined := errors.Join(&net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}, &net.OpError{Op: "dial", Err: syscall.ETIMEDOUT})
	for _, cause := range []error{nested, joined} {
		var op *net.OpError
		require.False(t, errors.As(newHedgeMoveError(cause), &op), "%v", cause)
	}
}

// closeErrConn's writes block until it's closed, then fail with an error
// of its own, as a transport whose closed-conn error isn't net.ErrClosed.
type closeErrConn struct {
	net.Conn
	closed chan struct{}
	once   sync.Once
}

func (c *closeErrConn) Write([]byte) (int, error) {
	<-c.closed
	return 0, errors.New("mux: stream closed")
}

func (c *closeErrConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

// A replay the failover timer cut short ends as a timeout, whatever error
// Then's conn returns once closed, and keeps that error for diagnostics.
func TestHedgeReplayCutShortByTheTimerIsATimeout(t *testing.T) {
	old := hedgeFailoverDialTimeout
	hedgeFailoverDialTimeout = 200 * time.Millisecond
	t.Cleanup(func() { hedgeFailoverDialTimeout = old })
	then := &fakeOutbound{stream: blackhole, wrap: func(c net.Conn) net.Conn {
		return &closeErrConn{Conn: c, closed: make(chan struct{})}
	}}
	f := newHedgeFixture(t, &fakeOutbound{stream: blackhole}, then, nil)
	c, err := f.hedge.DialContext(f.ctx, "tcp", hedgeDest)
	require.NoError(t, err)
	defer c.Close()
	_, err = c.Write([]byte(tlsRecord("hi")))
	require.NoError(t, err)
	require.NoError(t, c.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, err = c.Read(make([]byte, 16))
	var me *hedgeMoveError
	require.ErrorAs(t, err, &me)
	require.ErrorIs(t, me.cause, os.ErrDeadlineExceeded, "the timer is the cause")
	require.NotErrorIs(t, err, os.ErrDeadlineExceeded, "but the dead connection doesn't read as a timeout")
	require.False(t, dataplane.IsTimeout(err))
	require.Contains(t, err.Error(), "mux: stream closed", "the transport's own error is kept for diagnostics")
	require.NotContains(t, err.Error(), "\n", "on one line")
}

// customIsTimeout reports a deadline only through its own Is method.
type customIsTimeout struct{}

func (customIsTimeout) Error() string        { return "custom deadline" }
func (customIsTimeout) Is(target error) bool { return target == os.ErrDeadlineExceeded }

// A cause that reads as a deadline only through its own Is is hidden too.
func TestHedgeMoveErrorHidesACustomIsTimeout(t *testing.T) {
	require.NotErrorIs(t, newHedgeMoveError(customIsTimeout{}), os.ErrDeadlineExceeded)
}

func TestHedgeMarkBadLogsAFailureKind(t *testing.T) {
	var buf bytes.Buffer
	factory := log.NewDefaultFactory(context.Background(), log.Formatter{}, &buf, "", nil, false)
	factory.SetLevel(log.LevelDebug)
	require.NoError(t, factory.Start())
	defer factory.Close()
	mgr := &grouptest.Manager{Members: map[string]adapter.Outbound{
		"first": &fakeOutbound{tag: "first"}, "then": &fakeOutbound{tag: "then"},
	}}
	ctx := service.ContextWithDefaultRegistry(context.Background())
	service.MustRegister[adapter.OutboundManager](ctx, mgr)
	out, err := NewHedge(ctx, nil, factory.Logger(), "hedge", option.HedgeOutboundOptions{First: "first", Then: "then"})
	require.NoError(t, err)

	// sing's formatter panics on a named type that isn't a Stringer.
	out.(*Hedge).markBad(ctx, hedgeKey{site: "example.com", network: "tcp"}, lAdapter.UserFailureReset)
	assert.Contains(t, buf.String(), "failed for example.com/tcp ("+string(lAdapter.UserFailureReset)+")")
}
