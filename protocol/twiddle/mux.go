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
}

func newMuxConn(c buffersConn) *muxConn { return &muxConn{Conn: c, tw: c} }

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
