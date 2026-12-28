package admission

import (
	"net"

	"github.com/sagernet/sing/common/buf"
	"github.com/sagernet/sing/common/bufio"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
)

// flowPacketConn is the connection of a registered packet flow. Unlike
// flowConn it is a sing read/write counter: a copy loop that reaches it
// unwraps it to the connection beneath, keeping that connection's batch and
// socket paths, and reports activity through the count function. Under a
// wrapper the copy loop does not unwrap, as the one the router puts on a
// flow to give it a UDP timeout where the connection keeps none itself, the
// relay goes through ReadPacket and WritePacket or the batch reader and
// writer made here, which pass batches through to the connection beneath.
//
// Only on those paths does the wrapper see a read deliver a packet and a
// write begin, so only there is a packet flow ever seen as stalled. A
// packet flow relayed through the connection beneath is not: it is active or
// idle, as before.
type flowPacketConn struct {
	N.PacketConn
	flow
}

// PacketConnHandshakeSuccess is the router's report that the flow's
// destination socket is open. Like flowConn.ConnHandshakeSuccess it records
// the socket and passes the report on.
//
// For a flow the registry has ended meanwhile it has the socket closed and
// reports no error. On an error the router would drop a packet flow without
// telling the inbound that it ended; with none it starts its relay, which
// ends at once on the closed socket and does tell it.
func (c *flowPacketConn) PacketConnHandshakeSuccess(remote net.PacketConn) error {
	if !c.setRemote(remote) {
		c.reg.closers.close(orphan{remote})
		return nil
	}
	return N.ReportPacketConnHandshakeSuccess(c.PacketConn, remote)
}

func (c *flowPacketConn) ReadPacket(buffer *buf.Buffer) (M.Socksaddr, error) {
	c.readBegins()
	destination, err := c.PacketConn.ReadPacket(buffer)
	c.readReturned(err == nil)
	return destination, err
}

func (c *flowPacketConn) WritePacket(buffer *buf.Buffer, destination M.Socksaddr) error {
	c.writeBegins()
	err := c.PacketConn.WritePacket(buffer, destination)
	c.writeReturned(err == nil)
	return err
}

// Close removes the flow from the registry, once, and forwards the close.
func (c *flowPacketConn) Close() error {
	c.release()
	return c.PacketConn.Close()
}

func (c *flowPacketConn) UnwrapPacketReader() (N.PacketReader, []N.CountFunc) {
	return c.PacketConn, []N.CountFunc{c.count}
}

func (c *flowPacketConn) UnwrapPacketWriter() (N.PacketWriter, []N.CountFunc) {
	return c.PacketConn, []N.CountFunc{c.count}
}

func (c *flowPacketConn) Upstream() any {
	return c.PacketConn
}

// CreatePacketBatchWriter passes batch writes through to the connection
// beneath, when it takes them.
func (c *flowPacketConn) CreatePacketBatchWriter() (N.PacketBatchWriter, bool) {
	w, ok := bufio.CreatePacketBatchWriter(c.PacketConn)
	if !ok {
		return nil, false
	}
	bw := &flowBatchWriter{flow: &c.flow, writer: w}
	bw.onProgress = bw.progressed
	return bw, true
}

// flowBatchWriter writes batches for one copy loop: like the batch writers
// beneath it, it is not for use by two goroutines at once.
type flowBatchWriter struct {
	flow   *flow
	writer N.PacketBatchWriter
	// progress is the caller's callback during a batch, and onProgress the
	// writer's own, made once so that a batch allocates nothing.
	progress   func()
	onProgress func()
}

func (w *flowBatchWriter) WritePacketBatch(buffers []*buf.Buffer, destinations []M.Socksaddr) error {
	return w.WritePacketBatchProgress(buffers, destinations, nil)
}

// WritePacketBatchProgress records activity as the batch is delivered, and
// passes the progress on to the caller, the timeout wrapper above. A writer
// beneath that paces its packets can take longer over a batch than a flow
// may sit idle, and reports each packet it has sent; one that does not report
// has the batch count once it is written. A batch that returns an error
// counts for the packets it reported and no others: an error says of no
// packet that it went out, not even the one for a packet too big for the
// path, which a writer returns after sending the rest of the batch or
// nothing of it.
//
// The batch is a write to the client that has not returned until it has, so
// the flow is stalled if it takes long without a packet reported: a paced
// batch that reports its packets is not.
func (w *flowBatchWriter) WritePacketBatchProgress(buffers []*buf.Buffer, destinations []M.Socksaddr, progress func()) error {
	w.progress = progress
	w.flow.writeBegins()
	err := N.WritePacketBatchProgress(w.writer, buffers, destinations, w.onProgress)
	w.flow.writeReturned(err == nil)
	w.progress = nil
	return err
}

func (w *flowBatchWriter) progressed() {
	w.flow.touch()
	// The write goes on, from here.
	w.flow.writeBegins()
	if w.progress != nil {
		w.progress()
	}
}

// CreatePacketBatchReadWaiter passes batch reads through to the connection
// beneath, when it can give them.
func (c *flowPacketConn) CreatePacketBatchReadWaiter() (N.PacketBatchReadWaiter, bool) {
	r, ok := bufio.CreatePacketBatchReadWaiter(c.PacketConn)
	if !ok {
		return nil, false
	}
	return &flowBatchReader{flow: &c.flow, reader: r}, true
}

type flowBatchReader struct {
	flow   *flow
	reader N.PacketBatchReadWaiter
}

func (r *flowBatchReader) InitializeReadWaiter(options N.ReadWaitOptions) (needCopy bool) {
	return r.reader.InitializeReadWaiter(options)
}

func (r *flowBatchReader) WaitReadPackets() ([]*buf.Buffer, []M.Socksaddr, error) {
	r.flow.readBegins()
	buffers, destinations, err := r.reader.WaitReadPackets()
	r.flow.readReturned(err == nil)
	return buffers, destinations, err
}

// refusedPacketConn is the connection of a refused packet flow. Like
// refusedConn it fails every read and write itself, hides the connection
// beneath and has the destination socket the router opens closed.
type refusedPacketConn struct {
	N.PacketConn
	reg *Registry
}

func (c *refusedPacketConn) PacketConnHandshakeSuccess(remote net.PacketConn) error {
	c.reg.closers.close(orphan{remote})
	return nil
}

func (c *refusedPacketConn) ReadPacket(*buf.Buffer) (M.Socksaddr, error) {
	return M.Socksaddr{}, net.ErrClosed
}

func (c *refusedPacketConn) WritePacket(buffer *buf.Buffer, _ M.Socksaddr) error {
	buffer.Release()
	return net.ErrClosed
}
