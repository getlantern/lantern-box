package admission

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/netip"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing/common/buf"
	"github.com/sagernet/sing/common/bufio"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/getlantern/lantern-box/tracker/clientcontext"
)

// stubConn is a client connection as the clientcontext Manager hands it on:
// it carries the client info, if any. Reads and writes succeed at once.
type stubConn struct {
	net.Conn
	info   clientcontext.ClientInfo
	closes atomic.Int32
}

func (c *stubConn) Read(b []byte) (int, error)  { return len(b), nil }
func (c *stubConn) Write(b []byte) (int, error) { return len(b), nil }
func (c *stubConn) Close() error                { c.closes.Add(1); return nil }
func (c *stubConn) closed() bool                { return c.closes.Load() > 0 }

func (c *stubConn) ClientInfo() (clientcontext.ClientInfo, bool) {
	return c.info, c.info != clientcontext.ClientInfo{}
}

// stubPacketConn is stubConn's packet counterpart.
type stubPacketConn struct {
	N.PacketConn
	info   clientcontext.ClientInfo
	closes atomic.Int32
}

func (c *stubPacketConn) ReadPacket(buffer *buf.Buffer) (M.Socksaddr, error) {
	buffer.WriteByte(0)
	return M.Socksaddr{}, nil
}

func (c *stubPacketConn) WritePacket(buffer *buf.Buffer, _ M.Socksaddr) error {
	buffer.Release()
	return nil
}

func (c *stubPacketConn) Close() error { c.closes.Add(1); return nil }
func (c *stubPacketConn) closed() bool { return c.closes.Load() > 0 }

func (c *stubPacketConn) ClientInfo() (clientcontext.ClientInfo, bool) {
	return c.info, c.info != clientcontext.ClientInfo{}
}

func device(id string) clientcontext.ClientInfo {
	return clientcontext.ClientInfo{DeviceID: id, Platform: "android", Version: "9.0.1", CountryCode: "IR", IsPro: true}
}

func from(addr string) adapter.InboundContext {
	return adapter.InboundContext{Source: M.SocksaddrFrom(netip.MustParseAddr(addr), 40000)}
}

// harness is a registry whose clock the test moves, with the metrics it
// records.
type harness struct {
	*Registry
	t      *testing.T
	reader *sdkmetric.ManualReader
}

func newHarness(t *testing.T, limits Limits) *harness {
	reader := sdkmetric.NewManualReader()
	return &harness{Registry: newRegistry(limits, log.NewNOPFactory().Logger(), meterOf(reader)), t: t, reader: reader}
}

// meterOf returns a meter whose metrics reader collects. No test sets the
// process's meter provider: the one it replaces goes on handing out the
// meters of the first that was set, to every test after it.
func meterOf(reader sdkmetric.Reader) metric.Meter {
	return sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter(meterName)
}

// unmetered returns a registry as newRegistry does, whose metrics go
// nowhere.
func unmetered(limits Limits) *Registry {
	return newRegistry(limits, log.NewNOPFactory().Logger(), noop.Meter{})
}

// stream opens a stream flow for info from the source address in metadata.
func (h *harness) stream(info clientcontext.ClientInfo, metadata adapter.InboundContext) (*stubConn, net.Conn) {
	under := &stubConn{info: info}
	return under, h.RoutedConnection(context.Background(), under, metadata, nil, nil)
}

func (h *harness) packet(info clientcontext.ClientInfo, metadata adapter.InboundContext) (*stubPacketConn, N.PacketConn) {
	under := &stubPacketConn{info: info}
	return under, h.RoutedPacketConnection(context.Background(), under, metadata, nil, nil)
}

// activeAt moves data on conn at clock time now: a write to the client that
// returns, which leaves nothing waiting.
func (h *harness) activeAt(now int64, conn net.Conn) {
	h.now.Store(now)
	_, err := conn.Write(make([]byte, 1))
	require.NoError(h.t, err)
}

// counted returns the value of the eviction or refusal counter name for one
// reason.
func (h *harness) counted(name, reason string, enforced bool) int64 {
	var rm metricdata.ResourceMetrics
	require.NoError(h.t, h.reader.Collect(context.Background(), &rm))
	want := attribute.NewSet(reasonKey.String(reason), enforcedKey.Bool(enforced))
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != name {
				continue
			}
			for _, p := range m.Data.(metricdata.Sum[int64]).DataPoints {
				if p.Attributes.Equals(&want) {
					return p.Value
				}
			}
		}
	}
	return 0
}

