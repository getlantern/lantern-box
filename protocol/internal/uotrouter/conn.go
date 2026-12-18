package uotrouter

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sagernet/sing/common"
	"github.com/sagernet/sing/common/buf"
	E "github.com/sagernet/sing/common/exceptions"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/common/uot"
)

// serverConn is sing's uot.Conn for the server end of a UoT stream: the same
// UoT v2 framing on the wire, read and written in batches.
//
// sing's conn reads each datagram from the stream in four or five small reads
// (address family, address, port, length, payload), each a lock and a copy in
// the stream beneath. This one fills a buffer from the stream once and parses
// every whole datagram in it, so the relay can hand a run of them to sendmmsg,
// and frames a batch from the destination into one stream write.
//
// It keeps its own idle timeout (Timeout and SetTimeout), so sing-box's
// canceler uses it as it is rather than wrapping it in a conn that hides the
// batch read.
type serverConn struct {
	stream      net.Conn
	isConnect   bool
	destination M.Socksaddr

	// Read side, used by one reader at a time.
	rbuf    []byte
	r, w    int
	options N.ReadWaitOptions
	batch   []*buf.Buffer
	dests   []M.Socksaddr

	timeout atomic.Int64 // ns; 0 is none
	// active is when the last whole datagram went either way, as an offset
	// from base, so idleness is timed on the monotonic clock.
	base   time.Time
	active atomic.Int64

	// deadlineMu orders the read deadlines set on the stream: the idle
	// deadline the reader sets and the one a caller sets with SetReadDeadline.
	deadlineMu   sync.Mutex
	idleDeadline time.Time // reader's, zero when no timeout
	userDeadline time.Time // caller's, zero when none

	wmu  sync.Mutex
	wbuf []byte
}

var (
	_ N.PacketConn            = (*serverConn)(nil)
	_ N.PacketBatchWriter     = (*serverConn)(nil)
	_ N.PacketBatchReadWaiter = (*serverConn)(nil)
)

const (
	// readBufferSize holds a burst of full-size datagrams, as much as the
	// packet buffer sing's copy loop holds per read for uot.Conn. A datagram
	// too big for it grows the buffer.
	readBufferSize = buf.UDPBufferSize + 512
	// maxBatch bounds a batch read.
	maxBatch = 64
	// writeChunk bounds one stream write of a batch.
	writeChunk = 64 << 10
	// maxFrame is the largest UoT frame: an FQDN address and a 64 KiB
	// datagram.
	maxFrame = 1 + 1 + 255 + 2 + 2 + 65535
)

func newServerConn(stream net.Conn, request uot.Request) *serverConn {
	c := &serverConn{stream: stream, isConnect: request.IsConnect, destination: request.Destination, base: time.Now()}
	c.touch()
	return c
}

// touch records a whole datagram going either way now. The reader and a
// writer touch concurrently, so it only ever moves the time on.
func (c *serverConn) touch() {
	now := int64(time.Since(c.base))
	for {
		last := c.active.Load()
		if now <= last || c.active.CompareAndSwap(last, now) {
			return
		}
	}
}

// idleFor is how long since the last whole datagram either way.
func (c *serverConn) idleFor() time.Duration {
	return time.Since(c.base) - time.Duration(c.active.Load())
}

// Timeout and SetTimeout make the conn a canceler.PacketConn: an association
// silent both ways for the timeout ends with its next read. A stream without
// read deadlines can't time out a read, so the canceler must wrap the conn.
func (c *serverConn) Timeout() time.Duration { return time.Duration(c.timeout.Load()) }

func (c *serverConn) SetTimeout(timeout time.Duration) bool {
	c.deadlineMu.Lock()
	defer c.deadlineMu.Unlock()
	previous := c.idleDeadline
	c.idleDeadline = time.Time{}
	if timeout > 0 {
		c.idleDeadline = c.idleFrom(timeout)
	}
	// A blocked read keeps the caller's deadline and gets the new idle one.
	if err := c.stream.SetReadDeadline(c.effectiveDeadline()); err != nil {
		c.idleDeadline = previous
		return false
	}
	c.timeout.Store(int64(timeout))
	return true
}

func (c *serverConn) SetReadDeadline(t time.Time) error {
	c.deadlineMu.Lock()
	defer c.deadlineMu.Unlock()
	c.userDeadline = t
	return c.stream.SetReadDeadline(c.effectiveDeadline())
}

// effectiveDeadline is the earlier of the idle and caller's deadlines. Call
// with deadlineMu held.
func (c *serverConn) effectiveDeadline() time.Time {
	switch {
	case c.idleDeadline.IsZero():
		return c.userDeadline
	case c.userDeadline.IsZero() || c.idleDeadline.Before(c.userDeadline):
		return c.idleDeadline
	default:
		return c.userDeadline
	}
}

// idleFrom is when the association goes idle for timeout t: t after the
// last whole datagram either way. A fragment of a datagram doesn't count.
func (c *serverConn) idleFrom(t time.Duration) time.Time {
	return c.base.Add(time.Duration(c.active.Load()) + t)
}

