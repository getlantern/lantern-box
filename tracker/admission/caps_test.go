package admission

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/netip"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"weak"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/log"
	M "github.com/sagernet/sing/common/metadata"
	"github.com/sagernet/smux"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/getlantern/lantern-box/tracker/clientcontext"
)

func TestSourceCapCountsStreamAndPacketFlowsOfOneSource(t *testing.T) {
	h := newHarness(t, Limits{Enforce: true, MaxFlowsPerSource: 2})
	none := clientcontext.ClientInfo{}

	p1, _ := h.packet(none, from("198.51.100.1"))
	s1, c1 := h.stream(none, from("198.51.100.1"))
	h.activeAt(3, c1)
	// The same address, IPv4-mapped and from another port, is the same source.
	mapped := adapter.InboundContext{Source: M.SocksaddrFrom(netip.MustParseAddr("::ffff:198.51.100.1"), 50000)}
	s2, _ := h.stream(none, mapped)
	assert.True(t, s1.closed(), "the source's stream is closed for a new stream, though its packet flow is idler")
	assert.False(t, p1.closed())
	s3, _ := h.stream(none, mapped)
	assert.True(t, s2.closed())
	assert.False(t, s3.closed())
	assert.EqualValues(t, 2, h.counted("proxy.admission.evictions", "source_cap", true))

	// Flows with no usable source address share one source, as do flows
	// whose client info names no device.
	u1, _ := h.stream(none, adapter.InboundContext{})
	u2, _ := h.packet(clientcontext.ClientInfo{Platform: "ios"}, adapter.InboundContext{})
	u3, _ := h.stream(none, adapter.InboundContext{})
	assert.True(t, u1.closed())
	assert.False(t, u2.closed())
	assert.False(t, u3.closed())

	// Identified flows from the same address are not the source's.
	identified, _ := h.stream(device("device-a"), from("198.51.100.1"))
	assert.False(t, identified.closed())
	assert.False(t, p1.closed())
	assert.Equal(t, Stats{Flows: 5, PacketFlows: 2, Devices: 1, UnidentifiedFlows: 4, Sources: 2, Addresses: 2, MaxFlowsOneKey: 2, MaxFlowsOneAddress: 3}, h.Stats())
}

func TestIPv6SourcesAreHeldByTheir64(t *testing.T) {
	h := newHarness(t, Limits{Enforce: true, MaxFlowsPerSource: 2, MaxFlowsPerAddress: 3})
	none := clientcontext.ClientInfo{}

	// One client choosing addresses within its /64 is one source.
	a1, _ := h.stream(none, from("2001:db8:1:2::1"))
	a2, _ := h.stream(none, from("2001:db8:1:2:ffff:ffff:ffff:9"))
	neighbour, _ := h.stream(none, from("2001:db8:1:3::1"))
	a3, _ := h.stream(none, from("2001:db8:1:2:aaaa::7"))
	assert.True(t, a1.closed(), "the third address of the /64 turns over the source's oldest flow")
	assert.False(t, a2.closed())
	assert.False(t, a3.closed())
	assert.False(t, neighbour.closed(), "another /64 is another source")
	assert.Equal(t, 2, h.Stats().Sources)

	// The address cap holds devices to the same /64.
	d1, _ := h.stream(device("device-1"), from("2001:db8:1:2::2"))
	d2, _ := h.stream(device("device-2"), from("2001:db8:1:2::3"))
	assert.False(t, d1.closed())
	assert.True(t, a2.closed(), "the fourth flow of the /64 turns over its least recently active")
	assert.False(t, d2.closed())
	assert.Equal(t, Stats{Flows: 4, Devices: 2, UnidentifiedFlows: 2, Sources: 2, Addresses: 2, MaxFlowsOneKey: 1, MaxFlowsOneAddress: 3}, h.Stats())
}

func TestAddressCapHoldsAClientThatRotatesDeviceIDs(t *testing.T) {
	h := newHarness(t, Limits{Enforce: true, MaxFlowsPerDevice: 2, MaxFlowsPerAddress: 4})
	abuser := from("203.0.113.66")

	// Another address at the cap is left alone throughout.
	var bystanders []*stubConn
	for i := range 4 {
		c, _ := h.stream(device(fmt.Sprintf("bystander-%d", i)), from("203.0.113.1"))
		bystanders = append(bystanders, c)
	}

	// A packet flow, idle from the start, and a new device ID for every
	// stream: the per-device cap never applies.
	idlePacket, _ := h.packet(device("rotating-packet"), abuser)
	var streams []*stubConn
	for i := range 20 {
		under, conn := h.stream(device(fmt.Sprintf("rotating-%d", i)), abuser)
		h.activeAt(int64(i+1), conn)
		streams = append(streams, under)
	}
	for i, c := range streams {
		assert.Equal(t, i < 17, c.closed(), "stream %d: the address keeps its three most recent", i)
	}
	assert.False(t, idlePacket.closed(), "a stream turns over a stream, though the packet flow is idler")
	assert.EqualValues(t, 17, h.counted("proxy.admission.evictions", "address_cap", true))
	assert.Zero(t, h.counted("proxy.admission.evictions", "device_cap", true))
	assert.Equal(t, Stats{Flows: 8, PacketFlows: 1, Devices: 8, Addresses: 2, MaxFlowsOneKey: 1, MaxFlowsOneAddress: 4}, h.Stats())

	// Dropping the client info does not get past the cap either.
	unidentified, _ := h.stream(clientcontext.ClientInfo{}, abuser)
	assert.False(t, unidentified.closed())
	assert.True(t, streams[17].closed())
	// A packet flow turns over the address's packet flow.
	h.now.Store(30)
	h.packet(clientcontext.ClientInfo{}, abuser)
	assert.True(t, idlePacket.closed())
	assert.False(t, streams[18].closed())
	assert.Equal(t, 4, h.Stats().MaxFlowsOneAddress)

	for i, c := range bystanders {
		assert.False(t, c.closed(), "bystander %d", i)
	}

	// Flows whose source is unknown are not one address.
	var unknown []*stubConn
	for i := range 6 {
		c, _ := h.stream(device(fmt.Sprintf("unknown-source-%d", i)), adapter.InboundContext{})
		unknown = append(unknown, c)
	}
	for i, c := range unknown {
		assert.False(t, c.closed(), "unknown source %d", i)
	}
}