func TestValidateRejectsNegativeCounts(t *testing.T) {
	require.NoError(t, Limits{Enforce: true, MaxFlowsPerDevice: 10}.Validate())
	require.Error(t, Limits{MaxPacketFlowsPerDevice: -1}.Validate())
	require.Error(t, Limits{MaxFlowsPerAddress: -1}.Validate())
	require.Error(t, Limits{MaxUnidentifiedFlows: -1}.Validate())
}

func TestDeviceCapEvictsLeastRecentlyActiveOfSameKind(t *testing.T) {
	h := newHarness(t, Limits{Enforce: true, MaxFlowsPerDevice: 3, MaxPacketFlowsPerDevice: 2})
	a, src := device("device-a"), from("203.0.113.1")

	// The packet flows and another device's flow stay idle from time zero:
	// less recently active than any of the device's streams.
	p1, _ := h.packet(a, src)
	p2, _ := h.packet(a, src)
	other, _ := h.stream(device("device-b"), src)

	s1, c1 := h.stream(a, src)
	s2, c2 := h.stream(a, src)
	s3, c3 := h.stream(a, src)
	h.activeAt(5, c1)
	h.activeAt(2, c3)
	h.activeAt(2, c2) // ties with s3; s2 is the older flow
	h.now.Store(9)

	s4, c4 := h.stream(a, src)
	assert.True(t, s2.closed(), "the least recently active stream, the oldest of a tie, is closed")
	for name, c := range map[string]interface{ closed() bool }{"s1": s1, "s3": s3, "s4": s4, "p1": p1, "p2": p2, "other device": other} {
		assert.False(t, c.closed(), name)
	}
	_, err := c4.Write([]byte("x"))
	require.NoError(t, err, "the new flow is admitted")
	assert.Equal(t, Stats{Flows: 6, PacketFlows: 2, Devices: 2, Addresses: 1, MaxFlowsOneKey: 5, MaxFlowsOneAddress: 6}, h.Stats())

	h.now.Store(10)
	h.packet(a, src)
	assert.True(t, p1.closed(), "the older of the two idle packet flows is closed")
	assert.False(t, p2.closed())
	assert.False(t, s3.closed(), "a packet flow never evicts a stream")
	assert.EqualValues(t, 2, h.counted("proxy.admission.evictions", "device_cap", true))
	assert.Equal(t, 6, h.Stats().Flows)
}

func TestObserveOnlyClosesNothingButCounts(t *testing.T) {
	h := newHarness(t, Limits{MaxFlowsPerDevice: 2, MaxFlowsPerSource: 1, MaxFlowsPerAddress: 3, MaxUnidentifiedFlows: 2})
	var conns []*stubConn
	for range 4 {
		c, _ := h.stream(device("device-a"), from("203.0.113.1"))
		conns = append(conns, c)
	}
	for i := range 3 {
		c, _ := h.stream(clientcontext.ClientInfo{}, from(fmt.Sprintf("198.51.100.%d", i)))
		conns = append(conns, c)
	}
	c, _ := h.stream(clientcontext.ClientInfo{}, from("198.51.100.0"))
	conns = append(conns, c)

	for i, c := range conns {
		assert.False(t, c.closed(), "flow %d", i)
	}
	assert.Equal(t, Stats{Flows: 8, Devices: 1, UnidentifiedFlows: 4, Sources: 3, Addresses: 4, MaxFlowsOneKey: 4, MaxFlowsOneAddress: 4}, h.Stats())
	assert.EqualValues(t, 2, h.counted("proxy.admission.evictions", "device_cap", false))
	assert.EqualValues(t, 1, h.counted("proxy.admission.evictions", "source_cap", false))
	assert.EqualValues(t, 1, h.counted("proxy.admission.evictions", "address_cap", false))
	assert.EqualValues(t, 2, h.counted("proxy.admission.evictions", "unidentified_cap", false))
	for _, reason := range []string{"device_cap", "source_cap", "address_cap", "unidentified_cap"} {
		assert.Zero(t, h.counted("proxy.admission.evictions", reason, true), reason)
	}
}

