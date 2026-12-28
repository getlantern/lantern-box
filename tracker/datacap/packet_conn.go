package datacap

import (
	"context"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing/common/buf"
	"github.com/sagernet/sing/common/bufio"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"

	"github.com/getlantern/lantern-box/tracker/clientcontext"
)

// PacketConn wraps a sing-box network.PacketConn and tracks data consumption for datacap reporting.
type PacketConn struct {
	// A UDP association can carry several destinations; do not apply one
	// connection-level hostname to all packets. Its bytes count as unknown,
	// and no UDP connection count is inferred.
	trafficCategory string
	N.PacketConn
	ctx    context.Context
	cancel context.CancelFunc
	client *Client
	logger log.ContextLogger

	clientInfo clientcontext.ClientInfo

	usage        *deviceUsage
	reporter     *Reporter
	ownsReporter bool
	closed       atomic.Bool

	// Throttling
	throttler *Throttler
	// throttleWait is told of the throttle waits of writes: see
	// ObserveThrottle.
	throttleWait func(waiting bool)

	// pending holds the rest of a batch read while throttled, handed out a
	// packet at a time. A packet handed out belongs to the copy loop.
	pendingMu           sync.Mutex
	pending             []*buf.Buffer
	pendingDestinations []M.Socksaddr
}

// PacketConnConfig holds configuration for creating a datacap-tracked packet connection.
type PacketConnConfig struct {
	TrafficCategories bool
	Conn              N.PacketConn
	Client            *Client
	Logger            log.ContextLogger
	ClientInfo        clientcontext.ClientInfo
	// Reporter aggregates usage with the device's other connections. When
	// nil, the connection gets its own reporter, flushing every
	// ReportInterval and once more on Close.
	Reporter       *Reporter
	ReportInterval time.Duration
	Throttler      *Throttler // Shared throttler from registry
}

// NewPacketConn creates a new datacap-tracked packet connection wrapper.
func NewPacketConn(config PacketConnConfig) *PacketConn {
	ctx, cancel := context.WithCancel(context.Background())

	reporter, owns := config.Reporter, false
	if reporter == nil {
		reporter = NewReporter(config.Client, config.Logger, config.ReportInterval)
		owns = true
	}

	usage := reporter.acquire(config.ClientInfo, config.Throttler)
	category := ""
	if config.TrafficCategories {
		category = "unknown"
	}
	return &PacketConn{
		trafficCategory: category,
		PacketConn:      config.Conn,
		ctx:             ctx,
		cancel:          cancel,
		client:          config.Client,
		logger:          config.Logger,
		clientInfo:      config.ClientInfo,
		usage:           usage,
		reporter:        reporter,
		ownsReporter:    owns,
		throttler:       usage.throttler,
	}
}

// ReadPacket tracks bytes received from packet reading and applies throttling.
func (c *PacketConn) ReadPacket(buffer *buf.Buffer) (destination M.Socksaddr, err error) {
	dest, err := c.PacketConn.ReadPacket(buffer)
	if err != nil {
		return dest, err
	}

	if buffer.Len() > 0 {
		c.usage.addBytes(int64(buffer.Len()), c.trafficCategory)

		// Apply throttling after read (token bucket wait)
		if c.throttler.IsEnabled() {
			if waitErr := c.throttler.WaitRead(c.ctx, buffer.Len()); waitErr != nil {
				// Context cancelled, but we already read the data
				return dest, waitErr
			}
		}
	}
	return dest, nil
}

// WritePacket tracks bytes sent from packet writing and applies throttling.
func (c *PacketConn) WritePacket(buffer *buf.Buffer, destination M.Socksaddr) error {
	packetSize := buffer.Len()

	if packetSize > 0 {
		c.usage.addBytes(int64(packetSize), c.trafficCategory)

		// Apply throttling before write (token bucket wait)
		if c.throttler.IsEnabled() {
			if waitErr := waitWrite(c.ctx, c.throttler, packetSize, c.throttleWait); waitErr != nil {
				buffer.Release() // WritePacket owns it
				return waitErr
			}
		}
	}

	return c.PacketConn.WritePacket(buffer, destination)
}

// ObserveThrottle is Conn.ObserveThrottle for a packet connection, whose
// packets wait on the throttle before they are written, one by one in a
// batch too.
func (c *PacketConn) ObserveThrottle(observer func(waiting bool)) {
	c.throttleWait = observer
}

// CreatePacketBatchWriter passes batch writes through to the connection
// beneath, when it takes them, so a burst of packets can go out in one
// write. A batch is counted as WritePacket counts each packet; while the
// device is throttled, its packets go out one by one, each paced.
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