func TestProcessCapTurnsOverTheHeaviestSourceAndAdmitsTheNewcomer(t *testing.T) {
	h := newHarness(t, Limits{Enforce: true, MaxUnidentifiedFlows: 6})
	none := clientcontext.ClientInfo{}

	// Two stock clients with one flow each, idle from the start, and a
	// source holding four flows, all more recently active.
	single1, _ := h.stream(none, from("198.51.100.1"))
	single2, _ := h.packet(none, from("198.51.100.2"))
	var heavy []*stubConn
	for _, activeAt := range []int64{5, 1, 6, 7} {
		under, conn := h.stream(none, from("192.0.2.200"))
		h.activeAt(activeAt, conn)
		heavy = append(heavy, under)
	}
	h.now.Store(10)
	closedOf := func(conns []*stubConn) (closed []bool) {
		for _, c := range conns {
			closed = append(closed, c.closed())
		}
		return closed
	}

	// Each newcomer is admitted at the heavy source's expense, least
	// recently active flow first, until it holds no more than the others.
	var newcomers []*stubConn
	for i, want := range [][]bool{
		{false, true, false, false},
		{true, true, false, false},
		{true, true, true, false},
	} {
		c, _ := h.stream(none, from(fmt.Sprintf("198.51.100.%d", 10+i)))
		newcomers = append(newcomers, c)
		assert.Equal(t, want, closedOf(heavy), "newcomer %d", i)
		assert.False(t, c.closed(), "newcomer %d is admitted", i)
	}
	assert.False(t, single1.closed(), "a source with one flow is spared while another holds many")
	assert.False(t, single2.closed())
	assert.Equal(t, 6, h.Stats().UnidentifiedFlows)

	// Every source now holds one flow: a newcomer still gets in, and the
	// process stays at its cap.
	last, _ := h.stream(none, from("198.51.100.99"))
	assert.False(t, last.closed())
	assert.Equal(t, Stats{Flows: 6, PacketFlows: 1, UnidentifiedFlows: 6, Sources: 6, Addresses: 6, MaxFlowsOneKey: 1, MaxFlowsOneAddress: 1}, h.Stats())

	// Identified flows are not held to the cap on unidentified ones.
	identified, _ := h.stream(device("device-a"), from("198.51.100.1"))
	assert.False(t, identified.closed())
	assert.Equal(t, 6, h.Stats().UnidentifiedFlows)
	assert.EqualValues(t, 4, h.counted("proxy.admission.evictions", "unidentified_cap", true))
	assert.Zero(t, h.counted("proxy.admission.refusals", "unidentified_cap", true))
}

func TestCapLogIsLimitedAcrossKeys(t *testing.T) {
	h := newHarness(t, Limits{MaxFlowsPerDevice: 1})
	logger := &warnLogger{ContextLogger: log.NewNOPFactory().Logger()}
	h.log.logger = logger
	for i := range capLogLines + 5 {
		info := device(fmt.Sprintf("device-%d", i))
		h.stream(info, from("203.0.113.1"))
		h.stream(info, from("203.0.113.1"))
	}
	h.writeLogs()
	require.Len(t, logger.lines, capLogLines)

	h.rollCapLog()
	h.writeLogs()
	require.Len(t, logger.lines, capLogLines+1)
	assert.Contains(t, logger.lines[capLogLines], "5 more")

	h.rollCapLog()
	h.writeLogs()
	assert.Len(t, logger.lines, capLogLines+1, "an interval that dropped nothing has no summary")
}

// Lines wait in a queue to be logged, and one that finds the queue full is
// dropped: the next line that is logged says how many were.
func TestLogLinesBeyondTheQueueAreDroppedAndCounted(t *testing.T) {
	h := newHarness(t, Limits{})
	logger := &warnLogger{ContextLogger: log.NewNOPFactory().Logger()}
	h.log.logger = logger
	for i := range logQueue + 3 {
		h.warn("line ", i)
	}
	h.writeLogs()
	require.Len(t, logger.lines, logQueue)
	assert.Contains(t, logger.lines[0], "line 0 (3 lines were not logged since the last note of this")
	assert.Equal(t, fmt.Sprint("line ", logQueue-1), logger.lines[logQueue-1], "the lines that were queued, in order")

	h.warn("the next line")
	h.writeLogs()
	assert.Equal(t, "the next line", logger.lines[logQueue], "the drops are told of once")
}

// slowCloseConn is a connection whose close waits on a client, as a TLS
// connection's does when the client has stopped reading.
type slowCloseConn struct {
	stubConn
	delay time.Duration
}

func (c *slowCloseConn) Close() error {
	time.Sleep(c.delay)
	return c.stubConn.Close()
}

func TestEndingFlowsDoesNotWaitForTheirClose(t *testing.T) {
	const delay = 500 * time.Millisecond
	r := New(context.Background(), Limits{Enforce: true, MaxFlowsPerDevice: 20}, log.NewNOPFactory().Logger())
	ctx := context.Background()
	var conns []*slowCloseConn
	open := func() {
		c := &slowCloseConn{stubConn: stubConn{info: device("device-a")}, delay: delay}
		conns = append(conns, c)
		r.RoutedConnection(ctx, c, from("203.0.113.1"), nil, nil)
	}
	for range 20 {
		open()
	}

	start := time.Now()
	require.Equal(t, 10, r.Shed(10))
	// One more than the device's cap, and more victims in all than closers.
	for range 2*closerWorkers + 10 {
		open()
	}
	assert.Less(t, time.Since(start), delay/2, "Shed and admission return before a victim's close does")
	assert.Equal(t, 20, r.Flows(), "the flows are out of the registry at once")

	require.NoError(t, r.Close())
	closed := 0
	for _, c := range conns {
		if c.closed() {
			closed++
		}
	}
	assert.Equal(t, len(conns)-20, closed, "Close returns once every flow the registry ended is closed")
}

// tlsLikeConn stands for a TLS connection over a TCP connection: it reaches
// the socket through NetConn, and its close writes to the client first.
type tlsLikeConn struct {
	net.Conn
	closeWrite error
}

func (c *tlsLikeConn) NetConn() net.Conn { return c.Conn }

func (c *tlsLikeConn) Close() error {
	_ = c.Conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	_, c.closeWrite = c.Conn.Write(make([]byte, 64))
	return c.Conn.Close()
}

func TestAbortResetsAFlowsOwnSocket(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	client, err := net.Dial("tcp", listener.Addr().String())
	require.NoError(t, err)
	defer client.Close()
	server, err := listener.Accept()
	require.NoError(t, err)

	// A client that has stopped reading: fill the socket's send queue.
	chunk := make([]byte, 1<<16)
	var queued int64
	for {
		_ = server.SetWriteDeadline(time.Now().Add(100 * time.Millisecond))
		n, err := server.Write(chunk)
		queued += int64(n)
		if err != nil {
			require.ErrorIs(t, err, os.ErrDeadlineExceeded)
			break
		}
	}
	_ = server.SetWriteDeadline(time.Time{})

	flow := &tlsLikeConn{Conn: server}
	start := time.Now()
	abort(upstreamOnly{Conn: flow, upstream: flow})
	assert.Less(t, time.Since(start), time.Second, "the close does not wait on the client")
	assert.ErrorIs(t, flow.closeWrite, net.ErrClosed, "the socket is closed before the layers above write to it")

	// An orderly close would deliver everything queued and then end the
	// stream. A reset drops what the socket still held: the client is short
	// of data and gets no orderly end. Darwin can lose the reset segment of
	// a connection whose receive window is closed, leaving the client to
	// time out instead.
	_ = client.SetReadDeadline(time.Now().Add(time.Second))
	received, err := io.Copy(io.Discard, client)
	if !errors.Is(err, os.ErrDeadlineExceeded) {
		assert.ErrorIs(t, err, syscall.ECONNRESET)
	}
	assert.Less(t, received, queued, "the socket's queued data is dropped")
}

