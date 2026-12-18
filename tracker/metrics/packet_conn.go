package metrics

import (
	"os"
	"sync/atomic"
	"time"

	"github.com/sagernet/sing/common/buf"
	"github.com/sagernet/sing/common/bufio"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
)

// PacketConn wraps a sing-box network.PacketConn and tracks metrics such as bytes sent and received.
type PacketConn struct {
	N.PacketConn
	attrs     *attributes
	tracker   *MetricsTracker
	startTime time.Time
	rxBytes   atomic.Int64
	closed    atomic.Bool
}

// NewPacketConn creates a new PacketConn instance.
func NewPacketConn(conn N.PacketConn, attrs *attributes, tracker *MetricsTracker) N.PacketConn {
	tracker.register(attrs)
	return &PacketConn{
		PacketConn: conn,
		attrs:      attrs,
		tracker:    tracker,
		startTime:  time.Now(),
	}
}

// ReadPacket overrides network.PacketConn's ReadPacket method to track received bytes.
func (c *PacketConn) ReadPacket(buffer *buf.Buffer) (destination M.Socksaddr, err error) {
	dest, err := c.PacketConn.ReadPacket(buffer)
	if err != nil {
		return dest, err
	}
	c.attrs.notePacketDestination(dest)
	if buffer.Len() > 0 {
		c.rxBytes.Add(int64(buffer.Len()))
		c.tracker.TrackIO(rx, buffer.Len(), c.attrs)
	}
	return dest, nil
}

// WritePacket overrides network.PacketConn's WritePacket method to track sent bytes.
func (c *PacketConn) WritePacket(buffer *buf.Buffer, destination M.Socksaddr) error {
	c.attrs.notePacketDestination(destination)
	if buffer.Len() > 0 {
		c.tracker.TrackIO(tx, buffer.Len(), c.attrs)
	}
	return c.PacketConn.WritePacket(buffer, destination)
}

// Close mirrors Conn.Close: metrics once, then forward the close.
func (c *PacketConn) Close() error {
	if !c.closed.Swap(true) {
		// The session's duration ends now, not after the final flush.
		duration := time.Since(c.startTime).Milliseconds()
		c.tracker.release(c.attrs)
		c.tracker.Leave(duration, c.attrs)
		c.tracker.recordGoodput(c.rxBytes.Load(), duration, c.attrs)
	}
	return c.PacketConn.Close()
}

func (c *PacketConn) Upstream() any {
	return c.PacketConn
}

// CreatePacketBatchWriter passes batch writes through to the connection
// beneath, when it takes them, so a burst of packets can go out in one
// write (sing's copy loop writes batches only to a destination that can
// take them all the way down). The batch is tracked as WritePacket tracks
// each packet.
func (c *PacketConn) CreatePacketBatchWriter() (N.PacketBatchWriter, bool) {
	w, ok := bufio.CreatePacketBatchWriter(c.PacketConn)
	if !ok {
		return nil, false
	}
	return &packetBatchWriter{conn: c, writer: w}, true
}

type packetBatchWriter struct {
	conn   *PacketConn
	writer N.PacketBatchWriter
}

func (w *packetBatchWriter) WritePacketBatch(buffers []*buf.Buffer, destinations []M.Socksaddr) error {
	return w.WritePacketBatchProgress(buffers, destinations, nil)
}

// WritePacketBatchProgress passes a pacing writer's per-packet progress up
// from beneath, for the timeout wrapper above.
func (w *packetBatchWriter) WritePacketBatchProgress(buffers []*buf.Buffer, destinations []M.Socksaddr, progress func()) error {
	if len(destinations) != len(buffers) {
		buf.ReleaseMulti(buffers)
		return os.ErrInvalid
	}
	total := 0
	for i, buffer := range buffers {
		w.conn.attrs.notePacketDestination(destinations[i])
		total += buffer.Len()
	}
	if total > 0 {
		w.conn.tracker.TrackIO(tx, total, w.conn.attrs)
	}
	return N.WritePacketBatchProgress(w.writer, buffers, destinations, progress)
}

// CreatePacketBatchReadWaiter passes batch reads through to the connection
// beneath, when it can give them, so a burst read at once can be written
// out in one batch. The batch is tracked as ReadPacket tracks each packet.
func (c *PacketConn) CreatePacketBatchReadWaiter() (N.PacketBatchReadWaiter, bool) {
	r, ok := bufio.CreatePacketBatchReadWaiter(c.PacketConn)
	if !ok {
		return nil, false
	}
	return &packetBatchReader{conn: c, reader: r}, true
}

type packetBatchReader struct {
	conn   *PacketConn
	reader N.PacketBatchReadWaiter
}

func (r *packetBatchReader) InitializeReadWaiter(options N.ReadWaitOptions) (needCopy bool) {
	return r.reader.InitializeReadWaiter(options)
}

func (r *packetBatchReader) WaitReadPackets() ([]*buf.Buffer, []M.Socksaddr, error) {
	buffers, destinations, err := r.reader.WaitReadPackets()
	if err != nil {
		return nil, nil, err
	}
	c := r.conn
	total := 0
	for i, buffer := range buffers {
		c.attrs.notePacketDestination(destinations[i])
		total += buffer.Len()
	}
	if total > 0 {
		c.rxBytes.Add(int64(total))
		c.tracker.TrackIO(rx, total, c.attrs)
	}
	return buffers, destinations, nil
}
