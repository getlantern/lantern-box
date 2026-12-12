package twiddle

import (
	"bytes"
	"context"
	"io"
	"sync"
	"testing"
	"time"

	M "github.com/sagernet/sing/common/metadata"
	"github.com/stretchr/testify/require"
)

// stuckClient is a client session whose first transport write blocks until
// release, with its pending buffer filled to the brim behind it, so any
// unbounded write waits for room. Frames for it are written to pw.
func stuckClient(t *testing.T) (cl *tmSession, pw *io.PipeWriter, release chan struct{}) {
	pr, pw := io.Pipe()
	release, started := make(chan struct{}), make(chan struct{})
	var c *hookConn
	c = newHookConn(pr, blockFirst(release, started, &c))
	go func() { _, _ = pw.Write(tmuxPreface) }()
	cl = newTmSession(c, c, c, true, tmClient{})
	t.Cleanup(func() { _ = cl.Close(); _ = pw.Close() })
	<-cl.confirmed
	go func() { _ = cl.writeControl(frPing, 0, 0) }()
	<-started
	return cl, pw, release
}

func fillPending(t *testing.T, s *tmSession) {
	d := newTmDgram(s, 999, true, M.ParseSocksaddr("192.0.2.1:443"))
	for {
		s.wmu.Lock()
		full := len(s.pend) > tmPendMax-70000
		s.wmu.Unlock()
		if full {
			// The rest, so the buffer is exactly full: nothing more fits.
			s.wmu.Lock()
			rest := tmPendMax - len(s.pend)
			s.wmu.Unlock()
			rest -= len(appendFrameHeader(nil, frDgram, d.id, uint64(rest)))
			_, err := d.Write(make([]byte, rest))
			require.NoError(t, err)
			return
		}
		_, err := d.Write(make([]byte, 60000))
		require.NoError(t, err)
	}
}

// Copilot 4898873304: a dial cancelled while its OPEN waits, for the open
// order or for room on a full tunnel, gives up with its context.
func TestTmuxOpenHonoursContext(t *testing.T) {
	cl, _, _ := stuckClient(t)
	fillPending(t, cl)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := cl.openStream(ctx, "a.example:1")
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Less(t, time.Since(start), 2*time.Second)

	cl.openSem <- struct{}{}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel2()
	_, err = cl.openDgram(ctx2, M.ParseSocksaddr("192.0.2.1:53"), true)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	<-cl.openSem
}

// Copilot 4898873341: a finite upload whose tail and ping sit in the socket
// buffer for several keepalive intervals after the last write keeps its
// session.
func TestTmuxKeepaliveSparesAnUploadsBufferedTail(t *testing.T) {
	old := tmKeepAlive
	tmKeepAlive = 30 * time.Millisecond
	t.Cleanup(func() { tmKeepAlive = old })
	pr, pw := io.Pipe()
	// The whole upload fits in the buffer at once; it drains over ~500ms.
	c := &bufferedUplink{hookConn: *newHookConn(pr, nil), pw: pw, rate: 400 << 10, bufSize: 1 << 20, last: time.Now()}
	go func() { _, _ = pw.Write(tmuxPreface) }()
	cl := newTmSession(c, c, c, true, tmClient{})
	t.Cleanup(func() { _ = cl.Close(); _ = pw.Close() })
	<-cl.confirmed
	st, err := cl.openStream(context.Background(), "a.example:1")
	require.NoError(t, err)
	_, err = st.Write(bytes.Repeat([]byte{'x'}, 200<<10))
	require.NoError(t, err)
	time.Sleep(700 * time.Millisecond)
	require.False(t, cl.IsClosed(), "an upload draining from the socket buffer was taken for a dead egress: %v", cl.err)
}

// slowTransport takes each write group in delay.
type slowTransport struct {
	hookConn
	delay time.Duration
}

func (c *slowTransport) WriteBuffers(bufs ...[]byte) (int, error) {
	time.Sleep(c.delay)
	n := 0
	for _, b := range bufs {
		n += len(b)
	}
	return n, nil
}