// A flow that is a stream of a multiplexed session is closed as a stream: the
// session's socket carries other flows.
func TestAbortLeavesAMultiplexedSessionOpen(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	clientSocket, err := net.Dial("tcp", listener.Addr().String())
	require.NoError(t, err)
	serverSocket, err := listener.Accept()
	require.NoError(t, err)
	clientSession, err := smux.Client(clientSocket, nil)
	require.NoError(t, err)
	defer clientSession.Close()
	serverSession, err := smux.Server(serverSocket, nil)
	require.NoError(t, err)
	defer serverSession.Close()

	accept := func() (client, server *smux.Stream) {
		client, err := clientSession.OpenStream()
		require.NoError(t, err)
		_, err = client.Write([]byte("open"))
		require.NoError(t, err)
		server, err = serverSession.AcceptStream()
		require.NoError(t, err)
		_, err = io.ReadFull(server, make([]byte, 4))
		require.NoError(t, err)
		return client, server
	}
	victimClient, victim := accept()
	otherClient, other := accept()

	// The router's connection reaches the stream through wrappers.
	abort(upstreamOnly{Conn: victim, upstream: upstreamOnly{Conn: victim, upstream: victim}})

	_ = victimClient.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, err = victimClient.Read(make([]byte, 1))
	assert.ErrorIs(t, err, io.EOF, "the stream is closed")
	assert.False(t, serverSession.IsClosed())
	_, err = otherClient.Write([]byte("still here"))
	require.NoError(t, err)
	got := make([]byte, 10)
	_ = other.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, err = io.ReadFull(other, got)
	require.NoError(t, err, "the session's other stream still carries data")
	assert.Equal(t, "still here", string(got))
}

// countingCloser counts closes of a connection the pool is given.
type countingCloser struct {
	closes atomic.Int32
}

func (c *countingCloser) Close() error { c.closes.Add(1); return nil }

// A client writes its own platform, version and country: what it writes must
// not be able to forge a log line or to make one large.
func TestCapLogQuotesAndBoundsWhatTheClientSent(t *testing.T) {
	h := newHarness(t, Limits{MaxFlowsPerDevice: 1})
	logger := &warnLogger{ContextLogger: log.NewNOPFactory().Logger()}
	h.log.logger = logger
	info := clientcontext.ClientInfo{
		DeviceID:    "device-a",
		Platform:    "android\nERROR admission: forged line",
		Version:     strings.Repeat("9", 10_000),
		CountryCode: "IR\x1b[2J\" is_pro=true",
	}
	h.stream(info, from("203.0.113.1"))
	h.stream(info, from("203.0.113.1"))

	h.writeLogs()
	require.Len(t, logger.lines, 1)
	line := logger.lines[0]
	assert.NotContains(t, line, "\n")
	assert.NotContains(t, line, "\x1b")
	assert.Contains(t, line, `platform="android\nERROR admission: forged "`)
	assert.Contains(t, line, `version="`+strings.Repeat("9", logFieldMax)+`"`)
	assert.Contains(t, line, `country="IR\x1b[2J\" is_pro=true"`)
	assert.True(t, strings.HasSuffix(line, " is_pro=false"), "the registry's own field stays the last one")
	assert.Less(t, len(line), 400)
}

// heldLogger holds whoever logs a warning until it is let go, and tells the
// test when it has one: a log that is slow to take a line.
type heldLogger struct {
	log.ContextLogger
	holding chan struct{}
	letGo   chan struct{}
	written atomic.Int32
	mu      sync.Mutex
	lines   []string
}

func newHeldLogger() *heldLogger {
	return &heldLogger{ContextLogger: log.NewNOPFactory().Logger(), holding: make(chan struct{}), letGo: make(chan struct{})}
}

func (l *heldLogger) Warn(args ...any) {
	l.holding <- struct{}{}
	<-l.letGo
	l.mu.Lock()
	l.lines = append(l.lines, fmt.Sprint(args...))
	l.mu.Unlock()
	l.written.Add(1)
}

// logged returns the lines the logger has been let go of.
func (l *heldLogger) logged() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.lines...)
}

// letAllGo has the logger let go of the line it holds, if it holds one, and
// hold none from now on, until the test is over.
func (l *heldLogger) letAllGo(t *testing.T) {
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			select {
			case <-l.holding:
			case l.letGo <- struct{}{}:
			case <-stop:
				return
			}
		}
	}()
	t.Cleanup(func() {
		close(stop)
		<-stopped
	})
}

// held waits for the logger to be given a line, which it then holds, and
// fails the test if none comes.
func (l *heldLogger) held(t *testing.T) {
	t.Helper()
	select {
	case <-l.holding:
	case <-time.After(5 * time.Second):
		t.Fatal("no line has come to the logger")
	}
}

// writeHeld has the lines that are queued written to logger, which holds
// each of them, lets them go, and returns how many there were.
func (h *harness) writeHeld(logger *heldLogger) int {
	written := make(chan struct{})
	go func() {
		h.log.writeQueued()
		close(written)
	}()
	for {
		select {
		case <-logger.holding:
			logger.letGo <- struct{}{}
		case <-written:
			return int(logger.written.Load())
		case <-time.After(5 * time.Second):
			h.t.Fatal("the queued lines are not written")
		}
	}
}

// returns fails the test if call has not returned after a few seconds, and
// waits for it no longer.
func returns(t *testing.T, call func()) {
	t.Helper()
	returned := make(chan struct{})
	go func() {
		call()
		close(returned)
	}()
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("the call waits")
	}
}

// heldClose is a client's connection whose close waits until the test lets
// it go, and tells the test when it has begun. The harness closes a flow on
// the goroutine that ended it, so it holds an admission where that admission
// closes the flow it ended.
type heldClose struct {
	*stubConn
	holding chan struct{}
	letGo   chan struct{}
}

func (c *heldClose) Close() error {
	_ = c.stubConn.Close()
	c.holding <- struct{}{}
	<-c.letGo
	return nil
}

// A flow is in the registry's counts from before anything can end it: one
// ended in the middle of its admission must not be taken out of counts it
// was never in, which would leave the ladder a number of open flows that is
// too low, or below zero.
func TestFlowIsCountedBeforeItCanBeEnded(t *testing.T) {
	for name, key := range map[string]struct {
		info   clientcontext.ClientInfo
		limits Limits
	}{
		"device": {device("device-a"), Limits{Enforce: true, MaxFlowsPerDevice: 1}},
		"source": {clientcontext.ClientInfo{}, Limits{Enforce: true, MaxFlowsPerSource: 1}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, key.limits)
			src := from("203.0.113.1")
			first := &heldClose{stubConn: &stubConn{info: key.info}, holding: make(chan struct{}), letGo: make(chan struct{})}
			h.RoutedConnection(context.Background(), first, src, nil, nil)

			// The second flow ends the first at the cap, is listed, and is
			// held up before its admission is over.
			admitted := make(chan *stubConn, 1)
			go func() {
				second, _ := h.stream(key.info, src)
				admitted <- second
			}()
			<-first.holding
			require.True(t, first.closed())
			assert.Equal(t, 1, h.Flows(), "the flow that is listed is counted")
			unidentified := 0
			if key.info == (clientcontext.ClientInfo{}) {
				unidentified = 1
			}
			assert.Equal(t, unidentified, h.Stats().UnidentifiedFlows)

			// A third flow ends the second, which is still in its admission.
			third, _ := h.stream(key.info, src)
			assert.False(t, third.closed())
			assert.Equal(t, 1, h.Flows(), "one flow is open: the third")
			assert.Equal(t, unidentified, h.Stats().UnidentifiedFlows)

			first.letGo <- struct{}{}
			assert.True(t, (<-admitted).closed())
			assert.Equal(t, 1, h.Flows())
			assert.Equal(t, 1, h.Stats().MaxFlowsOneKey)
		})
	}
}

