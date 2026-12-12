package twiddle

import (
	"io"
	"net"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/sagernet/sing/common/buf"
	M "github.com/sagernet/sing/common/metadata"
	"github.com/stretchr/testify/require"
)

// slowConn drains writes at a fixed rate and honours its write deadline, as a
// socket to a throttled client does.
type slowConn struct {
	hookConn
	perByte time.Duration

	mu       sync.Mutex
	deadline time.Time
	bytes    int
}

func (c *slowConn) SetWriteDeadline(t time.Time) error {
	c.mu.Lock()
	c.deadline = t
	c.mu.Unlock()
	return nil
}

func (c *slowConn) WriteBuffers(bufs ...[]byte) (int, error) {
	n := 0
	for _, b := range bufs {
		n += len(b)
	}
	c.mu.Lock()
	d := c.deadline
	c.mu.Unlock()
	took := time.Duration(n) * c.perByte
	if !d.IsZero() && time.Now().Add(took).After(d) {
		time.Sleep(time.Until(d))
		return 0, os.ErrDeadlineExceeded
	}
	time.Sleep(took)
	c.mu.Lock()
	c.bytes += n
	c.mu.Unlock()
	return n, nil
}

// A link slower than the pending buffer per write timeout, but that keeps
// taking groups, keeps its session: the timeout bounds progress, not a
// whole batch.
func TestTmuxSlowLinkKeepsItsSession(t *testing.T) {
	old := tmWriteTimeout
	tmWriteTimeout = 300 * time.Millisecond
	t.Cleanup(func() { tmWriteTimeout = old })
	// 64 KiB in 130ms: a group well inside the timeout, 256 KiB well past it.
	c := &slowConn{hookConn: *newHookConn(nil, nil), perByte: 2 * time.Microsecond}
	s := newTmServerSession(c, c, c, tmClient{})
	s.preface = nil
	t.Cleanup(func() { _ = s.Close() })
	d := newTmDgram(s, 1, true, M.ParseSocksaddr("192.0.2.1:443"))
	bufs := make([]*buf.Buffer, 5)
	dests := make([]M.Socksaddr, 5)
	for i := range bufs {
		bufs[i] = buf.As(make([]byte, 60000))
		dests[i] = d.dest
	}
	require.NoError(t, d.WritePacketBatch(bufs, dests))
	require.False(t, s.IsClosed(), "a slow but moving link lost its session: %v", s.err)
	c.mu.Lock()
	require.Greater(t, c.bytes, 300000)
	c.mu.Unlock()
}

// closeConn records the deadlines set on it and the writes made after it was
// closed; its first write blocks until released.
type closeConn struct {
	hookConn
	release chan struct{}
	started chan struct{}

	mu             sync.Mutex
	writes         int
	closedAt       int
	deadlinesAfter int
	graceSet       bool
}

func (c *closeConn) SetWriteDeadline(time.Time) error {
	c.mu.Lock()
	if c.graceSet {
		c.deadlinesAfter++
	}
	c.mu.Unlock()
	return nil
}

func (c *closeConn) WriteBuffers(bufs ...[]byte) (int, error) {
	c.mu.Lock()
	c.writes++
	first := c.writes == 1
	c.mu.Unlock()
	if first {
		close(c.started)
		<-c.release
	}
	n := 0
	for _, b := range bufs {
		n += len(b)
	}
	return n, nil
}

// graceRecorder is the closer: it sets the close grace, as graceCloser and
// muxConn.Close do.
type graceRecorder struct{ c *closeConn }

func (g graceRecorder) Close() error {
	_ = g.c.SetWriteDeadline(time.Now().Add(closeGrace))
	g.c.mu.Lock()
	g.c.graceSet = true
	g.c.closedAt = g.c.writes
	g.c.mu.Unlock()
	return nil
}

// Once a session is closed, its writer writes no more queued batches and
// never pushes the write deadline past the close grace.
func TestTmuxCloseStopsTheFlusher(t *testing.T) {
	old := tmWriteTimeout
	tmWriteTimeout = 64 * time.Millisecond
	t.Cleanup(func() { tmWriteTimeout = old })
	c := &closeConn{hookConn: *newHookConn(nil, nil), release: make(chan struct{}), started: make(chan struct{})}
	s := newTmServerSession(c, c, graceRecorder{c}, tmClient{})
	s.preface = nil
	go func() { _ = s.write([]byte("first")) }()
	<-c.started
	for range 4 {
		require.NoError(t, s.write(make([]byte, 60000)))
	}
	time.Sleep(20 * time.Millisecond)
	require.NoError(t, s.Close())
	close(c.release)
	time.Sleep(100 * time.Millisecond)
	c.mu.Lock()
	defer c.mu.Unlock()
	require.Equal(t, c.closedAt, c.writes, "the writer went on flushing after close")
	require.Zero(t, c.deadlinesAfter, "a write deadline replaced the close grace")
}

// GO_AWAY's grace starts once GO_AWAY is written: an OPEN the client sent
// before reading a GO_AWAY held behind a slow link is still served.
func TestTmuxGoAwayGraceStartsWhenWritten(t *testing.T) {
	oldGrace := tmGoAwayGrace
	tmGoAwayGrace = 50 * time.Millisecond
	t.Cleanup(func() { tmGoAwayGrace = oldGrace })
	pr, pw := io.Pipe()
	release, started := make(chan struct{}), make(chan struct{})
	var c *hookConn
	c = newHookConn(pr, blockFirst(release, started, &c))
	h := sinkHandler{streams: make(chan *tmStream, 2)}
	srv := newTmServerSession(c, c, c, h)
	srv.preface = nil
	go srv.readLoop()
	t.Cleanup(func() { _ = srv.Close(); _ = pw.Close() })
	go func() { _ = srv.write([]byte("data ahead of GO_AWAY")) }()
	<-started
	srv.GoAway()
	time.Sleep(150 * time.Millisecond)
	_, err := pw.Write(openFrame(1, "a.example:1"))
	require.NoError(t, err)
	select {
	case <-h.streams:
	case <-time.After(2 * time.Second):
		t.Fatal("an OPEN sent before GO_AWAY could arrive was refused")
	}
	close(release)
	// Once written, the grace runs out as before.
	time.Sleep(150 * time.Millisecond)
	_, err = pw.Write(openFrame(3, "a.example:1"))
	require.NoError(t, err)
	select {
	case <-h.streams:
		t.Fatal("an OPEN long after GO_AWAY was written was served")
	case <-time.After(100 * time.Millisecond):
	}
}

var _ net.Conn = (*slowConn)(nil)