// Copilot 4898873363: a writer with a deadline does not wait out a transport
// write it cannot bound; once its frame is ordered it returns.
func TestTmuxWriteDeadlineNotHeldByTheTransport(t *testing.T) {
	c := &slowTransport{hookConn: *newHookConn(nil, nil), delay: 400 * time.Millisecond}
	s := newTmServerSession(c, c, c, tmClient{})
	s.preface = nil
	t.Cleanup(func() { _ = s.Close() })
	st := newTmStream(s, 1)
	require.NoError(t, st.SetWriteDeadline(time.Now().Add(50*time.Millisecond)))
	start := time.Now()
	_, err := st.Write([]byte("hello"))
	require.NoError(t, err)
	require.Less(t, time.Since(start), 200*time.Millisecond)
}

// Copilot 4898873383: a Read that crosses the credit threshold returns its
// data even when an upload has filled the tunnel.
func TestTmuxReadNotHeldByItsWindowUpdate(t *testing.T) {
	cl, pw, _ := stuckClient(t)
	// The stream's OPEN queues behind the stuck write.
	st, err := cl.openStream(context.Background(), "a.example:1")
	require.NoError(t, err)
	fillPending(t, cl)
	const total = 600 << 10
	go func() {
		chunk := make([]byte, 60000)
		for sent := 0; sent < total; sent += len(chunk) {
			n := min(len(chunk), total-sent)
			_, _ = pw.Write(append(appendFrameHeader(nil, frData, st.id, uint64(n)), chunk[:n]...))
		}
	}()
	done := make(chan error, 1)
	go func() {
		_, err := io.ReadFull(st, make([]byte, total))
		done <- err
	}()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("a read was held by its window update behind a full tunnel")
	}
}

// Copilot 4898873409: a writer waiting for room gives up when its stream is
// reset.
func TestTmuxResetWakesAWaitingWriter(t *testing.T) {
	cl, pw, _ := stuckClient(t)
	st, err := cl.openStream(context.Background(), "a.example:1")
	require.NoError(t, err)
	fillPending(t, cl)
	done := make(chan error, 1)
	go func() {
		_, err := st.Write(make([]byte, 60000))
		done <- err
	}()
	time.Sleep(50 * time.Millisecond)
	_, err = pw.Write(appendFrameHeader(nil, frRst, st.id, 0))
	require.NoError(t, err)
	select {
	case err := <-done:
		require.ErrorIs(t, err, errStreamReset)
	case <-time.After(3 * time.Second):
		t.Fatal("a reset stream's writer kept waiting for room")
	}
}

// byteConn records what is written to it.
type byteConn struct {
	hookConn
	mu  sync.Mutex
	out bytes.Buffer
}

func (c *byteConn) WriteBuffers(bufs ...[]byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, b := range bufs {
		c.out.Write(b)
		n += len(b)
	}
	return n, nil
}

// Copilot 4898873434: closing a flow whose write deadline has passed still
// tells the egress, so it frees the flow's slot.
func TestTmuxFlowCloseSendsResetPastItsDeadline(t *testing.T) {
	c := &byteConn{hookConn: *newHookConn(nil, nil)}
	s := newTmServerSession(c, c, c, tmClient{})
	s.preface = nil
	t.Cleanup(func() { _ = s.Close() })
	d := newTmDgram(s, 7, true, M.ParseSocksaddr("192.0.2.1:443"))
	s.mu.Lock()
	s.dgrams[7] = d
	s.mu.Unlock()
	require.NoError(t, d.SetWriteDeadline(time.Now().Add(-time.Second)))
	require.NoError(t, d.Close())
	rst := appendFrameHeader(nil, frRst, 7, 0)
	require.Eventually(t, func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return bytes.Contains(c.out.Bytes(), rst)
	}, 2*time.Second, time.Millisecond, "no RST for a flow closed past its write deadline")
}