// The ladder samples the number of open flows while flows are admitted and
// ended at their caps. However those interleave, no count is ever below zero.
func TestCountsAreNeverNegativeWhileFlowsAreAdmittedAndEnded(t *testing.T) {
	h := newHarness(t, Limits{Enforce: true, MaxFlowsPerDevice: 1, MaxPacketFlowsPerDevice: 1, MaxFlowsPerSource: 1, MaxFlowsPerAddress: 2, MaxUnidentifiedFlows: 2})
	none := clientcontext.ClientInfo{}
	var (
		admitting sync.WaitGroup
		lowest    atomic.Int64
		done      atomic.Bool
		sampled   = make(chan struct{})
	)
	go func() {
		defer close(sampled)
		for !done.Load() {
			stats := h.Stats()
			for _, count := range []int{h.Flows(), stats.Flows, stats.PacketFlows, stats.UnidentifiedFlows, stats.Devices, stats.Sources, stats.Addresses} {
				if int64(count) < lowest.Load() {
					lowest.Store(int64(count))
				}
			}
		}
	}()
	for worker := range 8 {
		admitting.Go(func() {
			for i := range 3000 {
				src := from(fmt.Sprintf("203.0.113.%d", (worker+i)%3))
				switch i % 4 {
				case 0:
					h.stream(device(fmt.Sprintf("device-%d", i%2)), src)
				case 1:
					h.packet(device(fmt.Sprintf("device-%d", i%2)), src)
				case 2:
					h.stream(none, src)
				default:
					_, conn := h.packet(none, src)
					conn.Close()
				}
			}
		})
	}
	admitting.Wait()
	done.Store(true)
	<-sampled
	assert.Zero(t, lowest.Load(), "the lowest count seen")
}

// However many unidentified flows arrive at once, each one that takes the
// process past its cap has one flow ended, and no more: the process is left
// at its cap, with as many flows ended as arrived over it.
func TestConcurrentNewcomersAtTheProcessCapEndOneFlowEach(t *testing.T) {
	const (
		limit     = 10
		open      = 9
		newcomers = 8
	)
	none := clientcontext.ClientInfo{}
	ctx := context.Background()
	for round := range 300 {
		r := unmetered(Limits{Enforce: true, MaxUnidentifiedFlows: limit})
		// One source holds the flows there are, so that it is the one the
		// cap takes from.
		var old []*stubConn
		for range open {
			under := &stubConn{}
			r.RoutedConnection(ctx, under, from("198.51.100.1"), nil, nil)
			old = append(old, under)
		}
		arrived := make([]*stubConn, newcomers)
		var (
			start     = make(chan struct{})
			admitting sync.WaitGroup
		)
		for i := range arrived {
			arrived[i] = &stubConn{info: none}
			admitting.Go(func() {
				<-start
				r.RoutedConnection(ctx, arrived[i], from(fmt.Sprintf("203.0.113.%d", i+1)), nil, nil)
			})
		}
		close(start)
		admitting.Wait()

		require.Equal(t, open+newcomers-limit, closedCount(old), "round %d: one flow ended for each flow over the cap", round)
		require.Zero(t, closedCount(arrived), "round %d", round)
		stats := r.Stats()
		require.Equal(t, limit, stats.UnidentifiedFlows, "round %d", round)
		require.Equal(t, limit, stats.Flows, "round %d", round)
		require.Equal(t, 1+newcomers, stats.Sources, "round %d", round)
	}
}

// A flow that is closing is claimed first and taken out of the count after.
// Between the two it is counted, listed with its source, and no flow a cap
// can end. A process at its cap with such flows only has none to end for a
// new flow, and refuses it: the cap holds for what is counted.
func TestProcessCapWithNoFlowToEndRefusesTheNewFlow(t *testing.T) {
	const limit = 2
	for name, enforce := range map[string]bool{"enforced": true, "not enforced": false} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, Limits{Enforce: enforce, MaxUnidentifiedFlows: limit})
			none := clientcontext.ClientInfo{}
			// The source with the most flows has both of its flows closing.
			var closing []*flow
			for range limit {
				_, conn := h.stream(none, from("198.51.100.1"))
				f := &conn.(*flowConn).flow
				require.True(t, f.claimed.CompareAndSwap(false, true))
				closing = append(closing, f)
			}

			arrived := make([]*stubConn, 3)
			var (
				start     = make(chan struct{})
				admitting sync.WaitGroup
			)
			for i := range arrived {
				arrived[i] = &stubConn{info: none}
				admitting.Go(func() {
					<-start
					h.RoutedConnection(context.Background(), arrived[i], from(fmt.Sprintf("203.0.113.%d", i+1)), nil, nil)
				})
			}
			close(start)
			admitting.Wait()
			// The closes finish.
			for _, f := range closing {
				h.unlink(f)
			}

			refused := closedCount(arrived)
			stats := h.Stats()
			assert.Equal(t, len(arrived)-refused, stats.UnidentifiedFlows)
			assert.EqualValues(t, refused, h.counted("proxy.admission.refusals", "unidentified_cap", true))
			assert.Zero(t, h.counted("proxy.admission.evictions", "unidentified_cap", true), "no newcomer was ended for another")
			if !enforce {
				// The first would have been refused. It stays, and is the
				// flow the next would have ended, as that one is for the
				// last.
				assert.Zero(t, refused)
				assert.EqualValues(t, 1, h.counted("proxy.admission.refusals", "unidentified_cap", false))
				assert.EqualValues(t, len(arrived)-1, h.counted("proxy.admission.evictions", "unidentified_cap", false))
				return
			}
			assert.LessOrEqual(t, stats.UnidentifiedFlows, limit)
			assert.Equal(t, len(arrived), refused, "each found the process over its cap, with the closing flows still counted")
		})
	}
}

// The source that holds the most can have all of its flows closing, and so
// none to end. The cap then ends a flow of another source, and refuses the
// new flow only if there is none anywhere.
func TestProcessCapEndsAFlowOfALighterSourceWhenTheHeaviestHasNone(t *testing.T) {
	h := newHarness(t, Limits{Enforce: true, MaxUnidentifiedFlows: 3})
	none := clientcontext.ClientInfo{}
	var closing []*flow
	for range 2 {
		_, conn := h.stream(none, from("198.51.100.1"))
		f := &conn.(*flowConn).flow
		require.True(t, f.claimed.CompareAndSwap(false, true))
		closing = append(closing, f)
	}
	lighter, _ := h.stream(none, from("198.51.100.2"))

	newcomer, _ := h.stream(none, from("203.0.113.1"))
	assert.True(t, lighter.closed())
	assert.False(t, newcomer.closed())
	assert.EqualValues(t, 1, h.counted("proxy.admission.evictions", "unidentified_cap", true))
	assert.Zero(t, h.counted("proxy.admission.refusals", "unidentified_cap", true))
	for _, f := range closing {
		h.unlink(f)
	}
	assert.Equal(t, 1, h.Stats().UnidentifiedFlows)
}

