package datacap

import (
	"context"
	"io"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing/common/buf"
	"github.com/sagernet/sing/common/bufio"
	"github.com/sagernet/sing/common/canceler"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/getlantern/lantern-box/tracker/clientcontext"
)

// batchConn is a packet conn that takes batches, recording them.
type batchConn struct {
	N.PacketConn
	batches, bytes, singles int
	// tooBig makes WritePacket fail packets of this size with EMSGSIZE.
	tooBig int
}

func (c *batchConn) WritePacket(buffer *buf.Buffer, _ M.Socksaddr) error {
	defer buffer.Release()
	if c.tooBig > 0 && buffer.Len() == c.tooBig {
		return N.ErrPacketTooBig
	}
	c.singles++
	return nil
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

// While the device is throttled, a batch goes out packet by packet, each
// paced by the throttler, rather than held for the whole batch's turn and
// sent at once.
func TestPacketConnBatchThrottledPacketByPacket(t *testing.T) {
	throttler := NewThrottler(0)
	throttler.Enable(1 << 30) // throttled, but too fast to slow the test
	under := &batchConn{}
	c := newBatchTestConn(t, under, throttler)
	w, ok := bufio.CreatePacketBatchWriter(c)
	require.True(t, ok)

	bufs, dests := batchOf(t, 100, 200, 300)
	require.NoError(t, w.WritePacketBatch(bufs, dests))
	assert.Zero(t, under.batches, "a throttled batch went out as one write")
	assert.Equal(t, 3, under.singles)
	assert.Equal(t, int64(600), c.usage.pendingBytes())
}

// A throttle wait cut short by the connection closing fails the batch,
// which is released and never written.
func TestPacketConnBatchThrottleCancelled(t *testing.T) {
	throttler := NewThrottler(0)
	throttler.Enable(1) // a byte a second: any packet waits
	under := &batchConn{}
	c := newBatchTestConn(t, under, throttler)
	w, ok := bufio.CreatePacketBatchWriter(c)
	require.True(t, ok)

	c.cancel() // as Close does
	bufs, dests := batchOf(t, 500, 500)
	require.Error(t, w.WritePacketBatch(bufs, dests))
	assert.Zero(t, under.batches+under.singles, "packets whose wait was cut short were written")
}

// A batch whose buffers and destinations don't match is refused unwritten.
func TestPacketConnBatchMismatched(t *testing.T) {
	under := &batchConn{}
	w, ok := bufio.CreatePacketBatchWriter(newBatchTestConn(t, under, nil))
	require.True(t, ok)
	bufs, _ := batchOf(t, 100, 200)
	require.ErrorIs(t, w.WritePacketBatch(bufs, []M.Socksaddr{{}}), os.ErrInvalid)
	assert.Zero(t, under.batches)
}

// While throttled, a packet too big for the path is skipped and the rest of
// the batch still sent, as sing's own fallback batch writer does.
func TestPacketConnBatchThrottledSkipsTooBig(t *testing.T) {
	throttler := NewThrottler(0)
	throttler.Enable(1 << 30)
	under := &batchConn{tooBig: 9000}
	w, ok := bufio.CreatePacketBatchWriter(newBatchTestConn(t, under, throttler))
	require.True(t, ok)
	bufs, dests := batchOf(t, 100, 9000, 300)
	err := w.WritePacketBatch(bufs, dests)
	require.True(t, N.IsPacketTooBig(err), "got %v", err)
	assert.Equal(t, 2, under.singles, "the packets around the oversized one weren't sent")
}

// deadlineConn's reads wait out the read deadline, as a flow's reads do
// while it only downloads.
type deadlineConn struct {
	batchConn
	mu       sync.Mutex
	deadline time.Time
	stop     chan struct{}
}

func (c *deadlineConn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	c.deadline = t
	c.mu.Unlock()
	return nil
}

func (c *deadlineConn) ReadPacket(*buf.Buffer) (M.Socksaddr, error) {
	c.mu.Lock()
	wait := time.Until(c.deadline)
	c.mu.Unlock()
	select {
	case <-c.stop:
		return M.Socksaddr{}, io.EOF
	case <-time.After(wait):
		return M.Socksaddr{}, os.ErrDeadlineExceeded
	}
}

// A throttled batch that takes longer than the flow's idle timeout keeps the
// flow alive, as the same packets written one by one would: the timeout
// wrapper sing-box puts above the trackers sees each paced packet go out.
func TestPacketConnThrottledBatchKeepsTimeoutActive(t *testing.T) {
	const timeout = 150 * time.Millisecond
	throttler := NewThrottler(0)
	throttler.Enable(20_000) // the first 20 KB at once, then 1,000 bytes every 50 ms
	under := &deadlineConn{stop: make(chan struct{})}
	c := newBatchTestConn(t, under, throttler)
	ctx, conn := canceler.NewTimeoutPacketConn(context.Background(), c, timeout)
	w, ok := bufio.CreatePacketBatchWriter(conn)
	require.True(t, ok, "batch writer not passed through")

	read := make(chan error, 1)
	go func() {
		b := buf.New()
		defer b.Release()
		_, err := conn.ReadPacket(b)
		read <- err
	}()

	sizes := make([]int, 28)
	for i := range sizes {
		sizes[i] = 1000
	}
	bufs, dests := batchOf(t, sizes...)
	start := time.Now()
	require.NoError(t, w.WritePacketBatch(bufs, dests))
	require.Greater(t, time.Since(start), 2*timeout, "the batch was too quick to test the timeout")
	assert.Equal(t, 28, under.singles)
	assert.NoError(t, context.Cause(ctx), "the flow timed out during the batch")

	close(under.stop)
	assert.ErrorIs(t, <-read, io.EOF)
	assert.NoError(t, context.Cause(ctx))
}
