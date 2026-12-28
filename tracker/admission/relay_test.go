package admission

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/route"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/getlantern/lantern-box/tracker/datacap"
	"github.com/getlantern/lantern-box/tracker/metrics"
)

// tcpPair returns the two ends of a TCP connection over loopback.
func tcpPair(t *testing.T) (dialed, accepted net.Conn) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	dialed, err = net.Dial("tcp", listener.Addr().String())
	require.NoError(t, err)
	accepted, err = listener.Accept()
	require.NoError(t, err)
	t.Cleanup(func() {
		dialed.Close()
		accepted.Close()
	})
	return dialed, accepted
}

// stalledBuffer is the socket buffer of both ends of a connection to a
// stalledDestination. A buffer of a set size is one the kernel does not
// grow: left to size it, the kernel takes more of a blocked write a while
// after the write stopped moving.
const stalledBuffer = 64 << 10

// stalledDestination is a server that accepts connections and never reads
// them.
type stalledDestination struct {
	listener net.Listener
	accepted chan net.Conn
}

func newStalledDestination(t *testing.T) *stalledDestination {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	d := &stalledDestination{listener: listener, accepted: make(chan net.Conn, 16)}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			_ = conn.(*net.TCPConn).SetReadBuffer(stalledBuffer)
			d.accepted <- conn
		}
	}()
	t.Cleanup(func() {
		listener.Close()
		for {
			select {
			case conn := <-d.accepted:
				conn.Close()
			default:
				return
			}
		}
	})
	return d
}

func (d *stalledDestination) metadata() adapter.InboundContext {
	return adapter.InboundContext{
		Source:      from("203.0.113.1").Source,
		Destination: M.SocksaddrFromNet(d.listener.Addr()).Unwrap(),
	}
}

// expectNoOrderlyEnd reads what the destination was sent after the proxy
// dropped the connection. An orderly close would deliver everything and end
// the stream; a reset does not. Darwin can lose the reset segment of a
// connection whose receive window is closed, leaving the read to time out.
func expectNoOrderlyEnd(t *testing.T, peer net.Conn) {
	_ = peer.SetReadDeadline(time.Now().Add(time.Second))
	_, err := io.Copy(io.Discard, peer)
	if !errors.Is(err, os.ErrDeadlineExceeded) {
		assert.ErrorIs(t, err, syscall.ECONNRESET)
	}
}

// recordingDialer dials the destination as the direct outbound would, and
// keeps the connection it handed to the router.
type recordingDialer struct {
	conn net.Conn
}

func (d *recordingDialer) DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	conn, err := net.Dial(network, destination.String())
	if err == nil {
		_ = conn.(*net.TCPConn).SetWriteBuffer(stalledBuffer)
	}
	d.conn = conn
	return conn, err
}

func (d *recordingDialer) ListenPacket(context.Context, M.Socksaddr) (net.PacketConn, error) {
	return nil, os.ErrInvalid
}

// errorLogger records what is logged at error level.
type errorLogger struct {
	log.ContextLogger
	mu    sync.Mutex
	lines []string
}

func (l *errorLogger) Error(args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprint(args...))
}

func (l *errorLogger) ErrorContext(_ context.Context, args ...any) { l.Error(args...) }

func (l *errorLogger) logged() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.lines...)
}

// waitForGoroutines waits until no more than limit goroutines run.
func waitForGoroutines(t *testing.T, limit int) {
	for deadline := time.Now().Add(5 * time.Second); runtime.NumGoroutine() > limit; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			stacks := make([]byte, 1<<20)
			t.Fatalf("goroutines left running:\n%s", stacks[:runtime.Stack(stacks, true)])
		}
	}
}

func waitForEnd(t *testing.T, ended <-chan error) error {
	select {
	case err := <-ended:
		return err
	case <-time.After(5 * time.Second):
		stacks := make([]byte, 1<<20)
		t.Fatalf("the router's relay did not end:\n%s", stacks[:runtime.Stack(stacks, true)])
		return nil
	}
}