// Looking at what the process's cap would do, with the limits not enforced,
// changes nothing that is done: a source's idle flow is still found, and
// given up for the source's new flow, where the mode asks for that.
func TestObservingTheProcessCapLeavesWhatIsDoneAlone(t *testing.T) {
	// Of a source holding more flows than this, half are looked at each
	// time, the next half the time after.
	const held = 2*scanLimit - 1
	h := newHarness(t, Limits{MaxUnidentifiedFlows: held})
	none, src := clientcontext.ClientInfo{}, from("198.51.100.1")
	// The idle flow is in the half that is looked at next.
	idle := h.openAt(none, src, 0)
	for range held - 1 {
		h.openAt(none, src, 1000)
	}
	h.SetAdmitMode(AdmitNone)

	newcomer, _ := h.stream(none, src)
	assert.True(t, idle.closed(), "the source's idle flow gave way")
	assert.False(t, newcomer.closed())
	assert.Zero(t, h.counted("proxy.admission.refusals", "admission_closed", true))
	assert.EqualValues(t, 1, h.counted("proxy.admission.evictions", "unidentified_cap", false), "and the cap was seen to be passed")
}

// Sources that hold about as many flows take their turns in giving one up.
// Looking at what the process's cap would do takes no turn: the source it
// looked at is the one the next flow is taken from.
func TestObservingTheProcessCapLeavesTheSourcesTurnsAlone(t *testing.T) {
	limits := Limits{MaxUnidentifiedFlows: 4}
	h := newHarness(t, limits)
	none := clientcontext.ClientInfo{}
	// Two sources hold the most, two flows each. The first is next.
	var first, second []*stubConn
	for range 2 {
		under, _ := h.stream(none, from("198.51.100.1"))
		first = append(first, under)
	}
	for range 2 {
		under, _ := h.stream(none, from("198.51.100.2"))
		second = append(second, under)
	}

	// A flow that takes the process past its cap, which is not enforced.
	h.stream(none, from("203.0.113.1"))
	require.EqualValues(t, 1, h.counted("proxy.admission.evictions", "unidentified_cap", false))

	// The next one does with the cap enforced.
	limits.Enforce = true
	h.SetLimits(limits)
	h.stream(none, from("203.0.113.2"))
	assert.Equal(t, 1, closedCount(first), "a flow of the source that was next")
	assert.Zero(t, closedCount(second))
}

// A cap that is reached is logged, and a log can be slow to take a line.
// No admission waits for it: the flows the caps ended are handed to the
// closers, which the harness has close them at once, and the new flow is
// returned to the router, with the line still to be written.
func TestFlowsEndedAtTwoCapsDoNotWaitForTheLog(t *testing.T) {
	h := newHarness(t, Limits{Enforce: true, MaxFlowsPerAddress: 1, MaxUnidentifiedFlows: 1})
	logger := newHeldLogger()
	h.log.logger = logger
	none := clientcontext.ClientInfo{}
	atAddress, _ := h.stream(device("device-a"), from("203.0.113.1"))
	inProcess, _ := h.stream(none, from("198.51.100.7"))

	// An unidentified flow at the first one's address is past both caps.
	var newcomer *stubConn
	returns(t, func() { newcomer, _ = h.stream(none, from("203.0.113.1")) })
	assert.True(t, atAddress.closed(), "the flow the address's cap ended")
	assert.True(t, inProcess.closed(), "the flow the process's cap ended")
	assert.False(t, newcomer.closed())
	assert.Equal(t, 1, h.Flows())
	assert.Zero(t, logger.written.Load())

	assert.Equal(t, 1, h.writeHeld(logger), "the address's cap is logged when the log takes the line")
}

// A new flow that the process's cap refuses is out of the registry, and is
// given back to the router as refused, and closed, without waiting for the
// line that another cap logs in the same admission.
func TestRefusedFlowDoesNotWaitForTheLog(t *testing.T) {
	h := newHarness(t, Limits{Enforce: true, MaxFlowsPerAddress: 1, MaxUnidentifiedFlows: 2})
	logger := newHeldLogger()
	h.log.logger = logger
	none := clientcontext.ClientInfo{}
	// The process is at its cap with flows that are closing, so it has none
	// to end for a new one.
	var closing []*flow
	for _, src := range []string{"198.51.100.1", "198.51.100.2"} {
		_, conn := h.stream(none, from(src))
		f := &conn.(*flowConn).flow
		require.True(t, f.claimed.CompareAndSwap(false, true))
		closing = append(closing, f)
	}
	atAddress, _ := h.stream(device("device-a"), from("203.0.113.1"))

	// An unidentified flow at that address has the address's cap end the
	// flow there, which is logged, and is refused by the process's cap.
	var newcomer *stubConn
	returns(t, func() { newcomer, _ = h.stream(none, from("203.0.113.1")) })
	assert.True(t, atAddress.closed())
	assert.True(t, newcomer.closed(), "refused, and closed")
	assert.EqualValues(t, 1, h.counted("proxy.admission.refusals", "unidentified_cap", true))
	assert.Equal(t, 2, h.Flows(), "the two that are closing")
	assert.Zero(t, logger.written.Load())

	assert.Equal(t, 1, h.writeHeld(logger))
	for _, f := range closing {
		h.unlink(f)
	}
	assert.Zero(t, h.Flows())
}

// Unidentified flows are admitted one at a time while the process has a cap
// for them. A source at its cap is logged, and no flow of another source
// waits for that line, nor does the source's own.
func TestCapLogDoesNotHoldUpOtherSources(t *testing.T) {
	h := newHarness(t, Limits{Enforce: true, MaxFlowsPerSource: 1, MaxUnidentifiedFlows: 100})
	logger := newHeldLogger()
	h.log.logger = logger
	none := clientcontext.ClientInfo{}
	h.stream(none, from("203.0.113.1"))
	returns(t, func() { h.stream(none, from("203.0.113.1")) })

	var other *stubConn
	returns(t, func() { other, _ = h.stream(none, from("198.51.100.7")) })
	assert.False(t, other.closed())
	assert.Equal(t, 2, h.Stats().UnidentifiedFlows)
	assert.Zero(t, logger.written.Load())

	assert.Equal(t, 1, h.writeHeld(logger))
}

// A logger that does not return holds up the goroutine that logs, and
// nothing else: the registry goes on, and stops when it is told to.
func TestRegistryStopsWhileTheLogIsHeld(t *testing.T) {
	logger := newHeldLogger()
	r := New(context.Background(), Limits{Enforce: true, MaxFlowsPerDevice: 1}, logger)
	ctx, src := context.Background(), from("203.0.113.1")
	first := &stubConn{info: device("device-a")}
	r.RoutedConnection(ctx, first, src, nil, nil)
	returns(t, func() { r.RoutedConnection(ctx, &stubConn{info: device("device-a")}, src, nil, nil) })
	// The line is with the logger, which keeps it.
	logger.held(t)
	require.Equal(t, 1, r.Flows())

	var err error
	returns(t, func() { err = r.Close() })
	require.NoError(t, err)
	assert.True(t, first.closed(), "the flow the cap ended was closed")
	logger.letGo <- struct{}{}
}

// The lines still to be logged when the registry is closed are logged after
// it, each once and in their order, by the goroutine that was logging.
func TestLinesQueuedAtShutdownAreLoggedAfterIt(t *testing.T) {
	logger := newHeldLogger()
	r := New(context.Background(), Limits{}, logger)
	r.warn("first")
	logger.held(t)
	r.warn("second")
	r.warn("third")

	var err error
	returns(t, func() { err = r.Close() })
	require.NoError(t, err)
	require.Empty(t, logger.logged())

	logger.letAllGo(t)
	require.Eventually(t, func() bool { return len(logger.logged()) >= 3 }, 5*time.Second, time.Millisecond)
	assert.Never(t, func() bool { return len(logger.logged()) != 3 }, 50*time.Millisecond, 5*time.Millisecond, "each line once")
	assert.Equal(t, []string{"first", "second", "third"}, logger.logged())
}

