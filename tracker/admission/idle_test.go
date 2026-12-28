package admission

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"sync/atomic"
	"testing"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing/common/buf"
	"github.com/sagernet/sing/common/bufio"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/getlantern/lantern-box/tracker/clientcontext"
)

// sweepAll runs the idle sweep over every flow, as the clock does in
// idleSweepTicks ticks.
func (h *harness) sweepAll() {
	for range idleSweepTicks {
		h.sweepIdle()
	}
}

func TestValidateHoldsTheIdleTimeoutToItsMinimum(t *testing.T) {
	require.NoError(t, Limits{}.Validate())
	require.NoError(t, Limits{IdleTimeoutSeconds: 60}.Validate())
	require.Error(t, Limits{IdleTimeoutSeconds: 59}.Validate())
	require.Error(t, Limits{IdleTimeoutSeconds: -1}.Validate())
}

func TestIdleFlowIsEndedAfterTheTimeoutAndAnActiveOneIsNot(t *testing.T) {
	h := newHarness(t, Limits{Enforce: true, IdleTimeoutSeconds: 60})
	none, src := clientcontext.ClientInfo{}, from("203.0.113.1")

	// The client of each of these is gone or stalled: nothing moves.
	idle, idleConn := h.stream(device("device-a"), src)
	idleRemote := &stubConn{}
	require.NoError(t, N.ReportConnHandshakeSuccess(idleConn, idleRemote))
	idlePacket, _ := h.packet(none, from("198.51.100.1"))
	// These clients are there: one uploads, one is sent a slow download.
	uploading, uploadingConn := h.stream(device("device-a"), src)
	downloading, downloadingConn := h.stream(none, from("198.51.100.1"))
	bystander, _ := h.stream(device("device-b"), src)

	open := func() []bool {
		return []bool{idle.closed(), idlePacket.closed(), uploading.closed(), downloading.closed()}
	}
	for now := int64(10); now < 60; now += 10 {
		h.activeAt(now, uploadingConn)
		_, err := downloadingConn.Write([]byte("x"))
		require.NoError(t, err)
		h.sweepAll()
	}
	h.now.Store(59)
	h.sweepAll()
	require.Equal(t, []bool{false, false, false, false}, open(), "nothing ends before the timeout")

	h.now.Store(60)
	h.sweepAll()
	assert.Equal(t, []bool{true, true, false, false}, open(), "the flows that moved nothing for the timeout are ended")
	assert.True(t, idleRemote.closed(), "with their destination's side")
	assert.True(t, bystander.closed(), "whatever their device or source")
	assert.EqualValues(t, 3, h.counted("proxy.admission.evictions", "idle", true))
	assert.Equal(t, Stats{Flows: 2, Devices: 1, UnidentifiedFlows: 1, Sources: 1, Addresses: 2, MaxFlowsOneKey: 1, MaxFlowsOneAddress: 1}, h.Stats())

	// A flow that stops moving ends in its turn, a later one in its own.
	h.activeAt(100, uploadingConn)
	h.now.Store(110)
	h.sweepAll()
	assert.Equal(t, []bool{true, true, false, true}, open())
	h.now.Store(160)
	h.sweepAll()
	assert.Equal(t, []bool{true, true, true, true}, open())
	assert.Equal(t, Stats{}, h.Stats())
	assert.EqualValues(t, 5, h.counted("proxy.admission.evictions", "idle", true))

	// Without a timeout nothing is idle.
	h.SetLimits(Limits{Enforce: true})
	forever, _ := h.stream(none, src)
	h.now.Store(1_000_000)
	h.sweepAll()
	assert.False(t, forever.closed())
}

func TestIdleTimeoutNotEnforcedEndsNothingAndCountsAFlowOnce(t *testing.T) {
	h := newHarness(t, Limits{IdleTimeoutSeconds: 60})
	src := from("203.0.113.1")
	var conns []*stubConn
	for i := range 3 {
		c, _ := h.stream(device(fmt.Sprintf("device-%d", i)), src)
		conns = append(conns, c)
	}
	unidentified, unidentifiedConn := h.stream(clientcontext.ClientInfo{}, from("198.51.100.1"))

	h.now.Store(100)
	h.sweepAll()
	h.sweepAll()
	// A flow that moves again and falls idle again is still one flow.
	h.activeAt(200, unidentifiedConn)
	h.now.Store(400)
	h.sweepAll()

	assert.Equal(t, []bool{false, false, false}, closedOf(conns...))
	assert.False(t, unidentified.closed())
	assert.Equal(t, 4, h.Flows())
	assert.EqualValues(t, 4, h.counted("proxy.admission.evictions", "idle", false))
	assert.Zero(t, h.counted("proxy.admission.evictions", "idle", true))
}

