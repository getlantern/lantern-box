package metrics

import (
	"context"
	"syscall"
	"testing"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing/common/buf"
	"github.com/sagernet/sing/common/bufio"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkotel "go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/getlantern/geo"
)

// batchConn is a packet conn that takes batches, recording them.
type batchConn struct {
	N.PacketConn
	batches, packets, bytes int
}

func (c *batchConn) WritePacketBatch(buffers []*buf.Buffer, _ []M.Socksaddr) error {
	c.batches++
	c.packets += len(buffers)
	for _, b := range buffers {
		c.bytes += b.Len()
	}
	buf.ReleaseMulti(buffers)
	return nil
}

func packets(t *testing.T, sizes ...int) []*buf.Buffer {
	t.Helper()
	var out []*buf.Buffer
	for _, n := range sizes {
		b := buf.New()
		_, err := b.Write(make([]byte, n))
		require.NoError(t, err)
		out = append(out, b)
	}
	return out
}

// A batch passes through to the conn beneath in one write, and is tracked
// as its packets would be one by one: its bytes counted, and a destination
// other than the connection's marking it mixed.
func TestPacketConnPassesBatchesThrough(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	sdkotel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	SetupMetricsManager(geo.NoLookup{}, "")
	tracker := NewTracker(context.Background())
	defer tracker.Close()

	under := &batchConn{}
	attrs := testAttributes()
	attrs.destination = M.ParseSocksaddr("5.6.7.8:443")
	conn := NewPacketConn(under, attrs, tracker)
	w, ok := bufio.CreatePacketBatchWriter(conn)
	require.True(t, ok, "batch writer not passed through")

	same := M.ParseSocksaddr("5.6.7.8:443")
	require.NoError(t, w.WritePacketBatch(packets(t, 100, 200, 300), []M.Socksaddr{same, same, same}))
	assert.Equal(t, 1, under.batches)
	assert.Equal(t, 3, under.packets)
	assert.False(t, attrs.destinationMixed.Load(), "packets to the connection's own destination marked it mixed")

	require.NoError(t, w.WritePacketBatch(packets(t, 50), []M.Socksaddr{M.ParseSocksaddr("9.9.9.9:53")}))
	assert.True(t, attrs.destinationMixed.Load(), "a packet to another destination didn't mark it mixed")

	require.Eventually(t, func() bool {
		var rm metricdata.ResourceMetrics
		require.NoError(t, reader.Collect(context.Background(), &rm))
		return sumByDirection(rm, "proxy.io")["transmit"] == 650
	}, 2e9, 1e7, "the batches' bytes weren't tracked as transmitted")
}

// A conn beneath that can't take batches leaves none to pass through.
func TestPacketConnNoBatchesBeneath(t *testing.T) {
	tracker := NewTracker(context.Background())
	defer tracker.Close()
	_, ok := bufio.CreatePacketBatchWriter(NewPacketConn(rejectingPacketConn{}, testAttributes(), tracker))
	assert.False(t, ok)
}

// Beneath another wrapper, where copy loops can't strip it, an unidentified
// conn passes batches through and counts them once written.
func TestUnidentifiedPacketConnPassesBatchesThrough(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	sdkotel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	SetupMetricsManager(geo.NoLookup{}, "")
	tracker := NewTracker(context.Background())
	defer tracker.Close()

	under := &batchConn{}
	conn := tracker.RoutedPacketConnection(context.Background(), under, adapter.InboundContext{}, nil, nil)
	_, ok := conn.(*unidentifiedPacketConn)
	require.True(t, ok, "got %T, want an unidentified conn", conn)
	w, ok := bufio.CreatePacketBatchWriter(conn)
	require.True(t, ok, "batch writer not passed through")
	require.NoError(t, w.WritePacketBatch(packets(t, 100, 150), []M.Socksaddr{{}, {}}))
	assert.Equal(t, 1, under.batches)

	require.Eventually(t, func() bool {
		var rm metricdata.ResourceMetrics
		require.NoError(t, reader.Collect(context.Background(), &rm))
		return sumByDirection(rm, "proxy.unidentified.io")["transmit"] == 250
	}, 2e9, 1e7, "the batch wasn't counted as transmitted")
}

// tooBigConn sends a batch but one packet in it, which is too big, as the
// sendmmsg writers do.
type tooBigConn struct {
	batchConn
	err error
}

func (c *tooBigConn) WritePacketBatch(buffers []*buf.Buffer, destinations []M.Socksaddr) error {
	_ = c.batchConn.WritePacketBatch(buffers, destinations)
	return c.err
}

// An unidentified conn counts a batch whose writer skipped a packet too big
// but sent the rest, and not one whose only packet was too big or that
// failed outright.
func TestUnidentifiedPacketConnCountsPartlySentBatch(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	sdkotel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	SetupMetricsManager(geo.NoLookup{}, "")
	tracker := NewTracker(context.Background())
	defer tracker.Close()

	write := func(err error, sizes ...int) {
		t.Helper()
		under := &tooBigConn{err: err}
		conn := tracker.RoutedPacketConnection(context.Background(), under, adapter.InboundContext{}, nil, nil)
		w, ok := bufio.CreatePacketBatchWriter(conn)
		require.True(t, ok, "batch writer not passed through")
		require.ErrorIs(t, w.WritePacketBatch(packets(t, sizes...), make([]M.Socksaddr, len(sizes))), err)
	}
	write(syscall.EMSGSIZE, 100, 200)
	write(syscall.EMSGSIZE, 1000)
	write(syscall.ECONNREFUSED, 4000, 5000)

	require.Eventually(t, func() bool {
		var rm metricdata.ResourceMetrics
		require.NoError(t, reader.Collect(context.Background(), &rm))
		return sumByDirection(rm, "proxy.unidentified.io")["transmit"] == 300
	}, 2e9, 1e7, "the partly sent batch wasn't counted, or a failed one was")
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	assert.Equal(t, int64(300), sumByDirection(rm, "proxy.unidentified.io")["transmit"])
}

// progressConn takes batches reporting each packet, as datacap's paced
// writer does while a device is throttled.
type progressConn struct {
	batchConn
}

func (c *progressConn) WritePacketBatchProgress(buffers []*buf.Buffer, destinations []M.Socksaddr, progress func()) error {
	for range buffers {
		progress()
	}
	return c.WritePacketBatch(buffers, destinations)
}

// Both metrics conns pass a pacing writer's per-packet progress up, so the
// timeout wrapper above them sees a long paced batch as active.
func TestPacketConnsForwardBatchProgress(t *testing.T) {
	tracker := NewTracker(context.Background())
	defer tracker.Close()
	conns := map[string]N.PacketConn{
		"metrics":      NewPacketConn(&progressConn{}, testAttributes(), tracker),
		"unidentified": tracker.RoutedPacketConnection(context.Background(), &progressConn{}, adapter.InboundContext{}, nil, nil),
	}
	for name, conn := range conns {
		w, ok := bufio.CreatePacketBatchWriter(conn)
		require.True(t, ok, name)
		progressed := 0
		// Empty packets track no bytes: the tracker's loop, which Close
		// doesn't wait for, would otherwise race the next test's setup.
		require.NoError(t, N.WritePacketBatchProgress(w, packets(t, 0, 0), []M.Socksaddr{{}, {}}, func() { progressed++ }), name)
		assert.Equal(t, 2, progressed, "%s didn't pass progress up", name)
	}
}