// A registry that stops with flows its closers have not closed says so in
// the log, and does not wait for the log to take the line.
func TestCloseDoesNotWaitToLogWhatItLeftUnclosed(t *testing.T) {
	logger := newHeldLogger()
	r := New(context.Background(), Limits{}, logger)
	r.closers.mu.Lock()
	r.closers.drain = 50 * time.Millisecond
	r.closers.mu.Unlock()
	release := blockWorkers(&r.closers)
	defer release()

	var err error
	returns(t, func() { err = r.Close() })
	require.NoError(t, err)
	logger.held(t)
	require.Empty(t, logger.logged())
	logger.letAllGo(t)
	require.Eventually(t, func() bool { return len(logger.logged()) == 1 }, 5*time.Second, time.Millisecond)
	assert.Contains(t, logger.logged()[0], "still to be closed")
}

// The clock tells once a minute of the cap lines it did not log, and does
// not wait for the log to take that line either: it is the clock that ends
// stalled and idle flows.
func TestCapLogSummaryDoesNotWaitForTheLog(t *testing.T) {
	h := newHarness(t, Limits{MaxFlowsPerDevice: 1})
	logger := newHeldLogger()
	h.log.logger = logger
	for i := range capLogLines + 1 {
		info := device(fmt.Sprintf("device-%d", i))
		h.stream(info, from("203.0.113.1"))
		h.stream(info, from("203.0.113.1"))
	}

	returns(t, h.rollCapLog)
	require.Zero(t, logger.written.Load())
	require.Equal(t, capLogLines+1, h.writeHeld(logger))
	assert.Contains(t, logger.logged()[capLogLines], "1 more")
}

// failingMeter is a meter that fails to create a gauge, or to register a
// callback, with the error it has for that.
type failingMeter struct {
	noop.Meter
	gauge, callback error
}

func (m failingMeter) Int64ObservableGauge(name string, options ...metric.Int64ObservableGaugeOption) (metric.Int64ObservableGauge, error) {
	if m.gauge != nil {
		return nil, m.gauge
	}
	return m.Meter.Int64ObservableGauge(name, options...)
}

func (m failingMeter) RegisterCallback(f metric.Callback, instruments ...metric.Observable) (metric.Registration, error) {
	if m.callback != nil {
		return nil, m.callback
	}
	return m.Meter.RegisterCallback(f, instruments...)
}

// A registry whose gauges cannot be set up says so in the log and runs
// without them. It does not wait for the log to take those lines, not to
// start and not to stop.
func TestGaugeFailuresDoNotWaitForTheLog(t *testing.T) {
	for name, meter := range map[string]failingMeter{
		"creating a gauge":       {gauge: errors.New("no gauge to be had")},
		"registering a callback": {callback: errors.New("no callback to be had")},
	} {
		t.Run(name, func(t *testing.T) {
			logger := newHeldLogger()

			var r *Registry
			returns(t, func() { r = start(context.Background(), Limits{}, logger, meter) })
			logger.held(t)
			var err error
			returns(t, func() { err = r.Close() })
			require.NoError(t, err)
			require.Empty(t, logger.logged())

			logger.letAllGo(t)
			require.Eventually(t, func() bool { return len(logger.logged()) > 0 }, 5*time.Second, time.Millisecond)
			assert.Contains(t, logger.logged()[0], "to be had")
		})
	}
}

// A logger that keeps a line keeps the goroutine that logs, for as long as
// it likes. That goroutine holds the lines and the logger and nothing of the
// registry, which is the collector's once it is closed and let go of.
func TestHeldLogDoesNotKeepAClosedRegistry(t *testing.T) {
	logger := newHeldLogger()
	r := start(context.Background(), Limits{}, logger, noop.Meter{})
	r.warn("a line the logger keeps")
	logger.held(t)
	require.NoError(t, r.Close())

	registry := weak.Make(r)
	r = nil
	collected := false
	for range 10 {
		runtime.GC()
		if collected = registry.Value() == nil; collected {
			break
		}
	}
	assert.True(t, collected, "the registry is still reachable, with its logger holding a line")
	logger.letAllGo(t)
}

// Flows that arrive in pairs, two from each source at once, are each held to
// the process's cap by their own admission: none is let in for a flow that
// another one ended, whether other flows are closing meanwhile or not.
func TestPairedArrivalsLeaveTheProcessAtItsCap(t *testing.T) {
	const (
		limit   = 2
		sources = 3
	)
	none := clientcontext.ClientInfo{}
	// arrive admits two flows from each source at once, running meanwhile
	// in a goroutine of its own, and returns their connections.
	arrive := func(h *harness, meanwhile func()) []*stubConn {
		arrived := make([]*stubConn, 2*sources)
		var (
			start     = make(chan struct{})
			admitting sync.WaitGroup
		)
		for i := range arrived {
			arrived[i] = &stubConn{info: none}
			admitting.Go(func() {
				<-start
				h.RoutedConnection(context.Background(), arrived[i], from(fmt.Sprintf("203.0.113.%d", i/2+1)), nil, nil)
			})
		}
		admitting.Go(func() {
			<-start
			meanwhile()
		})
		close(start)
		admitting.Wait()
		return arrived
	}
	// closing opens as many flows as the cap allows, from one source, and
	// claims them as their closes would.
	closing := func(h *harness) (flows []*flow) {
		for range limit {
			_, conn := h.stream(none, from("198.51.100.1"))
			f := &conn.(*flowConn).flow
			require.True(t, f.claimed.CompareAndSwap(false, true))
			flows = append(flows, f)
		}
		return flows
	}

	t.Run("nothing closing", func(t *testing.T) {
		for round := range 100 {
			h := newHarness(t, Limits{Enforce: true, MaxUnidentifiedFlows: limit})
			arrived := arrive(h, func() {})
			require.Equal(t, limit, h.Stats().UnidentifiedFlows, "round %d", round)
			require.Equal(t, len(arrived)-limit, closedCount(arrived), "round %d", round)
			require.EqualValues(t, len(arrived)-limit, h.counted("proxy.admission.evictions", "unidentified_cap", true), "round %d: one flow ended for each over the cap", round)
			require.Zero(t, h.counted("proxy.admission.refusals", "unidentified_cap", true), "round %d", round)
		}
	})
	t.Run("closes pending", func(t *testing.T) {
		for round := range 100 {
			h := newHarness(t, Limits{Enforce: true, MaxUnidentifiedFlows: limit})
			flows := closing(h)
			arrived := arrive(h, func() {})
			require.Equal(t, limit, h.Stats().UnidentifiedFlows, "round %d: the closing flows, still counted", round)
			require.Equal(t, len(arrived), closedCount(arrived), "round %d", round)
			require.EqualValues(t, len(arrived), h.counted("proxy.admission.refusals", "unidentified_cap", true), "round %d", round)
			for _, f := range flows {
				h.unlink(f)
			}
			require.Zero(t, h.Stats().UnidentifiedFlows, "round %d", round)
		}
	})
	t.Run("closes finishing meanwhile", func(t *testing.T) {
		for round := range 100 {
			h := newHarness(t, Limits{Enforce: true, MaxUnidentifiedFlows: limit})
			flows := closing(h)
			arrived := arrive(h, func() {
				for _, f := range flows {
					h.unlink(f)
				}
			})
			open := h.Stats().UnidentifiedFlows
			require.LessOrEqual(t, open, limit, "round %d", round)
			require.Equal(t, len(arrived)-open, closedCount(arrived), "round %d", round)
			gone := h.counted("proxy.admission.refusals", "unidentified_cap", true) + h.counted("proxy.admission.evictions", "unidentified_cap", true)
			require.EqualValues(t, len(arrived)-open, gone, "round %d: each flow that is gone was refused or ended, once", round)
		}
	})
}