// WritePacketBatchProgress calls progress after each packet written. A
// throttled batch can take longer than the flow's idle timeout, so the
// timeout wrapper above needs each packet, not only the end of the batch.
func (w *packetBatchWriter) WritePacketBatchProgress(buffers []*buf.Buffer, destinations []M.Socksaddr, progress func()) error {
	if len(destinations) != len(buffers) {
		buf.ReleaseMulti(buffers)
		return os.ErrInvalid
	}
	c := w.conn
	if c.throttler.IsEnabled() {
		// Packet by packet, each waiting its own turn: one wait for the
		// whole batch would hold every packet in it until the last one's
		// turn and then send them at once, a stall and a burst instead of
		// the pace the throttle sets.
		// A packet too big for the path is skipped, the rest still sent,
		// as sing's own fallback batch writer does.
		var tooBig error
		for i, buffer := range buffers {
			if err := c.WritePacket(buffer, destinations[i]); err != nil {
				if N.IsPacketTooBig(err) {
					tooBig = err
					continue
				}
				buf.ReleaseMulti(buffers[i+1:])
				return err
			}
			if progress != nil {
				progress()
			}
		}
		return tooBig
	}
	total := 0
	for _, buffer := range buffers {
		total += buffer.Len()
	}
	if total > 0 {
		c.usage.addBytes(int64(total), c.trafficCategory)
	}
	return N.WritePacketBatchProgress(w.writer, buffers, destinations, progress)
}

// CreatePacketBatchReadWaiter passes batch reads through to the connection
// beneath, when it can give them, so a burst read at once can be written
// out in one batch. A batch is counted as ReadPacket counts each packet;
// while the device is throttled, its packets are handed out one by one,
// each after its own wait, as ReadPacket paces them.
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
	c := r.conn
	if buffer, destination, ok := c.popPending(); ok {
		return c.pace(buffer, destination)
	}
	buffers, destinations, err := r.reader.WaitReadPackets()
	if err != nil {
		return nil, nil, err
	}
	if !c.throttler.IsEnabled() {
		total := 0
		for _, buffer := range buffers {
			total += buffer.Len()
		}
		if total > 0 {
			c.usage.addBytes(int64(total), c.trafficCategory)
		}
		return buffers, destinations, nil
	}
	if !c.holdPending(buffers[1:], destinations[1:]) {
		buf.ReleaseMulti(buffers)
		return nil, nil, net.ErrClosed
	}
	return c.pace(buffers[0], destinations[0])
}

// holdPending keeps the rest of a throttled batch for the reads after,
// unless the connection has closed.
func (c *PacketConn) holdPending(buffers []*buf.Buffer, destinations []M.Socksaddr) bool {
	c.pendingMu.Lock()
	defer c.pendingMu.Unlock()
	if c.closed.Load() {
		return false
	}
	c.pending = append(c.pending, buffers...)
	c.pendingDestinations = append(c.pendingDestinations, destinations...)
	return true
}

// popPending takes the first packet held from a throttled batch.
func (c *PacketConn) popPending() (*buf.Buffer, M.Socksaddr, bool) {
	c.pendingMu.Lock()
	defer c.pendingMu.Unlock()
	if len(c.pending) == 0 {
		return nil, M.Socksaddr{}, false
	}
	buffer, destination := c.pending[0], c.pendingDestinations[0]
	c.pending[0], c.pendingDestinations[0] = nil, M.Socksaddr{}
	c.pending, c.pendingDestinations = c.pending[1:], c.pendingDestinations[1:]
	return buffer, destination, true
}

// releasePending releases the packets held from a throttled batch. The
// copy loop can stop reading with some held, when its write fails, so
// Close releases them too.
func (c *PacketConn) releasePending() {
	c.pendingMu.Lock()
	defer c.pendingMu.Unlock()
	buf.ReleaseMulti(c.pending)
	c.pending, c.pendingDestinations = nil, nil
}

// pace hands out one packet of a throttled batch, counted and paced as
// ReadPacket counts and paces it.
func (c *PacketConn) pace(buffer *buf.Buffer, destination M.Socksaddr) ([]*buf.Buffer, []M.Socksaddr, error) {
	if n := buffer.Len(); n > 0 {
		c.usage.addBytes(int64(n), c.trafficCategory)
		if c.throttler.IsEnabled() {
			if err := c.throttler.WaitRead(c.ctx, n); err != nil {
				buffer.Release()
				c.releasePending()
				return nil, nil, err
			}
		}
	}
	return []*buf.Buffer{buffer}, []M.Socksaddr{destination}, nil
}

// Close releases the connection's usage and closes the underlying packet
// connection. Its last bytes go out with the reporter's next flush, or right
// away when the connection owns its reporter.
func (c *PacketConn) Close() error {
	if c.closed.Swap(true) {
		return nil // Already closed
	}

	// Cancel context to release throttle waits
	c.cancel()
	c.releasePending()

	err := c.PacketConn.Close()
	c.reporter.release(c.usage)
	if c.ownsReporter {
		c.reporter.Close()
	}
	return err
}

// sendReport flushes the reporter's pending usage now.
func (c *PacketConn) sendReport() {
	c.reporter.flush(context.Background())
}

// GetStatus queries the sidecar for current data cap status.
func (c *PacketConn) GetStatus() (*DataCapStatus, error) {
	// Skip if client is nil (datacap disabled)
	if c.client == nil {
		return nil, nil
	}

	// Use the client's configured timeout for consistency
	timeout := c.client.httpClient.Timeout
	if timeout == 0 {
		timeout = 5 * time.Second // Fallback if client has no timeout set
	}
	statusCtx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	return c.client.GetDataCapStatus(statusCtx, c.clientInfo.DeviceID)
}

// GetBytesConsumed returns the bytes of this connection's device not yet
// accepted by the sidecar.
func (c *PacketConn) GetBytesConsumed() int64 {
	return c.usage.pendingBytes()
}

func (c *PacketConn) Upstream() any {
	return c.PacketConn
}
