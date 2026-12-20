package glamour

import (
	"bytes"
	"context"
	"encoding/base64"
	"io"
	"net"
	"net/netip"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/getlantern/glamour"
	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing/common/json/badoption"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/service"
	"github.com/stretchr/testify/require"

	lopt "github.com/getlantern/lantern-box/option"
)

// fakeRouter records the connections it is handed.
type fakeRouter struct {
	adapter.Router
	routed chan struct{}
}

func (r *fakeRouter) RouteConnectionEx(context.Context, net.Conn, adapter.InboundContext, N.CloseHandlerFunc) {
	r.routed <- struct{}{}
}

// fakeTarget is a detour target that takes injected connections.
type fakeTarget struct{ adapter.Inbound }

func (fakeTarget) NewConnection(context.Context, net.Conn, adapter.InboundContext, N.CloseHandlerFunc) {
}

// fakeManager knows one detour target, "ss-in".
type fakeManager struct{ adapter.InboundManager }

func (fakeManager) Get(tag string) (adapter.Inbound, bool) {
	if tag == "ss-in" {
		return fakeTarget{}, true
	}
	return nil, false
}

// managerCtx carries an inbound manager in which the test inbounds'
// detour checks out.
func managerCtx() context.Context {
	return service.ContextWith[adapter.InboundManager](context.Background(), fakeManager{})
}

// A served stream whose connection Close has taken between the handshake
// and the handoff isn't routed: its onClose runs, with net.ErrClosed.
func TestHandoffAfterClose(t *testing.T) {
	prog, err := glamour.CompileJSON([]byte(testStreamSpec), glamour.CompileOptions{})
	require.NoError(t, err)
	key, err := base64.StdEncoding.DecodeString(testKey)
	require.NoError(t, err)
	dir := t.TempDir()
	masq, err := glamour.NewDialMasquerade(glamour.DialMasqueradeConfig{Upstreams: []string{"127.0.0.1:1"}})
	require.NoError(t, err)
	past := time.Now().Add(-5 * time.Minute).UnixNano()
	seed, err := prog.NewStreamServer(glamour.StreamServerConfig{
		Env: glamour.Env{Key: key, Clock: func() int64 { return 0 }, WallStart: past}, Masquerade: masq, StateDir: dir,
	})
	require.NoError(t, err)
	require.NoError(t, seed.Close())

	loopback := badoption.Addr(netip.MustParseAddr("127.0.0.1"))
	opts := inboundOptions(func(o *lopt.GlamourInboundOptions) {
		o.StateDir = dir
		o.Listen = &loopback
	})
	r := &fakeRouter{routed: make(chan struct{}, 1)}
	ib, err := NewInbound(managerCtx(), r, log.NewNOPFactory().NewLogger("h"), "h", opts)
	require.NoError(t, err)
	i := ib.(*Inbound)
	t.Cleanup(func() { i.Close() })
	require.NoError(t, i.Start(adapter.StartStateStart))
	require.NoError(t, i.Start(adapter.StartStatePostStart))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close() })
	cli, err := net.Dial("tcp", ln.Addr().String())
	require.NoError(t, err)
	t.Cleanup(func() { cli.Close() })
	srv, err := ln.Accept()
	require.NoError(t, err)
	t.Cleanup(func() { srv.Close() })

	// The hook goes in only once the sockets are up. On every way out its
	// cleanup closes the sockets and the inbound, then waits for the
	// handler before resetting it.
	hooked := make(chan struct{}, 1)
	testBeforeHandoff = func() {
		hooked <- struct{}{}
		i.Close()
	}
	closed := make(chan error, 1)
	handled := make(chan struct{})
	t.Cleanup(func() {
		cli.Close()
		srv.Close()
		i.Close()
		select {
		case <-handled:
		case <-time.After(10 * time.Second):
			t.Error("the handler never returned")
		}
		testBeforeHandoff = nil
	})
	go func() {
		i.NewConnection(context.Background(), srv, adapter.InboundContext{}, func(err error) { closed <- err })
		close(handled)
	}()
	stream, err := prog.WrapStream(cli, glamour.Env{Key: key})
	require.NoError(t, err)
	go stream.(interface{ Handshake() error }).Handshake()

	select {
	case err := <-closed:
		require.ErrorIs(t, err, net.ErrClosed)
	case <-r.routed:
		t.Fatal("routed a connection Close had taken")
	case <-time.After(10 * time.Second):
		t.Fatal("the connection was neither routed nor closed")
	}
	select {
	case <-hooked:
	default:
		t.Fatal("closed before the handoff hook ran")
	}
}