// A flow that gives way for a new one makes room for it only if its own
// admission was over: one that is still being admitted, however long ago it
// was listed, is a flow nothing has given way for.
func TestOwnExchangeDoesNotCountAFlowStillInItsAdmission(t *testing.T) {
	h := newHarness(t, Limits{Enforce: true, MaxFlowsPerAddress: 2})
	a, src := device("device-a"), from("203.0.113.1")
	other := &heldClose{stubConn: &stubConn{info: device("device-b")}, holding: make(chan struct{}), letGo: make(chan struct{})}
	h.RoutedConnection(context.Background(), other, src, nil, nil)
	h.now.Store(100)
	first, firstConn := h.stream(a, src)

	// The device's second flow is listed and then held up: the address's
	// cap ends another device's flow for it, whose close waits.
	admitted := make(chan *stubConn, 1)
	go func() {
		second, _ := h.stream(a, src)
		admitted <- second
	}()
	<-other.holding

	// Six seconds on the first flow is in use, the second looks idle, and
	// no new flows are admitted but in exchange for a client's own. No cap
	// stands in the way of that exchange.
	h.SetLimits(Limits{Enforce: true})
	h.activeAt(106, firstConn)
	h.SetAdmitMode(AdmitNone)
	third, _ := h.stream(a, src)
	assert.True(t, third.closed(), "refused: the device has no settled flow to give")
	assert.EqualValues(t, 1, h.counted("proxy.admission.refusals", "admission_closed", true))

	other.letGo <- struct{}{}
	assert.True(t, (<-admitted).closed(), "the flow that was chosen is ended all the same")
	assert.False(t, first.closed())
	assert.Equal(t, 1, h.Flows(), "the device holds what it held: one flow")
}

// A timeout is in seconds and the registry's clock in ticks. Whatever is
// accepted must mean what it says.
func TestValidateHoldsTheTimeoutsToADay(t *testing.T) {
	require.NoError(t, Limits{IdleTimeoutSeconds: 86400, StallTimeoutSeconds: 86400}.Validate())
	for _, seconds := range []int{86401, 1 << 40, math.MaxInt} {
		assert.Error(t, Limits{IdleTimeoutSeconds: seconds}.Validate(), "idle_timeout_s %d", seconds)
		assert.Error(t, Limits{StallTimeoutSeconds: seconds}.Validate(), "stall_timeout_s %d", seconds)
	}

	// The longest timeouts are a day, to the tick.
	h := newHarness(t, Limits{Enforce: true, IdleTimeoutSeconds: 86400, StallTimeoutSeconds: 86400})
	idle := h.openAt(device("device-idle"), from("203.0.113.1"), 0)
	stalled := h.openStalled(device("device-stalled"), "203.0.113.1", 0)
	h.now.Store(86399)
	h.sweepAll()
	assert.Equal(t, []bool{false, false}, closedOf(idle, stalled))
	h.now.Store(86400)
	h.sweepAll()
	assert.Equal(t, []bool{true, true}, closedOf(idle, stalled))
}

// The peak of one key's flows is of flows the key held at once. A flow a cap
// ended for the new one was not held with it.
func TestKeyPeakDoesNotCountAFlowALaterCapEnded(t *testing.T) {
	// The address's cap ends the device's other flow.
	h := newHarness(t, Limits{Enforce: true, MaxFlowsPerAddress: 1})
	first, _ := h.stream(device("device-a"), from("203.0.113.1"))
	second, _ := h.stream(device("device-a"), from("203.0.113.1"))
	require.Equal(t, []bool{true, false}, closedOf(first, second))
	assert.EqualValues(t, 1, h.peakKeyFlows.Load())
	assert.EqualValues(t, 1, h.peakFlows.Load())

	// The process's cap ends the source's other flow.
	h = newHarness(t, Limits{Enforce: true, MaxUnidentifiedFlows: 1})
	none := clientcontext.ClientInfo{}
	first, _ = h.stream(none, from("198.51.100.1"))
	second, _ = h.stream(none, from("198.51.100.1"))
	require.Equal(t, []bool{true, false}, closedOf(first, second))
	assert.EqualValues(t, 1, h.peakKeyFlows.Load())

	// A flow of another device at the address is not one of the new flow's
	// device.
	h = newHarness(t, Limits{Enforce: true, MaxFlowsPerAddress: 2})
	_, mine := h.stream(device("device-a"), from("203.0.113.1"))
	other, _ := h.stream(device("device-b"), from("203.0.113.1"))
	h.activeAt(5, mine)
	h.stream(device("device-a"), from("203.0.113.1"))
	require.True(t, other.closed())
	assert.EqualValues(t, 2, h.peakKeyFlows.Load(), "the device does hold two")
}

// blockWorkers has every worker of p wait in a close until the returned
// function is called.
func blockWorkers(p *closerPool) (release func()) {
	hold := make(chan struct{})
	started := make(chan struct{})
	for range closerWorkers {
		p.close(orphan{closerFunc(func() error { started <- struct{}{}; <-hold; return nil })})
	}
	for range closerWorkers {
		<-started
	}
	return func() { close(hold) }
}

func TestCloserPoolNeverClosesOnTheCallerWhileItRuns(t *testing.T) {
	var stopped closerPool
	c := &countingCloser{}
	stopped.close(orphan{c})
	assert.EqualValues(t, 1, c.closes.Load(), "a pool with no workers closes on the caller's goroutine")

	// Every worker held up by a close that does not return: whatever is
	// handed over next waits, however much it is.
	var p closerPool
	p.start()
	release := blockWorkers(&p)
	const waiting = 100_000
	queued := &countingCloser{}
	for range waiting {
		p.close(orphan{queued})
	}
	assert.Zero(t, queued.closes.Load())

	release()
	p.stop()
	assert.EqualValues(t, waiting, queued.closes.Load(), "stopping the pool closes what is queued")
	p.stop()
	after := &countingCloser{}
	p.close(orphan{after})
	assert.EqualValues(t, 1, after.closes.Load())
}

// Under steady eviction the queue is seldom empty. Its memory must follow
// what waits in it, not what has passed through it.
func TestCloserQueueStaysSmallUnderASteadyBacklog(t *testing.T) {
	// No workers: the test takes the entries off itself.
	p := closerPool{running: true}
	p.ready.L = &p.mu
	c := orphan{&countingCloser{}}
	const backlog = 100
	for range backlog {
		p.close(c)
	}
	largest := 0
	for range 1_000_000 {
		p.close(c)
		p.mu.Lock()
		p.pop()
		largest = max(largest, cap(p.queue))
		waiting := len(p.queue) - p.next
		p.mu.Unlock()
		require.Equal(t, backlog, waiting)
	}
	assert.LessOrEqual(t, largest, 2*closerQueueKeep, "after a million entries with a hundred waiting")

	// A burst is let go of once the backlog is small again.
	for range 200_000 {
		p.close(c)
	}
	p.mu.Lock()
	for len(p.queue)-p.next > backlog {
		p.pop()
	}
	assert.LessOrEqual(t, cap(p.queue), 2*closerQueueKeep)
	assert.Equal(t, backlog, len(p.queue)-p.next)
	p.mu.Unlock()
}

