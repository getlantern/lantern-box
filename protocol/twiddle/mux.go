package twiddle

import (
	"encoding/binary"
	"io"
	"net"
	"sync"
	"time"

	"github.com/hashicorp/yamux"
)

func muxConfig() *yamux.Config {
	cfg := yamux.DefaultConfig()
	cfg.EnableKeepAlive = true
	cfg.KeepAliveInterval = 30 * time.Second
	cfg.ConnectionWriteTimeout = 10 * time.Second
	cfg.LogOutput = io.Discard
	return cfg
}

// serverMuxConfig is muxConfig without the egress's own keepalive. Each
// keepalive is a goroutine and a timer held for the session's lifetime,
// about 3.3 KB of an idle session's 32. What it was for -- noticing a
// client that vanished without closing -- serverIdleTimeout does instead,
// from the client's own keepalive pings, which the egress still answers.
func serverMuxConfig() *yamux.Config {
	cfg := muxConfig()
	cfg.EnableKeepAlive = false
	return cfg
}

// serverIdleTimeout is how long the egress waits to hear anything from a
// client before dropping its session. Every client pings every 30s
// (muxConfig, since yamux was introduced) and sends window updates while it
// receives, so a live session is never silent this long: it tolerates two
// missed pings. A client that vanished without closing is dropped 79-90s
// after it was last heard, against about 40s with the egress's own keepalive
// (a 30s ping plus a 10s write timeout); that is the price of the goroutine
// it saves. Without any bound it would hold its session, streams and
// upstream connections until TCP keepalive gave up, about 16 minutes on
// sing-box's defaults.
const serverIdleTimeout = 90 * time.Second

// closeGrace bounds how long closing an egress session may wait to write.
// When a client vanishes with data still queued for it, yamux's send loop is
// blocked in a socket write that will not finish for many minutes, and
// twiddle's Close, which sends a close_notify, waits behind it. A write
// deadline makes both fail so the session, its streams and their upstream
// connections are released. A var so tests can shorten it.
var closeGrace = 5 * time.Second

// socketCloseGrace bounds how long closing a session may wait in twiddle's
// Close: past it the socket under the twiddle conn is closed. Twiddle2's Close
// waits for what a start schedule left queued, which the write deadline does
// not reach, and twiddle gives up on that flush only once it stalls for half a
// minute or more, so a peer that reads slowly or not at all could otherwise
// hold the close for minutes. Twiddle's other waits in Close are at most 5s
// for the schedule to end and 5s for its close_notify, so a close that does no
// flush is never cut. One that does may be: then the socket can close during
// the flush or the close_notify, leaving a peer a truncated record, which is
// the price of a bounded close. A var so tests can shorten it.
var socketCloseGrace = 15 * time.Second

// idleSlack is the fraction of the idle timeout by which the read deadline
// may lag: Read pushes the deadline forward only once it is at least
// idle/idleSlack old, so a busy session does not reset a timer on every read.
// The session is dropped after between 7/8 and all of the idle timeout of
// silence.
const idleSlack = 8

// yamux v0.1.2's frame header: version, type, flags, stream ID, length.
const (
	yamuxHeaderLen = 12
	yamuxVersion   = 0
	yamuxTypeData  = 0
)

// buffersConn is the twiddle conn as muxConn needs it: WriteBuffers seals
// several buffers exactly as one Write of their concatenation, without joining
// them first.
type buffersConn interface {
	net.Conn
	WriteBuffers(bufs ...[]byte) (int, error)
}