// With no inbound manager in its context, an inbound can't check its
// detour: it stays pending, and a connection is spliced, not served.
func TestDetourUncheckedWithoutManager(t *testing.T) {
	loopback := badoption.Addr(netip.MustParseAddr("127.0.0.1"))
	opts := inboundOptions(func(o *lopt.GlamourInboundOptions) {
		o.StateDir = t.TempDir()
		o.Listen = &loopback
	})
	ib, err := NewInbound(context.Background(), &fakeRouter{routed: make(chan struct{}, 1)}, log.NewNOPFactory().NewLogger("h"), "h", opts)
	require.NoError(t, err)
	i := ib.(*Inbound)
	t.Cleanup(func() { i.Close() })
	require.NoError(t, i.Start(adapter.StartStateStart))
	require.NoError(t, i.Start(adapter.StartStatePostStart))
	require.Equal(t, detourPending, i.detour.Load())

	// Even with a stream server, nothing is served.
	ib2, err := NewInbound(managerCtx(), &fakeRouter{routed: make(chan struct{}, 1)}, log.NewNOPFactory().NewLogger("h2"), "h2", inboundOptions(func(o *lopt.GlamourInboundOptions) {
		o.StateDir = t.TempDir()
		o.Listen = &loopback
		o.Key = base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{9}, 32))
	}))
	require.NoError(t, err)
	i2 := ib2.(*Inbound)
	t.Cleanup(func() { i2.Close() })
	require.NoError(t, i2.Start(adapter.StartStateStart))
	require.NoError(t, i2.Start(adapter.StartStatePostStart))
	require.Equal(t, detourOK, i2.detour.Load(), "with a manager, the detour checks out")
}

// The retry's interval is read as it is started, by its caller, not by its
// goroutine later, so changing serverRetry meanwhile, as a test's cleanup
// does, neither races it nor changes it.
func TestRetryIntervalCaptured(t *testing.T) {
	old := serverRetry
	serverRetry = time.Hour
	t.Cleanup(func() { serverRetry = old })
	parent := t.TempDir()
	loopback := badoption.Addr(netip.MustParseAddr("127.0.0.1"))
	opts := inboundOptions(func(o *lopt.GlamourInboundOptions) {
		o.StateDir = parent + "/missing/../state" // unresolved: no server yet
		o.Listen = &loopback
	})
	ib, err := NewInbound(managerCtx(), &fakeRouter{routed: make(chan struct{}, 1)}, log.NewNOPFactory().NewLogger("h"), "h", opts)
	require.NoError(t, err)
	i := ib.(*Inbound)
	t.Cleanup(func() { i.Close() })
	require.NoError(t, i.Start(adapter.StartStateStart))
	require.Nil(t, i.srv.Load())

	// A retry started at 20 ms keeps to it, though serverRetry says an hour.
	require.NoError(t, os.Mkdir(parent+"/missing", 0o700))
	stop := make(chan struct{})
	defer close(stop)
	go i.retryServer(stop, 20*time.Millisecond)
	require.Eventually(t, func() bool { return i.srv.Load() != nil }, 5*time.Second, 10*time.Millisecond)
}

// Close ends a splice whose peer has half-closed, which leaves the relay
// reading only the upstream, an idle one that got the peer's EOF and
// stays open: the inbound dials and tracks the upstream, so the relay
// finishes.
func TestCloseEndsHalfClosedSplice(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	eof := make(chan net.Conn, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		io.Copy(io.Discard, c) // until the peer's half-close
		eof <- c               // and stay open, writing nothing
	}()
	loopback := badoption.Addr(netip.MustParseAddr("127.0.0.1"))
	opts := inboundOptions(func(o *lopt.GlamourInboundOptions) {
		o.StateDir = t.TempDir()
		o.Listen = &loopback
		o.Masquerade.Upstreams = []string{ln.Addr().String()}
	})
	ib, err := NewInbound(context.Background(), &fakeRouter{routed: make(chan struct{}, 1)}, log.NewNOPFactory().NewLogger("h"), "h", opts)
	require.NoError(t, err)
	i := ib.(*Inbound)
	t.Cleanup(func() { i.Close() })
	require.NoError(t, i.Start(adapter.StartStateStart))
	require.NoError(t, i.Start(adapter.StartStatePostStart))

	pl, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer pl.Close()
	peer, err := net.Dial("tcp", pl.Addr().String())
	require.NoError(t, err)
	defer peer.Close()
	conn, err := pl.Accept()
	require.NoError(t, err)
	done := make(chan struct{})
	go func() {
		i.NewConnection(context.Background(), conn, adapter.InboundContext{}, nil)
		close(done)
	}()
	_, err = peer.Write(bytes.Repeat([]byte("probe!"), 50))
	require.NoError(t, err)
	require.NoError(t, peer.(*net.TCPConn).CloseWrite())
	var up net.Conn
	select {
	case up = <-eof:
	case <-time.After(10 * time.Second):
		t.Fatal("the upstream never got the peer's EOF")
	}
	defer up.Close()

	require.NoError(t, i.Close())
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the splice outlived Close")
	}
}