func TestAdmitNoneRefusesKeysWithoutAnOpenFlow(t *testing.T) {
	h := newHarness(t, Limits{})
	known, src := device("device-known"), from("203.0.113.1")
	h.stream(known, src)
	_, knownSource := h.stream(clientcontext.ClientInfo{}, from("198.51.100.7"))
	// Long idle, and no use to anyone else.
	idleElsewhere := h.openAt(device("device-idle"), src, 0)
	h.now.Store(100)

	h.SetAdmitMode(AdmitNone)

	// A device and a source whose one flow has been idle for five seconds
	// each get a new flow for it.
	again, _ := h.stream(known, src)
	assert.False(t, again.closed(), "a device with an idle flow opens another in its place")
	againUnder, againPacket := h.packet(clientcontext.ClientInfo{}, from("198.51.100.7"))
	assert.False(t, againUnder.closed(), "a source with an idle flow opens another in its place")
	require.Equal(t, 3, h.Flows(), "one in, one out")
	assert.EqualValues(t, 2, h.counted("proxy.admission.evictions", "replaced", true))

	// Their flows are now in use: nothing of their own to give, and the
	// idle flow of another device is not theirs to take.
	more, _ := h.stream(known, src)
	assert.True(t, more.closed(), "a device whose flows are all in use is refused")
	moreUnder, _ := h.packet(clientcontext.ClientInfo{}, from("198.51.100.7"))
	assert.True(t, moreUnder.closed())
	assert.False(t, idleElsewhere.closed())

	stranger, refused := h.stream(device("device-new"), src)
	assert.True(t, stranger.closed(), "an unknown device is refused")
	_, err := refused.Read(make([]byte, 1))
	assert.ErrorIs(t, err, net.ErrClosed)
	_, err = refused.Write([]byte("x"))
	assert.ErrorIs(t, err, net.ErrClosed)

	strangerPacket, refusedPacket := h.packet(clientcontext.ClientInfo{}, from("198.51.100.8"))
	assert.True(t, strangerPacket.closed(), "an unknown source is refused")
	_, err = refusedPacket.ReadPacket(buf.New())
	assert.ErrorIs(t, err, net.ErrClosed)

	assert.False(t, idleElsewhere.closed(), "nobody is admitted for another's idle flow")
	assert.Equal(t, Stats{Flows: 3, PacketFlows: 1, Devices: 2, UnidentifiedFlows: 1, Sources: 1, Addresses: 2, MaxFlowsOneKey: 1, MaxFlowsOneAddress: 2}, h.Stats())
	assert.EqualValues(t, 4, h.counted("proxy.admission.refusals", "admission_closed", true))

	// A key whose last flow closed is unknown again.
	require.NoError(t, knownSource.Close())
	require.NoError(t, againPacket.Close())
	gone, _ := h.stream(clientcontext.ClientInfo{}, from("198.51.100.7"))
	assert.True(t, gone.closed())

	h.SetAdmitMode(AdmitAll)
	admitted, _ := h.stream(device("device-new"), src)
	assert.False(t, admitted.closed())
}

func TestSetLimitsAppliesToNewFlowsWithoutEvicting(t *testing.T) {
	h := newHarness(t, Limits{Enforce: true})
	a, src := device("device-a"), from("203.0.113.1")
	var conns []*stubConn
	for range 4 {
		c, _ := h.stream(a, src)
		conns = append(conns, c)
	}
	h.SetLimits(Limits{Enforce: true, MaxFlowsPerDevice: 2})
	for i, c := range conns {
		assert.False(t, c.closed(), "flow %d", i)
	}
	h.stream(a, src)
	assert.True(t, conns[0].closed(), "each new flow turns one over")
	assert.Equal(t, 4, h.Stats().Flows)
}

// openAt opens a stream flow for info that was last active at clock time
// activeAt.
func (h *harness) openAt(info clientcontext.ClientInfo, metadata adapter.InboundContext, activeAt int64) *stubConn {
	under, conn := h.stream(info, metadata)
	h.activeAt(activeAt, conn)
	return under
}

func closedOf(conns ...*stubConn) (closed []bool) {
	for _, c := range conns {
		closed = append(closed, c.closed())
	}
	return closed
}

func TestShedTakesIdleFlowsBeforeAnyFlowInUse(t *testing.T) {
	h := newHarness(t, Limits{})
	none, src := clientcontext.ClientInfo{}, from("203.0.113.1")

	// At time 100: a device in use, with four flows active in the last few
	// seconds, and an unidentified source in use; a device whose one flow
	// has long been idle, a device with three stuck flows, and an idle
	// unidentified flow more recently active than those.
	var busy, stuck []*stubConn
	for _, activeAt := range []int64{96, 97, 98, 99} {
		busy = append(busy, h.openAt(device("device-busy"), src, activeAt))
	}
	sourceInUse := h.openAt(none, from("198.51.100.2"), 99)
	lonely := h.openAt(device("device-lonely"), src, 10)
	for _, activeAt := range []int64{20, 30, 40} {
		stuck = append(stuck, h.openAt(device("device-stuck"), src, activeAt))
	}
	idleSource := h.openAt(none, from("198.51.100.1"), 50)
	h.now.Store(100)

	require.Equal(t, 1, h.Shed(1))
	assert.True(t, idleSource.closed(), "an idle flow without client info goes first")
	require.Equal(t, 2, h.Shed(2))
	assert.True(t, lonely.closed(), "then the longest idle flow, though it is its device's only one")
	assert.Equal(t, []bool{true, false, false}, closedOf(stuck...))
	require.Equal(t, 2, h.Shed(2))
	assert.Equal(t, []bool{true, true, true}, closedOf(stuck...), "a device loses every idle flow it holds")
	assert.Equal(t, []bool{false, false, false, false}, closedOf(busy...), "the device in use has lost nothing")
	assert.False(t, sourceInUse.closed())
	assert.EqualValues(t, 5, h.counted("proxy.admission.evictions", "shed", true))

	// Nothing idle is left: flows in use go, unidentified first, then least
	// recently active.
	require.Equal(t, 2, h.Shed(2))
	assert.True(t, sourceInUse.closed())
	assert.Equal(t, []bool{true, false, false, false}, closedOf(busy...))

	require.Equal(t, 3, h.Shed(10), "no more than the open flows")
	assert.Equal(t, Stats{}, h.Stats())
	assert.Zero(t, h.Shed(1))
}

