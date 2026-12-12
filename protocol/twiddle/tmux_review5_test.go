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

// bufferedUplink is a client's tunnel to a socket whose send buffer holds
// bufSize bytes and drains at rate bytes a second: writes return once their
// bytes fit in the buffer, and the egress, which sends nothing else, answers
// a ping only once the ping has drained out of it.
type bufferedUplink struct {
	hookConn
	pw      *io.PipeWriter
	rate    float64
	bufSize int

	mu      sync.Mutex
	queued  float64 // bytes in the buffer as of last
	last    time.Time
	pongsAt []float64 // buffered byte position at which each ping drains
	drained float64
}

func (c *bufferedUplink) drain(now time.Time) {
	d := now.Sub(c.last).Seconds() * c.rate
	if d > c.queued {
		d = c.queued
	}
	c.queued -= d
	c.drained += d
	c.last = now
	for len(c.pongsAt) > 0 && c.drained >= c.pongsAt[0] {
		c.pongsAt = c.pongsAt[1:]
		go func() { _, _ = c.pw.Write(appendFrameHeader(nil, frPong, 0, 0)) }()
	}
}

func (c *bufferedUplink) WriteBuffers(bufs ...[]byte) (int, error) {
	b := bytes.Join(bufs, nil)
	for {
		c.mu.Lock()
		c.drain(time.Now())
		if c.queued+float64(len(b)) <= float64(c.bufSize) {
			if i := bytes.Index(b, appendFrameHeader(nil, frPing, 0, 0)); i >= 0 {
				c.pongsAt = append(c.pongsAt, c.drained+c.queued+float64(i+3))
			}
			c.queued += float64(len(b))
			c.mu.Unlock()
			return len(b), nil
		}
		c.mu.Unlock()
		time.Sleep(time.Millisecond)
	}
}

// An upload slow enough that a ping sits in the socket buffer for several
// keepalive intervals, with nothing else coming back, keeps its session while
// the uplink moves.
func TestTmuxKeepaliveSparesAPingInTheSocketBuffer(t *testing.T) {
	old := tmKeepAlive
	tmKeepAlive = 30 * time.Millisecond
	t.Cleanup(func() { tmKeepAlive = old })
	pr, pw := io.Pipe()
	// 64 KiB of buffer at 400 KB/s: a ping written behind a full buffer
	// drains about 160ms, over five intervals, later.
	c := &bufferedUplink{hookConn: *newHookConn(pr, nil), pw: pw, rate: 400 << 10, bufSize: 64 << 10, last: time.Now()}
	go func() { _, _ = pw.Write(tmuxPreface) }()
	cl := newTmSession(c, c, c, true, tmClient{})
	t.Cleanup(func() { _ = cl.Close(); _ = pw.Close() })
	<-cl.confirmed
	st, err := cl.openStream(context.Background(), "a.example:1")
	require.NoError(t, err)
	_, err = st.Write(bytes.Repeat([]byte{'x'}, 400<<10))
	require.NoError(t, err)
	require.False(t, cl.IsClosed(), "a moving upload's session was taken for dead: %v", cl.err)
}