// BenchmarkIdleSweepTick is the idle sweep's work in one clock tick with
// 50,000 flows open and none of them idle: what the clock's goroutine does
// every second while the timeout is set.
func BenchmarkIdleSweepTick(b *testing.B) {
	const (
		flows     = 50_000
		perDevice = 20
	)
	r := unmetered(Limits{Enforce: true, IdleTimeoutSeconds: 60})
	ctx := context.Background()
	for i := range flows {
		var (
			info     clientcontext.ClientInfo
			metadata adapter.InboundContext
		)
		// A fifth of the flows carry no client info.
		if i%5 == 0 {
			metadata = adapter.InboundContext{Source: M.SocksaddrFrom(netip.AddrFrom4([4]byte{10, byte(i >> 16), byte(i >> 8), byte(i / perDevice)}), 1)}
		} else {
			info = clientcontext.ClientInfo{DeviceID: fmt.Sprintf("device-%d", i/perDevice)}
		}
		r.RoutedConnection(ctx, &stubConn{info: info}, metadata, nil, nil)
	}
	r.now.Store(30)
	b.ReportAllocs()
	for b.Loop() {
		r.sweepIdle()
	}
	if r.Flows() != flows {
		b.Fatalf("%d flows left of %d", r.Flows(), flows)
	}
}

// pacedBatchConn writes a batch as a throttled writer does: packet by
// packet, step clock ticks apart, reporting each. Its batch fails at packet
// failAt, if that is not negative. With tooBig every packet is too big for
// the path: it skips them all, as that writer does, and says so at the end.
type pacedBatchConn struct {
	*stubPacketConn
	clock  *atomic.Int64
	step   int64
	failAt int
	tooBig bool
}

func (c *pacedBatchConn) WritePacketBatch(buffers []*buf.Buffer, destinations []M.Socksaddr) error {
	return c.WritePacketBatchProgress(buffers, destinations, nil)
}

func (c *pacedBatchConn) WritePacketBatchProgress(buffers []*buf.Buffer, _ []M.Socksaddr, progress func()) error {
	defer buf.ReleaseMulti(buffers)
	if c.tooBig {
		return N.ErrPacketTooBig
	}
	for i := range buffers {
		if i == c.failAt {
			return errors.New("write failed")
		}
		c.clock.Add(c.step)
		if progress != nil {
			progress()
		}
	}
	return nil
}

// A throttled batch can take longer than the idle timeout. The flow is in use
// for as long as its packets go out, and a batch that sends nothing is no
// activity at all.
func TestPacedBatchCountsAsActivityPacketByPacketAndAFailedOneDoesNot(t *testing.T) {
	h := newHarness(t, Limits{Enforce: true, IdleTimeoutSeconds: 60})
	src := from("203.0.113.1")
	batch := func() ([]*buf.Buffer, []M.Socksaddr) {
		buffers := make([]*buf.Buffer, 10)
		for i := range buffers {
			buffers[i] = buf.As([]byte{byte(i)})
		}
		return buffers, make([]M.Socksaddr, len(buffers))
	}
	open := func(id string, failAt int) (*pacedBatchConn, N.PacketBatchWriter) {
		under := &pacedBatchConn{stubPacketConn: &stubPacketConn{info: device(id)}, clock: &h.now, step: 20, failAt: failAt}
		w, ok := bufio.CreatePacketBatchWriter(h.RoutedPacketConnection(context.Background(), under, src, nil, nil))
		require.True(t, ok)
		return under, w
	}
	failed, failedWriter := open("device-failed", 0)
	cut, cutWriter := open("device-cut", 9)
	whole, wholeWriter := open("device-whole", -1)
	oversized, oversizedWriter := open("device-oversized", -1)
	oversized.tooBig = true

	h.now.Store(50)
	require.Error(t, failedWriter.WritePacketBatch(batch()))
	// The error for a packet too big does not say that the others went out.
	require.ErrorIs(t, oversizedWriter.WritePacketBatch(batch()), N.ErrPacketTooBig)

	// Nine packets over 180 ticks, then an error.
	reported := 0
	buffers, destinations := batch()
	require.Error(t, N.WritePacketBatchProgress(cutWriter, buffers, destinations, func() { reported++ }))
	assert.Equal(t, 9, reported, "the caller sees the progress too")
	require.EqualValues(t, 230, h.now.Load())

	// Ten packets over 200 ticks, for a caller that asks for no progress.
	h.now.Store(50)
	require.NoError(t, wholeWriter.WritePacketBatch(batch()))
	require.EqualValues(t, 250, h.now.Load())

	h.sweepAll()
	assert.True(t, failed.closed(), "nothing was sent for it since it opened")
	assert.True(t, oversized.closed(), "nor for the one whose packets were all too big")
	assert.False(t, cut.closed(), "its last packet went out 20 ticks ago")
	assert.False(t, whole.closed())

	// Sixty ticks after the cut batch's last packet, not after its start.
	h.now.Store(289)
	h.sweepAll()
	assert.False(t, cut.closed())
	h.now.Store(290)
	h.sweepAll()
	assert.True(t, cut.closed())
	assert.False(t, whole.closed())

	progress := func() {}
	assert.Zero(t, testing.AllocsPerRun(100, func() {
		_ = wholeWriter.(N.PacketBatchProgressWriter).WritePacketBatchProgress(nil, nil, progress)
	}), "a batch allocates nothing in the wrapper")
}