// What the overload ladder met: hundreds of devices down to one blocked flow
// each, and a healthy device with a few flows in use.
func TestShedSparesADeviceInUseWhileIdleFlowsAreLeft(t *testing.T) {
	h := newHarness(t, Limits{})
	src := from("203.0.113.1")
	var idle []*stubConn
	for i := range 600 {
		idle = append(idle, h.openAt(device(fmt.Sprintf("device-%d", i)), src, int64(i%50)))
	}
	var busy []*stubConn
	for range 4 {
		busy = append(busy, h.openAt(device("device-busy"), src, 100))
	}
	h.now.Store(100)

	// A tenth of what is open at a time, as the ladder asks.
	shed := 0
	for shed < 600 {
		n := min(max(h.Flows()/10, 1), 600-shed)
		require.Equal(t, n, h.Shed(n))
		shed += n
		require.Equal(t, []bool{false, false, false, false}, closedOf(busy...), "after %d flows shed", shed)
	}
	for i, c := range idle {
		require.True(t, c.closed(), "idle flow %d", i)
	}
	assert.Equal(t, 4, h.Flows())
}

func TestShedTakesAtMostHalfOfAKeysFlowsInUseWhileOthersRemain(t *testing.T) {
	h := newHarness(t, Limits{})
	src := from("203.0.113.1")
	var first, second []*stubConn
	for _, activeAt := range []int64{96, 97, 98, 99} {
		first = append(first, h.openAt(device("device-first"), src, activeAt))
	}
	for range 4 {
		second = append(second, h.openAt(device("device-second"), src, 100))
	}
	single := h.openAt(device("device-single"), src, 100)
	h.now.Store(100)

	// Every flow is in use. The first device's are the least recently
	// active, and it keeps half of them.
	require.Equal(t, 3, h.Shed(3))
	assert.Equal(t, []bool{true, true, false, false}, closedOf(first...))
	closed := 0
	for _, c := range append(second, single) {
		if c.closed() {
			closed++
		}
	}
	assert.Equal(t, 1, closed, "the third flow comes from another device")

	// Of the two flows it has left, the first device again gives up one.
	require.Equal(t, 2, h.Shed(2))
	assert.Equal(t, []bool{true, true, true, false}, closedOf(first...))

	require.Equal(t, 4, h.Shed(100), "asking for every flow gets every flow")
	assert.Equal(t, Stats{}, h.Stats())
}

// upstreamOnly hides the connection beneath from everything but
// common.Cast, as the trackers after the registry do.
type upstreamOnly struct {
	net.Conn
	upstream any
}

func (u upstreamOnly) Upstream() any { return u.upstream }

func TestWrapperStillYieldsClientInfo(t *testing.T) {
	h := newHarness(t, Limits{Enforce: true, MaxFlowsPerDevice: 8})
	_, conn := h.stream(device("device-a"), from("203.0.113.1"))
	info, ok := clientcontext.InfoFromConn(upstreamOnly{upstream: conn})
	require.True(t, ok)
	assert.Equal(t, device("device-a"), info)

	_, packetConn := h.packet(device("device-b"), from("203.0.113.1"))
	info, ok = clientcontext.InfoFromConn(packetConn)
	require.True(t, ok)
	assert.Equal(t, device("device-b"), info)

	_, unidentified := h.stream(clientcontext.ClientInfo{}, from("203.0.113.1"))
	_, ok = clientcontext.InfoFromConn(unidentified)
	assert.False(t, ok)
}

// halfCloser is a connection that can half-close.
type halfCloser struct {
	*stubConn
	halfClosed bool
}