// A reload or a shutdown must not wait for closes that do not return.
func TestStoppingTheClosersDoesNotWaitForBlockedCloses(t *testing.T) {
	p := closerPool{drain: 50 * time.Millisecond}
	p.start()
	release := blockWorkers(&p)
	queued := &countingCloser{}
	for range 10 {
		p.close(orphan{queued})
	}

	stopped := make(chan int, 1)
	go func() { stopped <- p.stop() }()
	select {
	case left := <-stopped:
		assert.Equal(t, closerWorkers+10, left, "the closes that have not returned and those still waiting for a worker")
	case <-time.After(10 * time.Second):
		t.Fatal("stop is waiting for the blocked closes")
	}
	assert.Zero(t, queued.closes.Load())

	// The closes are not lost: they go on once the workers come free.
	release()
	require.Eventually(t, func() bool { return queued.closes.Load() == 10 }, 5*time.Second, time.Millisecond)
	p.workers.Wait()
}

// poolState returns how many workers p has and how many closes are pending.
func poolState(p *closerPool) (live, pending int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.live, len(p.queue) - p.next + p.closing
}

// With every worker in a close that does not return, what is ended next
// would wait behind them for good, its connections open. More workers are
// started once a close has waited two clock ticks, and end when the queue is
// empty.
func TestMoreClosersStartForClosesThatWaitAndEndWithTheQueue(t *testing.T) {
	var p closerPool
	p.start()
	release := blockWorkers(&p)
	const waiting = 5000
	queued := &countingCloser{}
	for range waiting {
		p.close(orphan{queued})
	}

	// A queue that is long is not one that waits: a burst is left to the
	// workers there are.
	p.check()
	live, pending := poolState(&p)
	assert.Equal(t, closerWorkers, live)
	assert.Equal(t, closerWorkers+waiting, pending)
	assert.Zero(t, queued.closes.Load())

	p.check()
	require.Eventually(t, func() bool { return queued.closes.Load() == waiting }, 10*time.Second, time.Millisecond)
	require.Eventually(t, func() bool {
		live, pending := poolState(&p)
		return live == closerWorkers && pending == closerWorkers
	}, 10*time.Second, time.Millisecond, "the workers started for the queue end with it; the first ones are still held up")

	release()
	assert.Zero(t, p.stop())
}

// There is an end to the workers. Past it the pool holds what it is given
// until a close returns: it still closes nothing on the caller.
func TestClosersStopGrowingAtTheirLimit(t *testing.T) {
	var p closerPool
	p.start()
	hold := make(chan struct{})
	var blocked atomic.Int32
	const stalled = closerWorkersMax + 100
	for range stalled {
		p.close(orphan{closerFunc(func() error { blocked.Add(1); <-hold; return nil })})
	}
	p.check()
	p.check()
	require.Eventually(t, func() bool { return blocked.Load() == closerWorkersMax }, 10*time.Second, time.Millisecond)
	live, pending := poolState(&p)
	assert.Equal(t, closerWorkersMax, live)
	assert.Equal(t, stalled, pending)

	queued := &countingCloser{}
	for range 1000 {
		p.close(orphan{queued})
	}
	for range 5 {
		p.check()
	}
	live, pending = poolState(&p)
	assert.Equal(t, closerWorkersMax, live, "no worker beyond the limit")
	assert.Equal(t, stalled+1000, pending)
	assert.EqualValues(t, closerWorkersMax, blocked.Load())
	assert.Zero(t, queued.closes.Load())

	close(hold)
	require.Eventually(t, func() bool { return queued.closes.Load() == 1000 }, 10*time.Second, time.Millisecond)
	assert.Zero(t, p.stop())
	live, pending = poolState(&p)
	assert.Zero(t, live)
	assert.Zero(t, pending)
}

// A stuck pool shows in the registry's metrics: the flows it holds are in
// no other count.
func TestPendingClosesAreReported(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	r := start(context.Background(), Limits{}, log.NewNOPFactory().Logger(), meterOf(reader))
	pendingCloses := func() (pending int64) {
		var rm metricdata.ResourceMetrics
		require.NoError(t, reader.Collect(context.Background(), &rm))
		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				if m.Name == "proxy.admission.closes.pending" {
					pending = m.Data.(metricdata.Gauge[int64]).DataPoints[0].Value
				}
			}
		}
		return pending
	}
	release := blockWorkers(&r.closers)
	for i := range 5 {
		r.RoutedConnection(context.Background(), &stubConn{info: device(fmt.Sprintf("device-%d", i))}, from("203.0.113.1"), nil, nil)
	}
	require.Equal(t, 5, r.Shed(5))

	assert.Zero(t, r.Flows())
	assert.EqualValues(t, closerWorkers+5, pendingCloses())
	release()
	require.Eventually(t, func() bool { return pendingCloses() == 0 }, 10*time.Second, time.Millisecond)
	require.NoError(t, r.Close())
}

func TestRegistryCloseDoesNotWaitForBlockedCloses(t *testing.T) {
	r := New(context.Background(), Limits{}, log.NewNOPFactory().Logger())
	r.closers.mu.Lock()
	r.closers.drain = 50 * time.Millisecond
	r.closers.mu.Unlock()
	release := blockWorkers(&r.closers)
	defer release()
	c := &stubConn{info: device("device-a")}
	r.RoutedConnection(context.Background(), c, from("203.0.113.1"), nil, nil)
	require.Equal(t, 1, r.Shed(1))

	closed := make(chan error, 1)
	go func() { closed <- r.Close() }()
	select {
	case err := <-closed:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("Close is waiting for the blocked closes")
	}
	assert.False(t, c.closed())
}

// Sessions that have stalled close their streams slowly or not at all. With
// every closer waiting on one, Shed and the clock's idle sweep must still
// return: the ladder goes on sampling and the clock goes on counting.
func TestSheddingAndSweepingDoNotWaitForBlockedClosers(t *testing.T) {
	const flows = 40_000
	r := unmetered(Limits{Enforce: true, IdleTimeoutSeconds: 60})
	r.closers.start()
	release := blockWorkers(&r.closers)
	defer r.closers.stop()
	defer release()

	fillActive(r, 2*flows)
	r.now.Store(1000)

	done := make(chan int, 1)
	go func() {
		shed := r.Shed(flows)
		// One tick of the clock, and the nine that finish the sweep's round.
		for range idleSweepTicks {
			r.sweepIdle()
		}
		done <- shed
	}()
	select {
	case shed := <-done:
		assert.Equal(t, flows, shed)
	case <-time.After(30 * time.Second):
		t.Fatal("Shed or the idle sweep is waiting for a close")
	}
	assert.Zero(t, r.Flows(), "the sweep ended the rest")
	r.closers.mu.Lock()
	waiting := len(r.closers.queue) - r.closers.next
	r.closers.mu.Unlock()
	assert.Equal(t, 2*flows, waiting, "every flow ended is waiting for a closer: none was closed by Shed or the sweep")
}

type closerFunc func() error

func (f closerFunc) Close() error { return f() }
