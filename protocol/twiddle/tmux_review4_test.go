package twiddle

import (
	"bytes"
	"context"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// slowUplink is a client's tunnel whose writes drain slowly, to an egress
// that sends nothing but pongs (when pong is set).
type slowUplink struct {
	hookConn
	pw    *io.PipeWriter
	delay time.Duration
	pong  bool
	mu    sync.Mutex
}

func (c *slowUplink) WriteBuffers(bufs ...[]byte) (int, error) {
	b := bytes.Join(bufs, nil)
	time.Sleep(c.delay)
	if c.pong && bytes.Contains(b, appendFrameHeader(nil, frPing, 0, 0)) {
		go func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			_, _ = c.pw.Write(appendFrameHeader(nil, frPong, 0, 0))
		}()
	}
	return len(b), nil
}

func slowUplinkSession(t *testing.T, pong bool) (*tmSession, *slowUplink) {
	pr, pw := io.Pipe()
	c := &slowUplink{hookConn: *newHookConn(pr, nil), pw: pw, delay: 40 * time.Millisecond, pong: pong}
	go func() { _, _ = pw.Write(tmuxPreface) }()
	cl := newTmSession(c, c, c, true, tmClient{})
	t.Cleanup(func() { _ = cl.Close(); _ = pw.Close() })
	<-cl.confirmed
	return cl, c
}

// An upload slower than a keepalive interval per batch, with nothing coming
// back but pongs, keeps its session: a ping queued behind it is not taken for
// a dead egress until it has been written and gone unanswered.
func TestTmuxKeepaliveSparesASlowUpload(t *testing.T) {
	old := tmKeepAlive
	tmKeepAlive = 30 * time.Millisecond
	t.Cleanup(func() { tmKeepAlive = old })
	cl, _ := slowUplinkSession(t, true)
	st, err := cl.openStream(context.Background(), "a.example:1")
	require.NoError(t, err)
	data := bytes.Repeat([]byte{'x'}, 640<<10)
	errc := make(chan error, 4)
	for range 4 {
		go func() {
			_, err := st.Write(data[:160<<10])
			errc <- err
		}()
	}
	for range 4 {
		require.NoError(t, <-errc)
	}
	time.Sleep(100 * time.Millisecond)
	require.False(t, cl.IsClosed(), "a slow upload's session was taken for dead: %v", cl.err)
}

// An egress that answers nothing is still found dead, writes slow or not:
// within the write timeout after the upload's last group, the allowance for
// its tail to drain.
func TestTmuxKeepaliveFindsADeadEgressBehindASlowUpload(t *testing.T) {
	oldKA, oldWT := tmKeepAlive, tmWriteTimeout
	tmKeepAlive, tmWriteTimeout = 30*time.Millisecond, 200*time.Millisecond
	t.Cleanup(func() { tmKeepAlive, tmWriteTimeout = oldKA, oldWT })
	cl, _ := slowUplinkSession(t, false)
	st, err := cl.openStream(context.Background(), "a.example:1")
	require.NoError(t, err)
	go func() { _, _ = st.Write(bytes.Repeat([]byte{'x'}, 300<<10)) }()
	select {
	case <-cl.closed:
		require.ErrorContains(t, cl.err, "no reply")
	case <-time.After(5 * time.Second):
		t.Fatal("a dead egress was never found")
	}
}

// The egress serves every OPEN that arrives before the client's echo of
// GO_AWAY, however long the link held GO_AWAY, and refuses those after.
func TestTmuxGoAwayAdmitsUntilTheEcho(t *testing.T) {
	h := sinkHandler{streams: make(chan *tmStream, 4)}
	srv, raw := rawPeer(t, h)
	srv.GoAway()
	// The client reads GO_AWAY late, as on a slow link, and meanwhile opens.
	time.Sleep(150 * time.Millisecond)
	_, err := raw.Write(openFrame(1, "a.example:1"))
	require.NoError(t, err)
	select {
	case <-h.streams:
	case <-time.After(2 * time.Second):
		t.Fatal("an OPEN sent before the client read GO_AWAY was refused")
	}
	_, err = raw.Write(appendFrameHeader(nil, frGoAway, 0, 0))
	require.NoError(t, err)
	_, err = raw.Write(openFrame(3, "a.example:1"))
	require.NoError(t, err)
	select {
	case <-h.streams:
		t.Fatal("an OPEN after the echo was served")
	case <-time.After(100 * time.Millisecond):
	}
}

// A client echoes GO_AWAY, so its egress stops admitting without waiting out
// the fallback.
func TestTmuxClientEchoesGoAway(t *testing.T) {
	cl, srv := tmEchoPair(t)
	st, err := cl.openStream(context.Background(), "a.example:1")
	require.NoError(t, err)
	srv.GoAway()
	require.Eventually(t, func() bool { srv.mu.Lock(); defer srv.mu.Unlock(); return srv.admitClosed }, 5*time.Second, time.Millisecond)
	require.False(t, srv.IsClosed())
	require.NoError(t, st.Close())
	select {
	case <-srv.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("the drained session did not close")
	}
}
