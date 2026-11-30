package datacap

import (
	"testing"

	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing/common/buf"
	"github.com/sagernet/sing/common/bufio"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/getlantern/lantern-box/tracker/clientcontext"
)

// batchConn is a packet conn that takes batches, recording them.
type batchConn struct {
	N.PacketConn
	batches, bytes int
}

func (c *batchConn) WritePacketBatch(buffers []*buf.Buffer, _ []M.Socksaddr) error {
	c.batches++
	for _, b := range buffers {
		c.bytes += b.Len()
	}
	buf.ReleaseMulti(buffers)
	return nil
}

func batchOf(t *testing.T, sizes ...int) ([]*buf.Buffer, []M.Socksaddr) {
	t.Helper()
	var bufs []*buf.Buffer
	var dests []M.Socksaddr
	for _, n := range sizes {
		b := buf.New()
		_, err := b.Write(make([]byte, n))
		require.NoError(t, err)
		bufs = append(bufs, b)
		dests = append(dests, M.ParseSocksaddr("1.2.3.4:443"))
	}
	return bufs, dests
}

func newBatchTestConn(t *testing.T, under N.PacketConn, throttler *Throttler) *PacketConn {
	t.Helper()
	reporter := NewReporter(nil, log.NewNOPFactory().Logger(), 0)
	t.Cleanup(reporter.Close)
	c := NewPacketConn(PacketConnConfig{
		Conn:       under,
		Logger:     log.NewNOPFactory().Logger(),
		ClientInfo: clientcontext.ClientInfo{DeviceID: "device-batch"},
		Reporter:   reporter,
		Throttler:  throttler,
	})
	return c
}

// A batch passes through to the conn beneath in one write, and its bytes
// are counted toward the device's usage as its packets would be.
func TestPacketConnBatchCounted(t *testing.T) {
	under := &batchConn{}
	c := newBatchTestConn(t, under, nil)
	w, ok := bufio.CreatePacketBatchWriter(c)
	require.True(t, ok, "batch writer not passed through")

	bufs, dests := batchOf(t, 100, 200, 300)
	require.NoError(t, w.WritePacketBatch(bufs, dests))
	assert.Equal(t, 1, under.batches)
	assert.Equal(t, 600, under.bytes)
	assert.Equal(t, int64(600), c.usage.pendingBytes())
}

// With throttling on, a batch waits on the throttler as its packets would;
// a wait cut short by the connection closing fails the batch, which is
// released and never written.
func TestPacketConnBatchThrottled(t *testing.T) {
	throttler := NewThrottler(0)
	throttler.Enable(1) // a byte a second: any batch waits
	under := &batchConn{}
	c := newBatchTestConn(t, under, throttler)
	w, ok := bufio.CreatePacketBatchWriter(c)
	require.True(t, ok)

	c.cancel() // as Close does
	bufs, dests := batchOf(t, 500)
	require.Error(t, w.WritePacketBatch(bufs, dests))
	assert.Zero(t, under.batches, "a batch whose wait was cut short was written")
}
