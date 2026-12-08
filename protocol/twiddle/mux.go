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

// maxPooledFrame bounds what a pooled combine buffer may keep. A larger frame
// is still combined, in a buffer that is then left to the GC, so one big frame
// does not pin its size in the pool.
const maxPooledFrame = 64<<10 + yamuxHeaderLen

var frameBufs = sync.Pool{New: func() any {
	b := make([]byte, 0, 32<<10+yamuxHeaderLen)
	return &b
}}

// muxConn hands yamux's data frames to the twiddle conn whole.
//
// yamux's send loop writes a frame's 12-byte header and its body in two
// Writes, and twiddle seals each Write into records of its own: so every data
// frame cost two seals and two socket writes, and the egress emitted a short
// header record before each data record, a size pattern no browser makes.
// muxConn holds a data header and sends it in front of the body that follows.
//
// Only a data header with a non-zero length is held, because only it is
// followed by a body. Window updates, pings, go-aways and empty data frames
// (SYN/FIN/RST) have no body and go out at once: holding one would stall a
// peer that is waiting on it.
//
// The send loop is yamux's only writer, so the held header is always followed
// by its own body. Should yamux drop a body -- v0.1.2 clears it when a send
// times out -- the header goes out in front of the next write, the same bytes
// in the same order that yamux would have written without muxConn.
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
		buf := append(*c.held, b...)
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