func (c *halfCloser) CloseWrite() error { c.halfClosed = true; return nil }

func TestWrapperHalfClosesExactlyWhenTheConnectionBeneathDoes(t *testing.T) {
	h := newHarness(t, Limits{})
	_, plain := h.stream(device("device-a"), from("203.0.113.1"))
	_, isDuplex := plain.(N.WriteCloser)
	assert.False(t, isDuplex)
	require.NoError(t, plain.Close())

	under := &halfCloser{stubConn: &stubConn{info: device("device-a")}}
	duplex := h.RoutedConnection(context.Background(), under, from("203.0.113.1"), nil, nil)
	wc, isDuplex := duplex.(N.WriteCloser)
	require.True(t, isDuplex)
	require.NoError(t, wc.CloseWrite())
	assert.True(t, under.halfClosed)
	assert.False(t, under.closed())
	require.NoError(t, duplex.Close())
	assert.Zero(t, h.Stats().Flows)
}

// finiteConn yields a fixed number of bytes and then ends.
type finiteConn struct {
	*stubConn
	left int
}

func (c *finiteConn) Read(b []byte) (int, error) {
	if c.left == 0 {
		return 0, io.EOF
	}
	n := min(len(b), c.left)
	c.left -= n
	return n, nil
}

// The copy loop relays through the wrapper, not through the connection
// beneath it, and with a read waiter, so that an idle flow holds no relay
// buffer. What it relays counts as activity.
func TestCopyLoopRelaysThroughTheWrapper(t *testing.T) {
	h := newHarness(t, Limits{Enforce: true, MaxFlowsPerSource: 2})
	none, src := clientcontext.ClientInfo{}, from("198.51.100.1")

	relayedUnder := &finiteConn{stubConn: &stubConn{}, left: 4096}
	relayed := h.RoutedConnection(context.Background(), relayedUnder, src, nil, nil)
	reader, _ := N.UnwrapCountReader(relayed, nil)
	require.Same(t, relayed, reader, "the copy loop reads the wrapper")
	writer, _ := N.UnwrapCountWriter(relayed, nil)
	require.Same(t, relayed, writer, "and writes it")
	_, waits := bufio.CreateReadWaiter(relayed)
	require.True(t, waits)
	idle, _ := h.stream(none, src)

	h.now.Store(7)
	n, err := bufio.Copy(io.Discard, relayed)
	require.NoError(t, err)
	require.EqualValues(t, 4096, n)

	h.now.Store(8)
	h.stream(none, src)
	assert.True(t, idle.closed())
	assert.False(t, relayedUnder.closed(), "the relayed flow was the more recently active")
}

// batchPacketConn takes and gives packet batches.
type batchPacketConn struct {
	*stubPacketConn
	wrote int
}

func (c *batchPacketConn) WritePacketBatch(buffers []*buf.Buffer, _ []M.Socksaddr) error {
	c.wrote += len(buffers)
	buf.ReleaseMulti(buffers)
	return nil
}

func (c *batchPacketConn) InitializeReadWaiter(N.ReadWaitOptions) bool { return false }

func (c *batchPacketConn) WaitReadPackets() ([]*buf.Buffer, []M.Socksaddr, error) {
	return []*buf.Buffer{buf.As([]byte{1})}, []M.Socksaddr{{}}, nil
}

func TestPacketWrapperKeepsBatchPathsAndCountsTheirActivity(t *testing.T) {
	h := newHarness(t, Limits{Enforce: true, MaxPacketFlowsPerDevice: 3})
	a, src := device("device-a"), from("203.0.113.1")

	writerUnder := &batchPacketConn{stubPacketConn: &stubPacketConn{info: a}}
	writerConn := h.RoutedPacketConnection(context.Background(), writerUnder, src, nil, nil)
	readerUnder := &batchPacketConn{stubPacketConn: &stubPacketConn{info: a}}
	readerConn := h.RoutedPacketConnection(context.Background(), readerUnder, src, nil, nil)
	idle, _ := h.packet(a, src)

	h.now.Store(4)
	w, ok := bufio.CreatePacketBatchWriter(writerConn)
	require.True(t, ok)
	require.NoError(t, w.WritePacketBatch([]*buf.Buffer{buf.As([]byte{1}), buf.As([]byte{2})}, make([]M.Socksaddr, 2)))
	assert.Equal(t, 2, writerUnder.wrote)
	r, ok := bufio.CreatePacketBatchReadWaiter(readerConn)
	require.True(t, ok)
	_, _, err := r.WaitReadPackets()
	require.NoError(t, err)

	_, plain := h.packet(device("device-b"), src)
	_, ok = bufio.CreatePacketBatchWriter(plain)
	assert.False(t, ok, "no batch path is offered over a connection without one")

	h.now.Store(5)
	h.packet(a, src)
	assert.True(t, idle.closed())
	assert.False(t, writerUnder.closed())
	assert.False(t, readerUnder.closed())
}