// A masquerade dial that finishes after Close closes its upstream and
// returns, without deadlocking on the connection tracking, and so does
// every other handler in flight.
func TestDialAfterClose(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	ups := make(chan net.Conn, 2)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			ups <- c
		}
	}()
	release, dialing := make(chan struct{}), make(chan struct{}, 2)
	old := testDial
	testDial = func(ctx context.Context, network, addr string) (net.Conn, error) {
		dialing <- struct{}{}
		<-release
		var d net.Dialer
		return d.DialContext(context.Background(), network, addr)
	}
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(func() {
		unblock()
		testDial = old
	})

	loopback := badoption.Addr(netip.MustParseAddr("127.0.0.1"))
	opts := inboundOptions(func(o *lopt.GlamourInboundOptions) {
		o.StateDir = t.TempDir()
		o.Listen = &loopback
		o.Masquerade.Upstreams = []string{ln.Addr().String()}
	})
	ib, err := NewInbound(context.Background(), &fakeRouter{routed: make(chan struct{}, 1)}, log.NewNOPFactory().NewLogger("h"), "h", opts)
	require.NoError(t, err)
	i := ib.(*Inbound)
	t.Cleanup(func() { i.Close() })
	require.NoError(t, i.Start(adapter.StartStateStart))
	require.NoError(t, i.Start(adapter.StartStatePostStart))

	pl, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer pl.Close()
	done := make(chan struct{}, 2)
	for range 2 {
		peer, err := net.Dial("tcp", pl.Addr().String())
		require.NoError(t, err)
		defer peer.Close()
		conn, err := pl.Accept()
		require.NoError(t, err)
		go func() {
			i.NewConnection(context.Background(), conn, adapter.InboundContext{}, nil)
			done <- struct{}{}
		}()
		_, err = peer.Write(bytes.Repeat([]byte("probe!"), 50))
		require.NoError(t, err)
		select {
		case <-dialing:
		case <-time.After(10 * time.Second):
			t.Fatal("the masquerade never dialed")
		}
	}
	require.NoError(t, i.Close())
	unblock()

	for range 2 {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("a handler is stuck after Close")
		}
	}
	for range 2 {
		var up net.Conn
		select {
		case up = <-ups:
		case <-time.After(5 * time.Second):
			t.Fatal("the dial never reached the upstream")
		}
		up.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, err := io.ReadAll(up)
		require.NoError(t, err, "the upstream is still open")
		up.Close()
	}
}

// A transparent masquerade's upstreams are tracked as a dial masquerade's
// are, so Close closes them. Off Linux, and without CAP_NET_ADMIN, it can't
// splice, and glamour's dial seam for it is unexported, so this drives the
// hook its configuration carries.
func TestTransparentUpstreamTracked(t *testing.T) {
	loopback := badoption.Addr(netip.MustParseAddr("127.0.0.1"))
	opts := inboundOptions(func(o *lopt.GlamourInboundOptions) {
		o.StateDir = t.TempDir()
		o.Listen = &loopback
	})
	ib, err := NewInbound(managerCtx(), &fakeRouter{routed: make(chan struct{}, 1)}, log.NewNOPFactory().NewLogger("h"), "h", opts)
	require.NoError(t, err)
	i := ib.(*Inbound)
	t.Cleanup(func() { i.Close() })
	require.NoError(t, i.Start(adapter.StartStateStart))

	cfg := transparentConfig(lopt.GlamourMasqueradeOptions{Mode: "transparent", Upstream: "10.0.0.2:8333", Mark: 51}, i.wrapUpstream)
	require.NotNil(t, cfg.WrapUpstream, "the transparent masquerade's upstreams aren't wrapped")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close() })
	up, err := net.Dial("tcp", ln.Addr().String())
	require.NoError(t, err)
	t.Cleanup(func() { up.Close() })
	node, err := ln.Accept()
	require.NoError(t, err)
	t.Cleanup(func() { node.Close() })
	wrapped := cfg.WrapUpstream(up)
	require.NotNil(t, wrapped)
	_, ok := wrapped.(interface{ CloseWrite() error })
	require.True(t, ok, "the wrapper keeps CloseWrite")

	require.NoError(t, i.Close())
	node.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, err = io.ReadAll(node)
	require.NoError(t, err, "the upstream is still open after Close")
	require.Nil(t, cfg.WrapUpstream(up), "an upstream wrapped after Close fails its splice")
}