// The router's relay of a client uploading to a destination that does not
// read has both of its goroutines on the destination's socket: one in its
// write, one in its read. Closing the client's side wakes neither.
func TestShedFreesARelayBlockedOnItsDestination(t *testing.T) {
	destination := newStalledDestination(t)
	client, inbound := tcpPair(t)
	logger := log.NewNOPFactory().Logger()
	r := New(context.Background(), Limits{}, logger)
	defer r.Close()
	manager := route.NewConnectionManager(logger)
	dialer := &recordingDialer{}
	ctx := context.Background()

	before := runtime.NumGoroutine()
	conn := r.RoutedConnection(ctx, inbound, from("203.0.113.1"), nil, nil)
	ended := make(chan error, 1)
	manager.NewConnection(ctx, dialer, conn, destination.metadata(), func(err error) { ended <- err })
	peer := <-destination.accepted

	// Upload until nothing more goes: the destination's buffers, the proxy's
	// and the client's are full.
	chunk := make([]byte, 1<<16)
	for {
		_ = client.SetWriteDeadline(time.Now().Add(200 * time.Millisecond))
		if _, err := client.Write(chunk); err != nil {
			require.ErrorIs(t, err, os.ErrDeadlineExceeded)
			break
		}
	}
	require.Empty(t, ended, "the relay is still up")
	require.Equal(t, 1, r.Flows())

	require.Equal(t, 1, r.Shed(1))
	waitForEnd(t, ended)
	waitForGoroutines(t, before)

	_, err := dialer.conn.Write([]byte("x"))
	assert.ErrorIs(t, err, net.ErrClosed, "the proxy's socket to the destination is closed")
	_, err = inbound.Write([]byte("x"))
	assert.ErrorIs(t, err, net.ErrClosed, "the proxy's socket to the client is closed")
	expectNoOrderlyEnd(t, peer)
	assert.Zero(t, r.Flows())
}

func TestRefusedFlowClosesItsDestinationWithoutAnErrorLine(t *testing.T) {
	destination := newStalledDestination(t)
	_, inbound := tcpPair(t)
	logger := &errorLogger{ContextLogger: log.NewNOPFactory().Logger()}
	r := New(context.Background(), Limits{}, logger)
	defer r.Close()
	manager := route.NewConnectionManager(logger)
	dialer := &recordingDialer{}
	ctx := context.Background()

	before := runtime.NumGoroutine()
	r.SetAdmitMode(AdmitNone)
	conn := r.RoutedConnection(ctx, inbound, from("203.0.113.1"), nil, nil)
	ended := make(chan error, 1)
	manager.NewConnection(ctx, dialer, conn, destination.metadata(), func(err error) { ended <- err })

	assert.ErrorIs(t, waitForEnd(t, ended), net.ErrClosed, "the inbound is told of an ordinary close")
	waitForGoroutines(t, before)
	_ = dialer.conn.SetWriteDeadline(time.Now().Add(time.Second))
	require.Eventually(t, func() bool {
		_, err := dialer.conn.Write([]byte("x"))
		return errors.Is(err, net.ErrClosed)
	}, 5*time.Second, 10*time.Millisecond, "the destination connection the router opened is closed")
	_, err := inbound.Write([]byte("x"))
	assert.ErrorIs(t, err, net.ErrClosed)
	assert.Empty(t, logger.logged(), "nothing at error level")
	assert.Zero(t, r.Flows())
}

func TestFlowEndedBeforeItsDestinationConnectedIsDropped(t *testing.T) {
	destination := newStalledDestination(t)
	_, inbound := tcpPair(t)
	logger := &errorLogger{ContextLogger: log.NewNOPFactory().Logger()}
	r := New(context.Background(), Limits{}, logger)
	defer r.Close()
	manager := route.NewConnectionManager(logger)
	dialer := &recordingDialer{}
	ctx := context.Background()

	before := runtime.NumGoroutine()
	conn := r.RoutedConnection(ctx, inbound, from("203.0.113.1"), nil, nil)
	require.Equal(t, 1, r.Shed(1), "shed while the router has yet to dial")
	ended := make(chan error, 1)
	manager.NewConnection(ctx, dialer, conn, destination.metadata(), func(err error) { ended <- err })

	assert.ErrorIs(t, waitForEnd(t, ended), net.ErrClosed)
	waitForGoroutines(t, before)
	_, err := dialer.conn.Write([]byte("x"))
	assert.ErrorIs(t, err, net.ErrClosed, "the router closes the destination connection on the failed report")
	lines := logger.logged()
	require.Len(t, lines, 1, "the router logs a failed report at error level")
	assert.Contains(t, lines[0], "report handshake success: admission: flow ended before its destination connected")
}