// writeLogs has the lines that wait to be logged written, as the registry's
// logging goroutine does where one runs.
func (h *harness) writeLogs() {
	h.log.writeQueued()
}

// warnLogger records warnings.
type warnLogger struct {
	log.ContextLogger
	mu    sync.Mutex
	lines []string
}

func (l *warnLogger) Warn(args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprint(args...))
}

func TestCapIsLoggedOncePerKeyPerMinuteWithoutTheDeviceID(t *testing.T) {
	h := newHarness(t, Limits{Enforce: true, MaxFlowsPerDevice: 1})
	logger := &warnLogger{ContextLogger: log.NewNOPFactory().Logger()}
	h.log.logger = logger
	src := from("203.0.113.1")

	for range 4 {
		h.stream(device("device-secret-a"), src)
	}
	h.writeLogs()
	require.Len(t, logger.lines, 1)
	line := logger.lines[0]
	assert.Contains(t, line, `platform="android"`)
	assert.Contains(t, line, `version="9.0.1"`)
	assert.Contains(t, line, `country="IR"`)
	assert.Contains(t, line, "is_pro=true")
	assert.NotContains(t, line, "device-secret-a")

	h.stream(device("device-secret-b"), src)
	h.stream(device("device-secret-b"), src)
	h.writeLogs()
	assert.Len(t, logger.lines, 2, "another key logs its own line")

	h.now.Store(capLogInterval - 1)
	h.stream(device("device-secret-a"), src)
	h.writeLogs()
	assert.Len(t, logger.lines, 2)
	h.now.Store(capLogInterval)
	h.stream(device("device-secret-a"), src)
	h.writeLogs()
	assert.Len(t, logger.lines, 3)
	for _, l := range logger.lines {
		assert.False(t, strings.Contains(l, "203.0.113.1"), "no address in %q", l)
	}
}

func TestGaugesReportStats(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	r := start(context.Background(), Limits{}, log.NewNOPFactory().Logger(), meterOf(reader))
	ctx := context.Background()
	for range 3 {
		r.RoutedConnection(ctx, &stubConn{info: device("device-a")}, from("203.0.113.1"), nil, nil)
	}
	r.RoutedPacketConnection(ctx, &stubPacketConn{}, from("198.51.100.1"), nil, nil)

	collect := func() map[string]int64 {
		var rm metricdata.ResourceMetrics
		require.NoError(t, reader.Collect(ctx, &rm))
		got := map[string]int64{}
		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				if g, ok := m.Data.(metricdata.Gauge[int64]); ok {
					require.Len(t, g.DataPoints, 1, m.Name)
					got[m.Name] = g.DataPoints[0].Value
				}
			}
		}
		return got
	}
	assert.Equal(t, map[string]int64{
		"proxy.admission.flows":              4,
		"proxy.admission.flows.peak":         4,
		"proxy.admission.key_flows.peak":     3,
		"proxy.admission.packet_flows":       1,
		"proxy.admission.devices":            1,
		"proxy.admission.closes.pending":     0,
		"proxy.admission.stalled_flows":      0,
		"proxy.admission.unidentified_flows": 1,
		"proxy.admission.sources":            1,
		"proxy.admission.addresses":          2,
		"proxy.admission.key_flows.max":      3,
		"proxy.admission.address_flows.max":  3,
	}, collect())

	require.NoError(t, r.Close())
	assert.Empty(t, collect(), "a closed registry reports nothing")
}

// pipeConn is one end of a net.Pipe carrying client info: a connection whose
// reads block until data arrives or it closes.
type pipeConn struct {
	net.Conn
	info clientcontext.ClientInfo
}

func (c pipeConn) ClientInfo() (clientcontext.ClientInfo, bool) { return c.info, true }

