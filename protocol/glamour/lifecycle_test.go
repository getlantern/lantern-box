package glamour

import (
	"bytes"
	"context"
	"encoding/base64"
	"io"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/getlantern/glamour"
	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing/common/json/badoption"
	N "github.com/sagernet/sing/common/network"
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

// A served stream whose connection Close has taken between the handshake
// and the handoff isn't routed: its onClose runs instead.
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
	ib, err := NewInbound(context.Background(), r, log.NewNOPFactory().NewLogger("h"), "h", opts)
	require.NoError(t, err)
	i := ib.(*Inbound)
	require.NoError(t, i.Start(adapter.StartStateStart))
	t.Cleanup(func() { i.Close() })
	testBeforeHandoff = func() { i.Close() }
	t.Cleanup(func() { testBeforeHandoff = nil })

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	cli, err := net.Dial("tcp", ln.Addr().String())
	require.NoError(t, err)
	defer cli.Close()
	srv, err := ln.Accept()
	require.NoError(t, err)
	closed := make(chan error, 1)
	go i.NewConnection(context.Background(), srv, adapter.InboundContext{}, func(err error) { closed <- err })
	stream, err := prog.WrapStream(cli, glamour.Env{Key: key})
	require.NoError(t, err)
	go stream.(interface{ Handshake() error }).Handshake()

	select {
	case <-closed:
	case <-r.routed:
		t.Fatal("routed a connection Close had taken")
	case <-time.After(10 * time.Second):
		t.Fatal("the connection was neither routed nor closed")
	}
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
	require.NoError(t, i.Start(adapter.StartStateStart))
	t.Cleanup(func() { i.Close() })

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