// reportingConn is an inbound connection that answers its client once the
// router reports the destination connected.
type reportingConn struct {
	stubConn
	reported []net.Conn
}

func (c *reportingConn) ConnHandshakeSuccess(remote net.Conn) error {
	c.reported = append(c.reported, remote)
	return nil
}

// reportingPacketConn is reportingConn's packet counterpart.
type reportingPacketConn struct {
	stubPacketConn
	reported []net.PacketConn
}

func (c *reportingPacketConn) PacketConnHandshakeSuccess(remote net.PacketConn) error {
	c.reported = append(c.reported, remote)
	return nil
}

// stubRemotePacketConn is a destination socket.
type stubRemotePacketConn struct {
	net.PacketConn
	closes atomic.Int32
}

func (c *stubRemotePacketConn) Close() error { c.closes.Add(1); return nil }
func (c *stubRemotePacketConn) closed() bool { return c.closes.Load() > 0 }

func TestDestinationReportIsRecordedAndPassedToTheInbound(t *testing.T) {
	h := newHarness(t, Limits{Enforce: true, MaxFlowsPerDevice: 1, MaxPacketFlowsPerDevice: 1})
	a, src := device("device-a"), from("203.0.113.1")
	ctx := context.Background()

	inbound := &reportingConn{stubConn: stubConn{info: a}}
	conn := h.RoutedConnection(ctx, inbound, src, nil, nil)
	remote := &stubConn{}
	require.NoError(t, N.ReportConnHandshakeSuccess(conn, remote))
	require.Equal(t, []net.Conn{remote}, inbound.reported)

	packetInbound := &reportingPacketConn{stubPacketConn: stubPacketConn{info: a}}
	packetConn := h.RoutedPacketConnection(ctx, packetInbound, src, nil, nil)
	packetRemote := &stubRemotePacketConn{}
	require.NoError(t, N.ReportPacketConnHandshakeSuccess(packetConn, packetRemote))
	require.Equal(t, []net.PacketConn{packetRemote}, packetInbound.reported)
	assert.False(t, remote.closed())
	assert.False(t, packetRemote.closed())

	// Evicting the flows closes both of their sides.
	h.stream(a, src)
	assert.True(t, inbound.closed())
	assert.True(t, remote.closed(), "the evicted stream's destination connection is closed")
	h.packet(a, src)
	assert.True(t, packetInbound.closed())
	assert.True(t, packetRemote.closed(), "the evicted packet flow's destination socket is closed")
}

func TestDestinationReportedForAnEndedOrRefusedFlowIsClosed(t *testing.T) {
	h := newHarness(t, Limits{})
	a, src := device("device-a"), from("203.0.113.1")
	ctx := context.Background()

	// Ended between routing and the destination connecting: the router is
	// given an error for a stream, on which it drops the flow. It drops a
	// packet flow on an error without telling the inbound, so there it is
	// given none and its relay ends on the closed socket.
	inbound := &reportingConn{stubConn: stubConn{info: a}}
	conn := h.RoutedConnection(ctx, inbound, src, nil, nil)
	packetInbound := &reportingPacketConn{stubPacketConn: stubPacketConn{info: a}}
	packetConn := h.RoutedPacketConnection(ctx, packetInbound, src, nil, nil)
	require.Equal(t, 2, h.Shed(2))
	remote, packetRemote := &stubConn{}, &stubRemotePacketConn{}
	assert.ErrorIs(t, N.ReportConnHandshakeSuccess(conn, remote), net.ErrClosed)
	assert.NoError(t, N.ReportPacketConnHandshakeSuccess(packetConn, packetRemote))
	assert.True(t, remote.closed())
	assert.True(t, packetRemote.closed())
	assert.Empty(t, inbound.reported, "the closed client connection is not answered")
	assert.Empty(t, packetInbound.reported)

	// Refused: the destination is closed and the router is given no error,
	// so that it runs its relay to its immediate end instead of logging one.
	h.SetAdmitMode(AdmitNone)
	inbound = &reportingConn{stubConn: stubConn{info: a}}
	conn = h.RoutedConnection(ctx, inbound, src, nil, nil)
	packetInbound = &reportingPacketConn{stubPacketConn: stubPacketConn{info: a}}
	packetConn = h.RoutedPacketConnection(ctx, packetInbound, src, nil, nil)
	require.True(t, inbound.closed())
	remote, packetRemote = &stubConn{}, &stubRemotePacketConn{}
	assert.NoError(t, N.ReportConnHandshakeSuccess(conn, remote))
	assert.NoError(t, N.ReportPacketConnHandshakeSuccess(packetConn, packetRemote))
	assert.True(t, remote.closed())
	assert.True(t, packetRemote.closed())
	assert.Empty(t, inbound.reported)
	assert.Empty(t, packetInbound.reported)
}

