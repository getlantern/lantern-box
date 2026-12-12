package metrics

import (
	"context"
	"io"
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

// queueConn is a packet conn whose reads come from bursts queued in
// advance: ReadPacket takes one packet, a batch read the rest of a burst.
type queueConn struct {
	N.PacketConn
	bursts [][]int
	dest   M.Socksaddr
}

func (c *queueConn) pop() (int, bool) {
	for len(c.bursts) > 0 && len(c.bursts[0]) == 0 {
		c.bursts = c.bursts[1:]
	}
	if len(c.bursts) == 0 {
		return 0, false
	}
	n := c.bursts[0][0]
	c.bursts[0] = c.bursts[0][1:]
	return n, true
}

func (c *queueConn) ReadPacket(buffer *buf.Buffer) (M.Socksaddr, error) {
	n, ok := c.pop()
	if !ok {
		return M.Socksaddr{}, io.EOF
	}
	_, err := buffer.Write(make([]byte, n))
	return c.dest, err
}

func (c *queueConn) CreatePacketBatchReadWaiter() (N.PacketBatchReadWaiter, bool) {
	return &queueReader{c}, true
}

type queueReader struct{ c *queueConn }

func (r *queueReader) InitializeReadWaiter(N.ReadWaitOptions) bool { return false }

func (r *queueReader) WaitReadPackets() ([]*buf.Buffer, []M.Socksaddr, error) {
	c := r.c
	n, ok := c.pop()
	if !ok {
		return nil, nil, io.EOF
	}
	var bufs []*buf.Buffer
	var dests []M.Socksaddr
	for {
		b := buf.New()
		_, _ = b.Write(make([]byte, n))
		bufs = append(bufs, b)
		dests = append(dests, c.dest)
		if len(c.bursts[0]) == 0 {
			return bufs, dests, nil
		}
		n, _ = c.pop()
	}
}

func readBatches(t *testing.T, conn N.PacketReader) (bytes, batches int) {
	t.Helper()
	r, ok := bufio.CreatePacketBatchReadWaiter(conn)
	require.True(t, ok, "batch reader not passed through")
	r.InitializeReadWaiter(N.ReadWaitOptions{})
	for {
		bufs, _, err := r.WaitReadPackets()
		if err != nil {
			return bytes, batches
		}
		batches++
		for _, b := range bufs {
			bytes += b.Len()
		}
		buf.ReleaseMulti(bufs)
	}
}

func readSingles(conn N.PacketReader) (bytes int) {
	for {
		b := buf.New()
		_, err := conn.ReadPacket(b)
		bytes += b.Len()
		b.Release()
		if err != nil {
			return bytes
		}
	}
}

func bursts() [][]int { return [][]int{{100, 200, 0}, {1200}, {1200, 1200, 64}} }

// Read in batches, a connection's received bytes are tracked as they are
// read one by one, and a packet from elsewhere marks it mixed.
func TestPacketConnBatchReadTracked(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	sdkotel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	SetupMetricsManager(geo.NoLookup{}, "")
	tracker := NewTracker(context.Background())
	defer func() { _ = tracker.Close() }()

	own := M.ParseSocksaddr("5.6.7.8:443")
	singleAttrs, batchAttrs := testAttributes(), testAttributes()
	singleAttrs.destination, batchAttrs.destination = own, own
	single := NewPacketConn(&queueConn{bursts: bursts(), dest: own}, singleAttrs, tracker).(*PacketConn)
	batched := NewPacketConn(&queueConn{bursts: bursts(), dest: own}, batchAttrs, tracker).(*PacketConn)

	want := readSingles(single)
	got, batches := readBatches(t, batched)
	assert.Equal(t, want, got)
	assert.Equal(t, 3, batches)
	assert.Equal(t, single.rxBytes.Load(), batched.rxBytes.Load())
	assert.Equal(t, int64(3964), batched.rxBytes.Load())
	assert.False(t, batchAttrs.destinationMixed.Load())
	require.Eventually(t, func() bool {
		var rm metricdata.ResourceMetrics
		require.NoError(t, reader.Collect(context.Background(), &rm))
		return sumByDirection(rm, "proxy.io")["receive"] == 2*3964
	}, 2e9, 1e7, "batches weren't tracked as received as their packets are")

	elsewhere := NewPacketConn(&queueConn{bursts: bursts(), dest: M.ParseSocksaddr("9.9.9.9:53")}, batchAttrs, tracker)
	readBatches(t, elsewhere)
	assert.True(t, batchAttrs.destinationMixed.Load(), "a packet from another destination didn't mark it mixed")

	// An unidentified connection's batch reads are counted as its packet
	// reads are. (Here, not in a test of its own: the tracker above reads
	// the instruments SetupMetricsManager would replace.)
	md := adapter.InboundContext{Inbound: "in", InboundType: "samizdat"}
	singleU := newUnidentifiedPacketConn(&queueConn{bursts: bursts()}, md)
	batchedU := newUnidentifiedPacketConn(&queueConn{bursts: bursts()}, md)
	want = readSingles(singleU)
	got, batches = readBatches(t, batchedU)
	assert.Equal(t, want, got)
	assert.Equal(t, 3, batches)
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	assert.Equal(t, int64(2*3964), sumByDirection(rm, "proxy.unidentified.io")["receive"])
}