func TestClosingFlowsLeavesNothingRegisteredOrRunning(t *testing.T) {
	before := runtime.NumGoroutine()
	r := New(context.Background(), Limits{Enforce: true, MaxFlowsPerDevice: 4, MaxFlowsPerSource: 4}, log.NewNOPFactory().Logger())
	ctx := context.Background()

	// Each flow has a relay blocked reading the client, as the router's copy
	// loop is. A flow the registry closes must end that read, and the relay
	// then closes the wrapper, as the router does.
	var relays sync.WaitGroup
	var peers []net.Conn
	open := func(info clientcontext.ClientInfo, metadata adapter.InboundContext) {
		client, peer := net.Pipe()
		peers = append(peers, peer)
		var conn net.Conn
		if info == (clientcontext.ClientInfo{}) {
			conn = r.RoutedConnection(ctx, client, metadata, nil, nil)
		} else {
			conn = r.RoutedConnection(ctx, pipeConn{Conn: client, info: info}, metadata, nil, nil)
		}
		relays.Go(func() {
			_, _ = io.Copy(io.Discard, conn)
			// The router closes a relayed connection more than once.
			conn.Close()
			conn.Close()
		})
	}
	for i := range 3 {
		for range 6 { // two past the cap: two evictions per key
			open(device(fmt.Sprintf("device-%d", i)), from("203.0.113.1"))
			open(clientcontext.ClientInfo{}, from(fmt.Sprintf("198.51.100.%d", i)))
		}
	}
	require.Equal(t, Stats{Flows: 24, Devices: 3, UnidentifiedFlows: 12, Sources: 3, Addresses: 4, MaxFlowsOneKey: 4, MaxFlowsOneAddress: 12}, r.Stats())

	require.Equal(t, 10, r.Shed(10))
	assert.Equal(t, 14, r.Stats().Flows)

	// The clients end the rest.
	for _, peer := range peers {
		peer.Close()
	}
	relays.Wait()
	assert.Equal(t, Stats{}, r.Stats())

	require.NoError(t, r.Close())
	require.NoError(t, r.Close())
	// Polled here rather than with an assertion helper, which would run the
	// check on a goroutine of its own.
	for deadline := time.Now().Add(5 * time.Second); runtime.NumGoroutine() > before; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			stacks := make([]byte, 1<<20)
			t.Fatalf("goroutines left running:\n%s", stacks[:runtime.Stack(stacks, true)])
		}
	}
}

func TestConcurrentOpenCloseAndShed(t *testing.T) {
	h := newHarness(t, Limits{Enforce: true, MaxFlowsPerDevice: 8, MaxPacketFlowsPerDevice: 4, MaxFlowsPerSource: 8, MaxUnidentifiedFlows: 64, IdleTimeoutSeconds: 60, StallTimeoutSeconds: 30})
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for w := range 8 {
		wg.Go(func() {
			buffer := make([]byte, 16)
			for i := range 2000 {
				info := device(fmt.Sprintf("device-%d", (w+i)%5))
				if i%3 == 0 {
					info = clientcontext.ClientInfo{}
				}
				metadata := from(fmt.Sprintf("198.51.100.%d", i%7))
				if i%4 == 0 {
					_, conn := h.packet(info, metadata)
					packet := buf.New()
					conn.ReadPacket(packet)
					conn.WritePacket(packet, M.Socksaddr{})
					conn.Close()
					continue
				}
				_, conn := h.stream(info, metadata)
				// Some flows are left with what they read not written on,
				// as a relay blocked on its destination leaves them, for the
				// shedder to find stalled.
				conn.Write(buffer)
				conn.Read(buffer)
				if i%2 == 0 {
					conn.Read(buffer)
					conn.Write(buffer)
				}
				if i%5 != 0 {
					conn.Close()
					conn.Close()
				} else {
					defer conn.Close()
				}
			}
		})
	}
	var shedder sync.WaitGroup
	shedder.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
				h.now.Add(1)
				h.Shed(16)
				h.SetAdmitMode(AdmitMode(h.now.Load() % 3))
				h.sweepIdle()
				h.Stats()
			}
		}
	})
	wg.Wait()
	close(stop)
	shedder.Wait()
	// The stalled flows are counted as the sweep last found them.
	h.sweepAll()
	assert.Equal(t, Stats{}, h.Stats())
}

func TestReadAndWriteDoNotAllocate(t *testing.T) {
	h := newHarness(t, Limits{Enforce: true, MaxFlowsPerDevice: 8})
	_, conn := h.stream(device("device-a"), from("203.0.113.1"))
	_, packetConn := h.packet(device("device-a"), from("203.0.113.1"))
	b := make([]byte, 1024)
	buffer := buf.New()
	defer buffer.Release()
	allocs := testing.AllocsPerRun(1000, func() {
		h.now.Add(1)
		conn.Read(b)
		conn.Write(b)
		buffer.Reset()
		packetConn.ReadPacket(buffer)
	})
	assert.Zero(t, allocs)
}

func BenchmarkRead(b *testing.B) {
	r := New(context.Background(), Limits{Enforce: true, MaxFlowsPerDevice: 8}, log.NewNOPFactory().Logger())
	defer r.Close()
	conn := r.RoutedConnection(context.Background(), &stubConn{info: device("device-a")}, from("203.0.113.1"), nil, nil)
	p := make([]byte, 16384)
	b.ReportAllocs()
	for b.Loop() {
		conn.Read(p)
	}
}