// socketConn is an inbound's TCP connection: it carries the client info and
// records how it is closed.
type socketConn struct {
	stubConn
	writes       atomic.Int32
	lingerOnOpen atomic.Bool // SetLinger(0) arrived before the first close
}

func (c *socketConn) Write(b []byte) (int, error) {
	c.writes.Add(1)
	return len(b), nil
}

func (c *socketConn) SetLinger(sec int) error {
	c.lingerOnOpen.Store(sec == 0 && !c.closed())
	return nil
}

// The registry is the last tracker, so the client's connection it gets is
// wrapped by the metrics and datacap trackers. A device over its data cap has
// its writes held by the datacap wrapper's throttle, which only that
// wrapper's own close ends.
func TestEndingAFlowReleasesAWriteHeldByTheDatacapThrottle(t *testing.T) {
	h := newHarness(t, Limits{})
	ctx := context.Background()
	info := device("device-capped")
	socket := &socketConn{stubConn: stubConn{info: info}}

	metricsTracker := metrics.NewTracker(ctx)
	defer metricsTracker.Close()
	counted := metricsTracker.RoutedConnection(ctx, socket, from("203.0.113.1"), nil, nil)
	capped := datacap.NewConn(datacap.ConnConfig{
		Conn:           counted,
		Logger:         log.NewNOPFactory().Logger(),
		ClientInfo:     info,
		Throttler:      datacap.NewThrottler(1), // one byte a second
		ReportInterval: time.Hour,
	})
	conn := h.RoutedConnection(ctx, capped, from("203.0.113.1"), nil, nil)
	require.Equal(t, 1, h.Stats().Devices, "the client info is found through the other trackers' wrappers")

	written := make(chan error, 1)
	go func() {
		_, err := conn.Write(make([]byte, 1<<20))
		written <- err
	}()
	require.Eventually(t, func() bool { return socket.writes.Load() > 0 }, 5*time.Second, time.Millisecond)
	select {
	case err := <-written:
		t.Fatalf("the write was not held by the throttle: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	require.Equal(t, 1, h.Shed(1))
	select {
	case err := <-written:
		assert.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("the held write was not released")
	}
	assert.True(t, socket.closed())
	assert.True(t, socket.lingerOnOpen.Load(), "the socket is found through the wrappers and reset before they close")
}

func TestPeakGaugesKeepWhatASampleMisses(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	r := start(context.Background(), Limits{}, log.NewNOPFactory().Logger(), meterOf(reader))
	defer r.Close()
	ctx := context.Background()

	collect := func() map[string]int64 {
		var rm metricdata.ResourceMetrics
		require.NoError(t, reader.Collect(ctx, &rm))
		got := map[string]int64{}
		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				if g, ok := m.Data.(metricdata.Gauge[int64]); ok && strings.Contains(m.Name, "flows") {
					got[strings.TrimPrefix(m.Name, "proxy.admission.")] = g.DataPoints[0].Value
				}
			}
		}
		return got
	}

	// A burst that is over before the gauges are collected.
	var conns []net.Conn
	for range 5 {
		conns = append(conns, r.RoutedConnection(ctx, &stubConn{info: device("device-a")}, from("203.0.113.1"), nil, nil))
	}
	conns = append(conns, r.RoutedConnection(ctx, &stubConn{}, from("198.51.100.1"), nil, nil))
	for _, conn := range conns[2:] {
		conn.Close()
	}
	want := map[string]int64{
		"flows": 2, "flows.peak": 6,
		"key_flows.max": 2, "key_flows.peak": 5,
		"packet_flows": 0, "unidentified_flows": 0, "address_flows.max": 2, "stalled_flows": 0,
	}
	assert.Equal(t, want, collect())

	// The next interval starts from what is open.
	want["flows.peak"], want["key_flows.peak"] = 2, 2
	assert.Equal(t, want, collect())
}