// pushIdleDeadline moves the idle deadline to a timeout after the last
// datagram when that has moved an eighth of the timeout on, so a busy
// association does not reset a timer per read.
func (c *serverConn) pushIdleDeadline() {
	c.deadlineMu.Lock()
	defer c.deadlineMu.Unlock()
	t := time.Duration(c.timeout.Load())
	if t <= 0 {
		if !c.idleDeadline.IsZero() {
			c.idleDeadline = time.Time{}
			_ = c.stream.SetReadDeadline(c.effectiveDeadline())
		}
		return
	}
	idle := c.idleFrom(t)
	if c.idleDeadline.IsZero() || idle.Before(c.idleDeadline) || idle.Sub(c.idleDeadline) >= t/8 {
		c.idleDeadline = idle
		_ = c.stream.SetReadDeadline(c.effectiveDeadline())
	}
}

// deadlineExpired reports whether a deadline error ends the read: the
// caller's deadline passed, or the association has been idle both ways for
// the timeout.
func (c *serverConn) deadlineExpired(now time.Time) bool {
	c.deadlineMu.Lock()
	defer c.deadlineMu.Unlock()
	c.idleDeadline = time.Time{}
	if !c.userDeadline.IsZero() && !now.Before(c.userDeadline) {
		return true
	}
	t := time.Duration(c.timeout.Load())
	if t > 0 && c.idleFor() >= t {
		return true
	}
	// The deadline that fired is no longer in force: the association was
	// active, or SetTimeout or SetReadDeadline replaced it after the stream
	// armed its timer (yamux can still fire the old one). Re-arm the stream
	// with the current deadline and read again.
	_ = c.stream.SetReadDeadline(c.effectiveDeadline())
	return false
}

// fill reads more of the stream, compacting first, and growing the buffer
// when need, the bytes the next frame takes, does not fit.
func (c *serverConn) fill(need int) error {
	if c.rbuf == nil {
		c.rbuf = make([]byte, readBufferSize)
	}
	if c.r > 0 {
		c.w = copy(c.rbuf, c.rbuf[c.r:c.w])
		c.r = 0
	}
	if need > len(c.rbuf) {
		grown := make([]byte, need)
		c.w = copy(grown, c.rbuf[:c.w])
		c.rbuf = grown
	}
	for {
		c.pushIdleDeadline()
		n, err := c.stream.Read(c.rbuf[c.w:])
		c.w += n
		if n > 0 {
			return nil
		}
		if err == nil {
			continue
		}
		if isTimeout(err) && !c.deadlineExpired(time.Now()) {
			continue
		}
		return err
	}
}