// muxConn hands yamux's data frames to the twiddle conn whole.
//
// yamux's send loop writes a frame's 12-byte header and its body in two
// Writes, and twiddle shapes each Write into records of its own and flushes it
// to the socket on its own. muxConn holds a data header and passes it to
// WriteBuffers with the body that follows, so twiddle shapes each frame as one
// write, gathering both straight into the records it seals: nothing is copied
// to join them. That saves the header's socket write, unless its 12 bytes
// spill the frame's last record into a new 64 KiB write batch: a body that is
// a multiple of 64 KiB, or up to 11 bytes short of one, such as yamux's
// full-window 256 KiB frame, costs the same either way. (That edge follows
// from twiddle's 64 KiB writeBatch, 16 KiB maximum records and 21 bytes of
// record overhead; re-check it on a bump.) And a frame that fits in one of the
// shaper's bulk records (about 11 KiB from the egress, 13 KiB from a client)
// goes out as one record instead of a short header record followed by a body
// record.
//
// A larger frame still ends in a short record. The shaper cuts maximum-size
// records first and pads what is left, so a 32 KiB frame's 12 header bytes
// become a short record after the body instead of before it, with the same
// number of records and seals. On the egress, twiddle pads that record to one
// of the lengths a real server's short record after a run of maximum-size
// ones takes.
//
// Only a data header with a non-zero length is held, because only it is
// followed by a body. Window updates, pings, go-aways and empty data frames
// (SYN/FIN/RST) have no body and go out at once: holding one would stall a
// peer that is waiting on it.
//
// This rests on two properties of yamux v0.1.2's sendLoop (session.go): it is
// the only goroutine that writes to the conn, and it writes a data header and
// then that frame's body in the same pass. A send that times out after being
// queued still has its body written, because waitForSendErr copies the body
// rather than dropping it. TestYamuxOverMuxConnNeverSendsABareDataHeader runs
// real yamux to catch an upgrade that splits a frame differently; the timeout
// path is not exercised there, so re-read waitForSendErr on a yamux bump.
type muxConn struct {
	net.Conn
	// tw is the same conn as Conn. It is a named field, not embedded, so
	// WriteBuffers is not promoted: a caller using it directly would bypass mu
	// and could overtake a held header.
	tw   buffersConn
	mu   sync.Mutex
	held bool
	hdr  [yamuxHeaderLen]byte
	// bufs is the header and body handed to WriteBuffers. Kept here so the
	// call through the interface does not build, and allocate, a fresh slice
	// of them per frame.
	bufs [2][]byte

	// idle, when non-zero, bounds how long Read waits to hear from the peer:
	// past it the read fails and yamux closes the session. It also marks an
	// egress conn for Close. Set at construction and never changed, so Read
	// and Close, which run on different goroutines, both read it freely.
	idle time.Duration
	// raw is the socket under Conn, which Close closes once socketCloseGrace
	// is up if Conn's own Close has not returned by then. Nil leaves Close
	// unbounded but for the egress's write deadline.
	raw net.Conn
	// extended is when the read deadline was last pushed forward, and
	// unbounded records that the conn refused one. Only Read touches them,
	// and yamux's receive loop is the conn's only reader.
	extended  time.Time
	unbounded bool

	// prefix is the byte the egress read to tell yamux from tmux, handed
	// back to yamux's first read when hasPrefix is set.
	prefix    byte
	hasPrefix bool
}

// newMuxConn wraps c for yamux. raw is the socket under c, for Close.
func newMuxConn(c buffersConn, raw net.Conn) *muxConn { return &muxConn{Conn: c, tw: c, raw: raw} }

// newServerMuxConn is newMuxConn for the egress: a peer silent for idle is
// dropped. raw is the socket under c, for Close.
func newServerMuxConn(c buffersConn, idle time.Duration, raw net.Conn) *muxConn {
	return &muxConn{Conn: c, tw: c, idle: idle, raw: raw}
}

func (c *muxConn) Read(b []byte) (int, error) {
	if c.hasPrefix && len(b) > 0 {
		c.hasPrefix = false
		b[0] = c.prefix
		return 1, nil
	}
	if c.idle > 0 && !c.unbounded {
		if now := time.Now(); now.Sub(c.extended) >= c.idle/idleSlack {
			if err := c.Conn.SetReadDeadline(now.Add(c.idle)); err != nil {
				// A conn that cannot take a deadline keeps working, unbounded
				// as before this existed; a closed one fails in Read below.
				// Close still bounds its writes.
				c.unbounded = true
			}
			c.extended = now
		}
	}
	return c.Conn.Read(b)
}

// Close bounds how long an egress session's close may wait on a write, and
// any session's close in twiddle's Close: see closeGrace and socketCloseGrace.
func (c *muxConn) Close() error {
	if c.idle > 0 {
		_ = c.Conn.SetWriteDeadline(time.Now().Add(closeGrace))
	}
	return closeBounded(c.Conn, c.raw)
}

// closeBounded closes c, and closes raw, the socket under it, if c's Close
// has not returned once socketCloseGrace is up. A nil raw leaves c's Close
// unbounded.
func closeBounded(c io.Closer, raw net.Conn) error {
	if raw != nil {
		t := time.AfterFunc(socketCloseGrace, func() { raw.Close() })
		defer t.Stop()
	}
	return c.Close()
}

func (c *muxConn) Write(b []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.held {
		c.held = false
		c.bufs = [2][]byte{c.hdr[:], b}
		_, err := c.tw.WriteBuffers(c.bufs[:]...)
		c.bufs[1] = nil // do not keep the caller's body alive
		if err != nil {
			return 0, err
		}
		return len(b), nil
	}
	if len(b) == yamuxHeaderLen && b[0] == yamuxVersion && b[1] == yamuxTypeData &&
		binary.BigEndian.Uint32(b[8:12]) > 0 {
		copy(c.hdr[:], b)
		c.held = true
		return len(b), nil
	}
	return c.Conn.Write(b)
}
