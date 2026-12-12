package datacap

import (
	"errors"
	"io"
	"testing"
	"time"

	"github.com/sagernet/sing/common/buf"
	"github.com/sagernet/sing/common/bufio"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// queueConn is a packet conn whose reads come from bursts queued in
// advance: ReadPacket takes one packet, a batch read the rest of a burst.
type queueConn struct {
	N.PacketConn
	bursts [][]int
}

func (c *queueConn) ReadPacket(buffer *buf.Buffer) (M.Socksaddr, error) {
	for len(c.bursts) > 0 && len(c.bursts[0]) == 0 {
		c.bursts = c.bursts[1:]
	}
	if len(c.bursts) == 0 {
		return M.Socksaddr{}, io.EOF
	}
	n := c.bursts[0][0]
	c.bursts[0] = c.bursts[0][1:]
	_, err := buffer.Write(make([]byte, n))
	return M.ParseSocksaddr("1.2.3.4:443"), err
}

func (c *queueConn) CreatePacketBatchReadWaiter() (N.PacketBatchReadWaiter, bool) {
	return &queueReader{c}, true
}

type queueReader struct{ c *queueConn }

func (r *queueReader) InitializeReadWaiter(N.ReadWaitOptions) bool { return false }

func (r *queueReader) WaitReadPackets() ([]*buf.Buffer, []M.Socksaddr, error) {
	c := r.c
	for len(c.bursts) > 0 && len(c.bursts[0]) == 0 {
		c.bursts = c.bursts[1:]
	}
	if len(c.bursts) == 0 {
		return nil, nil, io.EOF
	}
	var bufs []*buf.Buffer
	var dests []M.Socksaddr
	for _, n := range c.bursts[0] {
		b := buf.New()
		_, _ = b.Write(make([]byte, n))
		bufs = append(bufs, b)
		dests = append(dests, M.ParseSocksaddr("1.2.3.4:443"))
	}
	c.bursts = c.bursts[1:]
	return bufs, dests, nil
}

// readAllSingly reads c packet by packet, returning the sizes read.
func readAllSingly(c *PacketConn) []int {
	var sizes []int
	for {
		b := buf.New()
		_, err := c.ReadPacket(b)
		if err != nil {
			b.Release()
			return sizes
		}
		sizes = append(sizes, b.Len())
		b.Release()
	}
}

// readAllBatched reads c in batches, returning the sizes read and the
// batches.
func readAllBatched(t *testing.T, c *PacketConn) (sizes []int, batches int) {
	t.Helper()
	r, ok := bufio.CreatePacketBatchReadWaiter(c)
	require.True(t, ok, "batch reader not passed through")
	r.InitializeReadWaiter(N.ReadWaitOptions{})
	for {
		bufs, dests, err := r.WaitReadPackets()
		if err != nil {
			return sizes, batches
		}
		require.Len(t, dests, len(bufs))
		batches++
		for _, b := range bufs {
			sizes = append(sizes, b.Len())
		}
		buf.ReleaseMulti(bufs)
	}
}

var testBursts = [][]int{{100, 200, 0, 300}, {1200}, {0}, {1200, 1200, 1200, 1200, 64}}

func copyBursts() [][]int {
	out := make([][]int, len(testBursts))
	for i, b := range testBursts {
		out[i] = append([]int(nil), b...)
	}
	return out
}

// Read in batches, a flow's packets and the bytes counted toward its
// device's usage are the same as read one by one.
func TestPacketConnBatchReadCountedAsSingles(t *testing.T) {
	single := newBatchTestConn(t, &queueConn{bursts: copyBursts()}, nil)
	wantSizes := readAllSingly(single)

	batched := newBatchTestConn(t, &queueConn{bursts: copyBursts()}, nil)
	sizes, batches := readAllBatched(t, batched)

	assert.Equal(t, wantSizes, sizes)
	assert.Equal(t, len(testBursts), batches, "bursts weren't read a batch each")
	assert.Equal(t, single.usage.pendingBytes(), batched.usage.pendingBytes())
	assert.Equal(t, int64(6664), batched.usage.pendingBytes())
}

// While the device is throttled, a batch read is handed out a packet at a
// time, each counted and then paced as ReadPacket paces it, not held for
// the batch's turn and released at once.
func TestPacketConnBatchReadThrottledPacketByPacket(t *testing.T) {
	throttler := NewThrottler(0)
	throttler.Enable(2000) // a full bucket of 2000 bytes, then 2000 B/s
	c := newBatchTestConn(t, &queueConn{bursts: [][]int{{2000, 500, 500, 500}}}, throttler)
	r, ok := bufio.CreatePacketBatchReadWaiter(c)
	require.True(t, ok)
	r.InitializeReadWaiter(N.ReadWaitOptions{})

	start := time.Now()
	var at []time.Duration
	for range 4 {
		bufs, _, err := r.WaitReadPackets()
		require.NoError(t, err)
		require.Len(t, bufs, 1, "a throttled batch was handed out whole")
		at = append(at, time.Since(start))
		buf.ReleaseMulti(bufs)
	}
	assert.Less(t, at[0], 150*time.Millisecond, "the first packet, within the bucket, waited")
	assert.Greater(t, at[1], 150*time.Millisecond, "the second packet wasn't paced")
	assert.Greater(t, at[3], 600*time.Millisecond, "the batch wasn't paced at the throttle's rate")
	assert.Equal(t, int64(3500), c.usage.pendingBytes())
}

// Throttling that starts mid-flow paces the batches read after it, and a
// flow read in batches is counted the same either way.
func TestPacketConnBatchReadThrottleEnabledMidFlow(t *testing.T) {
	throttler := NewThrottler(0)
	c := newBatchTestConn(t, &queueConn{bursts: [][]int{{100, 100}, {100, 100, 100}}}, throttler)
	r, ok := bufio.CreatePacketBatchReadWaiter(c)
	require.True(t, ok)
	r.InitializeReadWaiter(N.ReadWaitOptions{})

	bufs, _, err := r.WaitReadPackets()
	require.NoError(t, err)
	assert.Len(t, bufs, 2)
	buf.ReleaseMulti(bufs)

	throttler.Enable(1 << 30)
	for range 3 {
		bufs, _, err := r.WaitReadPackets()
		require.NoError(t, err)
		assert.Len(t, bufs, 1)
		buf.ReleaseMulti(bufs)
	}
	_, _, err = r.WaitReadPackets()
	require.ErrorIs(t, err, io.EOF)
	assert.Equal(t, int64(500), c.usage.pendingBytes())
}

// A throttle wait cut short by the connection closing fails the read; the
// rest of the batch is released, neither handed out nor counted.
func TestPacketConnBatchReadThrottleCancelled(t *testing.T) {
	throttler := NewThrottler(0)
	throttler.Enable(1) // a byte a second: any packet past the first byte waits
	c := newBatchTestConn(t, &queueConn{bursts: [][]int{{500, 500, 500}}}, throttler)
	r, ok := bufio.CreatePacketBatchReadWaiter(c)
	require.True(t, ok)
	r.InitializeReadWaiter(N.ReadWaitOptions{})

	c.cancel() // as Close does
	_, _, err := r.WaitReadPackets()
	require.Error(t, err)
	assert.Equal(t, int64(500), c.usage.pendingBytes(), "packets never handed out were counted")
	_, _, err = r.WaitReadPackets()
	require.ErrorIs(t, err, io.EOF, "packets left of a failed batch were handed out")
}

// Through sing's copy loop, a batch-capable source and destination relay
// bursts in batches, and the device is charged for every byte relayed.
func TestPacketConnBatchReadThroughCopyLoop(t *testing.T) {
	c := newBatchTestConn(t, &queueConn{bursts: copyBursts()}, nil)
	dst := &batchConn{}
	n, err := bufio.CopyPacket(dst, c)
	require.ErrorIs(t, err, io.EOF)
	assert.Equal(t, int64(6664), n)
	assert.Equal(t, 6664, dst.bytes)
	assert.Equal(t, len(testBursts), dst.batches)
	assert.Equal(t, int64(6664), c.usage.pendingBytes())
}

// recordingQueue is a queueConn that keeps the buffers its batch reads hand
// out, to check each is released, and closes.
type recordingQueue struct {
	queueConn
	handed []*buf.Buffer
}

func (c *recordingQueue) CreatePacketBatchReadWaiter() (N.PacketBatchReadWaiter, bool) {
	return c, true
}

func (c *recordingQueue) InitializeReadWaiter(N.ReadWaitOptions) bool { return false }

func (c *recordingQueue) WaitReadPackets() ([]*buf.Buffer, []M.Socksaddr, error) {
	bufs, dests, err := (&queueReader{&c.queueConn}).WaitReadPackets()
	c.handed = append(c.handed, bufs...)
	return bufs, dests, err
}

func (c *recordingQueue) Close() error { return nil }

// failingBatchConn fails every batch write.
type failingBatchConn struct{ batchConn }

func (c *failingBatchConn) WritePacketBatch(buffers []*buf.Buffer, _ []M.Socksaddr) error {
	buf.ReleaseMulti(buffers)
	return errors.New("write failed")
}

// When the copy loop's write fails mid-way through a throttled batch, it
// stops reading with the rest of the batch still held; closing the
// connection releases them.
func TestPacketConnBatchReadThrottledReleasedOnClose(t *testing.T) {
	throttler := NewThrottler(0)
	throttler.Enable(1 << 30)
	under := &recordingQueue{queueConn: queueConn{bursts: [][]int{{100, 100, 100, 100}}}}
	c := newBatchTestConn(t, under, throttler)

	_, err := bufio.CopyPacket(&failingBatchConn{}, c)
	require.Error(t, err)
	require.Len(t, under.handed, 4)
	require.NoError(t, c.Close())
	for i, b := range under.handed {
		assert.Zero(t, b.RawCap(), "buffer %d was never released", i)
	}
}