// isTimeout reports whether err is a read deadline passing. Streams that
// aren't sockets, such as yamux's, report it with their own net.Error rather
// than os.ErrDeadlineExceeded.
func isTimeout(err error) bool {
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// next parses one datagram from the buffer. When the buffer does not hold a
// whole one, it reports how many bytes the frame needs, or how many more to
// read to find out.
func (c *serverConn) next() (payload []byte, destination M.Socksaddr, need int, err error) {
	b := c.rbuf[c.r:c.w]
	off := 0
	if c.isConnect {
		destination = c.destination
	} else {
		if len(b) < 2 {
			return nil, destination, 2, nil
		}
		var alen int
		switch b[0] {
		case 0x00:
			alen = 4
		case 0x01:
			alen = 16
		case 0x02:
			alen = 1 + int(b[1])
		default:
			return nil, destination, 0, fmt.Errorf("uot: unknown address family %d", b[0])
		}
		if len(b) < 1+alen+2+2 {
			return nil, destination, 1 + alen + 2 + 2, nil
		}
		switch b[0] {
		case 0x00:
			destination.Addr = netip.AddrFrom4([4]byte(b[1:5]))
		case 0x01:
			// sing's UoT reader unmaps an IPv4-mapped address, and route
			// rules and destination NAT compare against the IPv4 form.
			destination.Addr = netip.AddrFrom16([16]byte(b[1:17])).Unmap()
		case 0x02:
			destination = M.ParseSocksaddrHostPort(string(b[2:2+int(b[1])]), 0)
		}
		destination.Port = binary.BigEndian.Uint16(b[1+alen:])
		off = 1 + alen + 2
	}
	if len(b) < off+2 {
		return nil, destination, off + 2, nil
	}
	n := int(binary.BigEndian.Uint16(b[off:]))
	off += 2
	if len(b) < off+n {
		return nil, destination, off + n, nil
	}
	c.r += off + n
	return b[off : off+n], destination, 0, nil
}

func (c *serverConn) readOne() (payload []byte, destination M.Socksaddr, err error) {
	for {
		payload, destination, need, err := c.next()
		if err != nil || need == 0 {
			return payload, destination, err
		}
		if err := c.fill(need); err != nil {
			return nil, destination, err
		}
	}
}

func (c *serverConn) ReadPacket(buffer *buf.Buffer) (M.Socksaddr, error) {
	payload, destination, err := c.readOne()
	if err != nil {
		return destination, err
	}
	if len(payload) > buffer.FreeLen() {
		return destination, E.Cause(io.ErrShortBuffer, "UoT read")
	}
	common.Must1(buffer.Write(payload))
	c.touch()
	return destination, nil
}

func (c *serverConn) InitializeReadWaiter(options N.ReadWaitOptions) (needCopy bool) {
	c.options = options
	return false
}

// WaitReadPackets returns every whole datagram the stream has delivered,
// up to maxBatch, waiting for the first. A datagram too big for the
// buffers the copy loop asked for is dropped, as a socket drops one.
func (c *serverConn) WaitReadPackets() ([]*buf.Buffer, []M.Socksaddr, error) {
	clear(c.batch)
	c.batch, c.dests = c.batch[:0], c.dests[:0]
	for len(c.batch) == 0 {
		payload, destination, err := c.readOne()
		if err != nil {
			return nil, nil, err
		}
		for {
			buffer := c.options.NewPacketBuffer()
			if len(payload) > buffer.FreeLen() {
				buffer.Release()
			} else {
				common.Must1(buffer.Write(payload))
				c.options.PostReturn(buffer)
				c.batch = append(c.batch, buffer)
				c.dests = append(c.dests, destination)
			}
			if len(c.batch) == maxBatch {
				break
			}
			var need int
			// A malformed frame fails the next read, after this batch.
			if payload, destination, need, err = c.next(); err != nil || need != 0 {
				break
			}
		}
		c.touch()
	}
	return c.batch, c.dests, nil
}

func (c *serverConn) WritePacket(buffer *buf.Buffer, destination M.Socksaddr) error {
	return c.WritePacketBatch([]*buf.Buffer{buffer}, []M.Socksaddr{destination})
}

// WritePacketBatch frames the datagrams into as few stream writes as
// writeChunk allows. It releases the buffers.
func (c *serverConn) WritePacketBatch(buffers []*buf.Buffer, destinations []M.Socksaddr) error {
	defer buf.ReleaseMulti(buffers)
	if len(destinations) != len(buffers) {
		return os.ErrInvalid
	}
	if len(buffers) == 0 {
		return nil
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	w := c.wbuf[:0]
	for i, b := range buffers {
		if b.Len() > 0xffff {
			return fmt.Errorf("uot: datagram too long: %d", b.Len())
		}
		if len(w) > 0 && len(w)+b.Len()+1+1+255+2+2 > writeChunk {
			if _, err := c.stream.Write(w); err != nil {
				return err
			}
			// The rest of the batch can wait on the stream's flow control;
			// what has gone out is activity.
			c.touch()
			w = w[:0]
		}
		if !c.isConnect {
			var err error
			if w, err = appendAddr(w, destinations[i]); err != nil {
				return err
			}
		}
		w = binary.BigEndian.AppendUint16(w, uint16(b.Len()))
		w = append(w, b.Bytes()...)
	}
	_, err := c.stream.Write(w)
	if cap(w) <= writeChunk+maxFrame {
		c.wbuf = w[:0]
	}
	if err == nil {
		c.touch()
	}
	return err
}

func appendAddr(w []byte, d M.Socksaddr) ([]byte, error) {
	switch {
	case d.IsDomain():
		if len(d.Fqdn) > 255 {
			return w, fmt.Errorf("uot: fqdn too long")
		}
		w = append(w, 0x02, byte(len(d.Fqdn)))
		w = append(w, d.Fqdn...)
	case d.Addr.Is4() || d.Addr.Is4In6():
		a := d.Addr.Unmap().As4()
		w = append(w, 0x00)
		w = append(w, a[:]...)
	case d.Addr.Is6():
		a := d.Addr.As16()
		w = append(w, 0x01)
		w = append(w, a[:]...)
	default:
		return w, fmt.Errorf("uot: invalid destination %v", d)
	}
	return binary.BigEndian.AppendUint16(w, d.Port), nil
}

func (c *serverConn) Read(p []byte) (int, error) {
	payload, _, err := c.readOne()
	if err != nil {
		return 0, err
	}
	if len(p) < len(payload) {
		return 0, io.ErrShortBuffer
	}
	c.touch()
	return copy(p, payload), nil
}

func (c *serverConn) Write(p []byte) (int, error) {
	if err := c.WritePacket(buf.As(p), c.destination); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (c *serverConn) Close() error                       { return c.stream.Close() }
func (c *serverConn) LocalAddr() net.Addr                { return c.stream.LocalAddr() }
func (c *serverConn) RemoteAddr() net.Addr               { return c.destination }
func (c *serverConn) SetWriteDeadline(t time.Time) error { return c.stream.SetWriteDeadline(t) }

func (c *serverConn) SetDeadline(t time.Time) error {
	return errors.Join(c.SetReadDeadline(t), c.stream.SetWriteDeadline(t))
}

// Upstream is the stream, for code that looks beneath the conn (such as
// common.Cast); copy loops can't bypass the conn, which neither reads nor
// writes replaceably.
func (c *serverConn) Upstream() any { return c.stream }