func BenchmarkWrite(b *testing.B) {
	r := New(context.Background(), Limits{Enforce: true, MaxFlowsPerDevice: 8}, log.NewNOPFactory().Logger())
	defer r.Close()
	conn := r.RoutedConnection(context.Background(), &stubConn{info: device("device-a")}, from("203.0.113.1"), nil, nil)
	p := make([]byte, 16384)
	b.ReportAllocs()
	for b.Loop() {
		conn.Write(p)
	}
}

// BenchmarkRelayUpload is sing's copy loop taking 1 MiB from a flow's
// connection, as the router's relay does with what a client sends.
func BenchmarkRelayUpload(b *testing.B) {
	r := New(context.Background(), Limits{}, log.NewNOPFactory().Logger())
	defer r.Close()
	b.ReportAllocs()
	b.SetBytes(1 << 20)
	for b.Loop() {
		under := &finiteConn{stubConn: &stubConn{info: device("device-a")}, left: 1 << 20}
		conn := r.RoutedConnection(context.Background(), under, from("203.0.113.1"), nil, nil)
		if n, err := bufio.Copy(io.Discard, conn); n != 1<<20 || err != nil {
			b.Fatal(n, err)
		}
		conn.Close()
	}
}

// BenchmarkRelayDownload is the copy loop giving 1 MiB to a flow's
// connection, as the relay does with what a destination sends.
func BenchmarkRelayDownload(b *testing.B) {
	r := New(context.Background(), Limits{}, log.NewNOPFactory().Logger())
	defer r.Close()
	b.ReportAllocs()
	b.SetBytes(1 << 20)
	for b.Loop() {
		conn := r.RoutedConnection(context.Background(), &stubConn{info: device("device-a")}, from("203.0.113.1"), nil, nil)
		source := &finiteConn{stubConn: &stubConn{}, left: 1 << 20}
		if n, err := bufio.Copy(conn, source); n != 1<<20 || err != nil {
			b.Fatal(n, err)
		}
		conn.Close()
	}
}

// BenchmarkReadUnwrapped is the same read with no wrapper, for comparison.
func BenchmarkReadUnwrapped(b *testing.B) {
	var conn net.Conn = &stubConn{info: device("device-a")}
	p := make([]byte, 16384)
	b.ReportAllocs()
	for b.Loop() {
		conn.Read(p)
	}
}

// BenchmarkAdmitAtCap opens flows for a device at its cap: each one finds and
// closes the least recently active of the device's flows.
func BenchmarkAdmitAtCap(b *testing.B) {
	r := New(context.Background(), Limits{Enforce: true, MaxFlowsPerDevice: 256}, log.NewNOPFactory().Logger())
	defer r.Close()
	ctx, metadata := context.Background(), from("203.0.113.1")
	b.ReportAllocs()
	for b.Loop() {
		r.RoutedConnection(ctx, &stubConn{info: device("device-a")}, metadata, nil, nil)
	}
}

// BenchmarkShed sheds a tenth of 50,000 open flows, what the overload ladder
// does each second under memory pressure. Refilling the registry between
// calls is not timed.
func BenchmarkShed(b *testing.B) {
	const (
		flows     = 50_000
		perDevice = 20
		shed      = flows / 10
	)
	r := New(context.Background(), Limits{}, log.NewNOPFactory().Logger())
	defer r.Close()
	ctx := context.Background()
	next := 0
	fill := func() {
		for r.Flows() < flows {
			var (
				info     clientcontext.ClientInfo
				metadata adapter.InboundContext
			)
			// A fifth of the flows carry no client info.
			if next%5 == 0 {
				metadata = adapter.InboundContext{Source: M.SocksaddrFrom(netip.AddrFrom4([4]byte{10, byte(next >> 16), byte(next >> 8), byte(next / perDevice)}), 1)}
			} else {
				info = clientcontext.ClientInfo{DeviceID: fmt.Sprintf("device-%d", next/perDevice%(flows/perDevice))}
			}
			conn := r.RoutedConnection(ctx, &stubConn{info: info}, metadata, nil, nil)
			// Spread the flows' idle times over ten minutes.
			conn.(*flowConn).active.Store(r.now.Load() - int64(next%600))
			next++
		}
	}
	fill()
	b.ReportAllocs()
	for b.Loop() {
		if got := r.Shed(shed); got != shed {
			b.Fatalf("shed %d flows, want %d", got, shed)
		}
		b.StopTimer()
		fill()
		b.StartTimer()
	}
}
