// Package readwait keeps sing's relay loop from holding a full-size buffer on
// every idle connection it reads through a wrapper.
//
// The loop asks a source for a read waiter, which hands over a buffer once
// data has arrived. A source without one is read into a buffer the loop
// allocates before the read, 32 KiB at first and up to 64 KiB later, and an
// idle connection blocks in that read for as long as it is open. A
// connection wrapper that counts or limits what its Read returns is such a
// source. Returning a [Waiter] from its CreateReadWaiter keeps the reads on
// its Read and makes the buffer small while the stream is quiet.
package readwait

import (
	"errors"
	"io"

	"github.com/sagernet/sing/common/buf"
	N "github.com/sagernet/sing/common/network"
)

// quietSize is the buffer a quiet stream is read into. It holds the small
// writes of an interactive client, a TLS ClientHello among them, so those
// still reach the destination in one piece.
const quietSize = 4096

// Waiter reads a stream into buffers it sizes by what the stream last did. A
// read is small when it returns no more than a quiet buffer holds without
// filling the buffer it was given. Two small reads in a row make the stream
// quiet, and the first read that is not small ends that; when it filled a
// quiet buffer, what the source had left follows in the next read, into a
// buffer of the relay loop's size.
//
// One small read is not enough: the read after a filled quiet buffer returns
// the rest of that record, and a tunnel that carries TLS delivers each large
// record with a few bytes trailing in a record of their own. Going quiet on
// those would split every message or record that follows into two writes to
// the destination.
type Waiter struct {
	reader  io.Reader
	options N.ReadWaitOptions
	// quietRoom is the room for data in a quiet buffer. It is zero, and no
	// read is quiet, when the relay loop's own buffer is no larger than a
	// quiet one or the destination's headroom would leave one little room.
	quietRoom int
	quiet     bool
	lastSmall bool
}

var _ N.ReadWaiter = (*Waiter)(nil)

// New returns a Waiter that reads from reader. The first read uses a buffer
// of the relay loop's size, as a new connection's opening data is usually
// waiting already, and makes the stream quiet if it is small: a connection
// that opens with a small request and then idles has only that one read.
func New(reader io.Reader) *Waiter {
	return &Waiter{reader: reader, lastSmall: true}
}

func (w *Waiter) InitializeReadWaiter(options N.ReadWaitOptions) (needCopy bool) {
	w.options = options
	headroom := options.FrontHeadroom + options.RearHeadroom
	if headroom >= quietSize/2 || options.MTU > 0 && options.MTU+options.ReadOverhead+headroom <= quietSize {
		w.quietRoom = 0
	} else {
		w.quietRoom = quietSize - headroom
	}
	return false
}

// WaitReadBuffer blocks in the reader's Read for as long as the stream is
// idle, with every frame from here down held on the goroutine's stack, which
// the runtime sizes at up to four times what those frames take. The work
// around the read is in newBuffer and finish, kept out of line so that their
// locals and call arguments are not part of the frame parked here.
func (w *Waiter) WaitReadBuffer() (*buf.Buffer, error) {
	buffer := w.newBuffer()
	n, err := w.reader.Read(buffer.FreeBytes())
	return w.finish(buffer, n, err)
}

//go:noinline
func (w *Waiter) newBuffer() *buf.Buffer {
	if !w.quiet || w.quietRoom == 0 {
		return w.options.NewBuffer()
	}
	buffer := buf.NewSize(quietSize)
	buffer.Resize(w.options.FrontHeadroom, 0)
	buffer.Reserve(w.options.RearHeadroom)
	return buffer
}

//go:noinline
func (w *Waiter) finish(buffer *buf.Buffer, n int, err error) (*buf.Buffer, error) {
	if err != nil && !(n > 0 && errors.Is(err, io.EOF)) {
		buffer.Release()
		return nil, err
	}
	small := n != buffer.FreeLen() && n <= w.quietRoom
	w.quiet = small && w.lastSmall
	w.lastSmall = small
	buffer.Truncate(n)
	w.options.PostReturn(buffer)
	return buffer, nil
}
