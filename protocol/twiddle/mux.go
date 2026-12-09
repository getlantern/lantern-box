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

// yamux v0.1.2's frame header: version, type, flags, stream ID, length.
const (
	yamuxHeaderLen = 12
	yamuxVersion   = 0
	yamuxTypeData  = 0
)

// maxPooledFrame bounds what a pooled combine buffer may keep: the largest
// frame yamux sends under muxConfig, whose stream window is yamux's default
// 256 KiB, so no frame it sends costs a fresh buffer. The pool is shared, so
// this is not held per session.
const maxPooledFrame = 256<<10 + yamuxHeaderLen

var frameBufs = sync.Pool{New: func() any {
	b := make([]byte, 0, 32<<10+yamuxHeaderLen)
	return &b
}}

// muxConn hands yamux's data frames to the twiddle conn whole.
//
// yamux's send loop writes a frame's 12-byte header and its body in two
// Writes, and twiddle shapes each Write into records of its own and flushes it
// to the socket on its own. muxConn holds a data header and sends it in front
// of the body that follows, so each frame is one twiddle Write. That saves the
// header's socket write, unless its 12 bytes spill the frame's last record into
// a new 64 KiB write batch: a body that is a multiple of 64 KiB, or up to 11
// bytes short of one, such as yamux's full-window 256 KiB frame, costs the
// same either way. (That edge follows from twiddle's 64 KiB writeBatch, 16 KiB
// maximum records and 21 bytes of record overhead; re-check it on a bump.) And a frame that fits in one of the shaper's bulk records (about
// 11 KiB from the egress, 13 KiB from a client) goes out as one record instead
// of a short header record followed by a body record.
//
// A larger frame still ends in a short record. The shaper cuts maximum-size
// records first and pads what is left, so a 32 KiB frame's 12 header bytes
// become a short record after the body instead of before it, with the same
// number of records and seals. Removing that tail is the shaper's job, in
// twiddle.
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
	mu   sync.Mutex
	held *[]byte
}

func newMuxConn(c net.Conn) *muxConn { return &muxConn{Conn: c} }

func (c *muxConn) Write(b []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.held != nil {
		buf := *c.held
		// Grow to exactly the frame: append would round the capacity up to a
		// size class, past maxPooledFrame, and a full-window frame's buffer
		// would never return to the pool.
		if need := len(buf) + len(b); cap(buf) < need {
			buf = append(make([]byte, 0, need), buf...)
		}
		buf = append(buf, b...)
		_, err := c.Conn.Write(buf)
		if cap(buf) <= maxPooledFrame {
			*c.held = buf[:0]
			frameBufs.Put(c.held)
		}
		c.held = nil
		if err != nil {
			return 0, err
		}
		return len(b), nil
	}
	if len(b) == yamuxHeaderLen && b[0] == yamuxVersion && b[1] == yamuxTypeData &&
		binary.BigEndian.Uint32(b[8:12]) > 0 {
		c.held = frameBufs.Get().(*[]byte)
		*c.held = append((*c.held)[:0], b...)
		return len(b), nil
	}
	return c.Conn.Write(b)
}
