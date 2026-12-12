package twiddle

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sagernet/sing/common/buf"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/stretchr/testify/require"
)

// hookConn is a tunnel whose writes the test controls: each WriteBuffers call
// passes its size to hook, which may block or fail it. Reads come from r.
type hookConn struct {
	r    io.Reader
	hook func(i, size int) error

	mu     sync.Mutex
	writes []int
	done   chan struct{}
	once   sync.Once
}

func newHookConn(r io.Reader, hook func(i, size int) error) *hookConn {
	return &hookConn{r: r, hook: hook, done: make(chan struct{})}
}

func (c *hookConn) WriteBuffers(bufs ...[]byte) (int, error) {
	n := 0
	for _, b := range bufs {
		n += len(b)
	}
	c.mu.Lock()
	i := len(c.writes)
	c.writes = append(c.writes, n)
	c.mu.Unlock()
	if c.hook != nil {
		if err := c.hook(i, n); err != nil {
			return 0, err
		}
	}
	return n, nil
}

func (c *hookConn) sizes() []int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]int(nil), c.writes...)
}

func (c *hookConn) Read(b []byte) (int, error) {
	if c.r == nil {
		<-c.done
		return 0, net.ErrClosed
	}
	return c.r.Read(b)
}
func (c *hookConn) Write(b []byte) (int, error) { return c.WriteBuffers(b) }
func (c *hookConn) Close() error {
	c.once.Do(func() { close(c.done) })
	if cl, ok := c.r.(io.Closer); ok {
		_ = cl.Close()
	}
	return nil
}
func (c *hookConn) LocalAddr() net.Addr              { return tmAddr{} }
func (c *hookConn) RemoteAddr() net.Addr             { return tmAddr{} }
func (c *hookConn) SetDeadline(time.Time) error      { return nil }
func (c *hookConn) SetReadDeadline(time.Time) error  { return nil }
func (c *hookConn) SetWriteDeadline(time.Time) error { return nil }

// blockFirst blocks the tunnel's first write until release is closed, or the
// conn closes.
func blockFirst(release chan struct{}, started chan struct{}, c **hookConn) func(i, size int) error {
	return func(i, _ int) error {
		if i == 0 {
			close(started)
			select {
			case <-release:
			case <-(*c).done:
				return net.ErrClosed
			}
		}
		return nil
	}
}

func openFrame(id uint64, dest string) []byte {
	return append(appendFrameHeader(nil, frOpen, id, uint64(len(dest))), dest...)
}

// Tiny DATA frames to a stream nobody reads share buffers: held memory tracks
// the payload, not a 2 KiB buffer per frame.
func TestTmuxSmallFramesShareBuffers(t *testing.T) {
	h := sinkHandler{streams: make(chan *tmStream, 1)}
	srv, raw := rawPeer(t, h)
	_, err := raw.Write(openFrame(1, "a.example:1"))
	require.NoError(t, err)
	st := <-h.streams
	const frames = 20000
	var b bytes.Buffer
	for range frames {
		b.Write(appendFrameHeader(nil, frData, 1, 1))
		b.WriteByte('x')
	}
	_, err = raw.Write(b.Bytes())
	require.NoError(t, err)
	require.Eventually(t, func() bool { st.mu.Lock(); defer st.mu.Unlock(); return st.qlen == frames }, 5*time.Second, time.Millisecond)
	st.mu.Lock()
	held := st.held
	st.mu.Unlock()
	require.Less(t, held, 3*frames, "1-byte frames held %d bytes of buffers", held)
	require.False(t, srv.IsClosed())
	got := make([]byte, frames)
	_, err = io.ReadFull(st, got)
	require.NoError(t, err)
	require.Equal(t, bytes.Repeat([]byte{'x'}, frames), got)
}

// A peer within the window never trips the held-memory bound, whatever its
// frame sizes; one that holds more than it would by framing badly does.
func TestTmuxHeldMemoryIsBounded(t *testing.T) {
	for _, size := range []int{1, 1100, 2049, 4097, tmMaxFrame - 8} {
		h := sinkHandler{streams: make(chan *tmStream, 1)}
		srv, raw := rawPeer(t, h)
		_, err := raw.Write(openFrame(1, "a.example:1"))
		require.NoError(t, err)
		st := <-h.streams
		frame := append(appendFrameHeader(nil, frData, 1, uint64(size)), make([]byte, size)...)
		for sent := 0; sent+size <= tmWindowSize; sent += size {
			_, err = raw.Write(frame)
			require.NoError(t, err)
		}
		require.Eventually(t, func() bool { st.mu.Lock(); defer st.mu.Unlock(); return st.qlen >= tmWindowSize-size }, 10*time.Second, time.Millisecond)
		require.False(t, srv.IsClosed(), "size %d: an honest peer tripped the bound: %v", size, srv.err)
		st.mu.Lock()
		require.LessOrEqual(t, st.held, tmMaxHeld, "size %d", size)
		st.mu.Unlock()
	}
}

// An egress session takes at most maxActive streams and flows; past that,
// opens are refused and the session lives on.
func TestTmuxStreamLimit(t *testing.T) {
	h := sinkHandler{streams: make(chan *tmStream, 8)}
	a, b := net.Pipe()
	srv := newTmServerSession(b, pipeBuffers{b}, b, h)
	srv.maxActive = 2
	go srv.readLoop()
	t.Cleanup(func() { _ = srv.Close(); _ = a.Close() })
	frames := make(chan []byte, 16)
	go func() {
		for {
			p := make([]byte, 64)
			n, err := a.Read(p)
			if err != nil {
				return
			}
			frames <- p[:n]
		}
	}()
	for _, id := range []uint64{1, 3, 5} {
		_, err := a.Write(openFrame(id, "a.example:1"))
		require.NoError(t, err)
	}
	var got []byte
	for len(bytes.TrimPrefix(got, tmuxPreface)) < 3 {
		select {
		case f := <-frames:
			got = append(got, f...)
		case <-time.After(5 * time.Second):
			t.Fatal("the open past the limit was not refused")
		}
	}
	require.Equal(t, appendFrameHeader(nil, frRst, 5, 0), bytes.TrimPrefix(got, tmuxPreface))
	require.Equal(t, 2, srv.active())
	require.False(t, srv.IsClosed())
}

// A peer that makes the egress queue control frames while not reading what it
// sends is ended, rather than costing a goroutine per frame.
func TestTmuxControlBacklogIsBounded(t *testing.T) {
	a, b := net.Pipe()
	srv := newTmServerSession(b, pipeBuffers{b}, b, sinkHandler{streams: make(chan *tmStream, 1)})
	go srv.readLoop()
	t.Cleanup(func() { _ = srv.Close(); _ = a.Close() })
	base := runtime.NumGoroutine()
	ping := appendFrameHeader(nil, frPing, 0, 0)
	go func() {
		for range 1 << 20 {
			if _, err := a.Write(ping); err != nil {
				return
			}
		}
	}()
	select {
	case <-srv.closed:
		require.ErrorIs(t, srv.err, errControlBacklog)
	case <-time.After(10 * time.Second):
		t.Fatal("a peer flooding pings it never reads the answers to kept the session")
	}
	require.Less(t, runtime.NumGoroutine(), base+8)
}

// A WINDOW grant past the window ends the session rather than overflowing the
// writer's credit.
func TestTmuxOverGrantIsAProtocolError(t *testing.T) {
	h := sinkHandler{streams: make(chan *tmStream, 1)}
	srv, raw := rawPeer(t, h)
	_, err := raw.Write(openFrame(1, "a.example:1"))
	require.NoError(t, err)
	<-h.streams
	_, err = raw.Write(appendFrameHeader(nil, frWindow, 1, 1))
	require.NoError(t, err)
	select {
	case <-srv.closed:
		require.ErrorContains(t, srv.err, "WINDOW")
	case <-time.After(5 * time.Second):
		t.Fatal("an over-grant was accepted")
	}
}

// An egress batch of large datagrams leaves in writes no larger than the
// pending bound.
func TestTmuxEgressDatagramBatchIsSplit(t *testing.T) {
	c := newHookConn(nil, nil)
	s := newTmServerSession(c, c, c, tmClient{})
	s.preface = nil
	t.Cleanup(func() { _ = s.Close() })
	d := newTmDgram(s, 1, true, M.ParseSocksaddr("192.0.2.1:443"))
	bufs := make([]*buf.Buffer, 10)
	dests := make([]M.Socksaddr, 10)
	for i := range bufs {
		bufs[i] = buf.As(make([]byte, 60000))
		dests[i] = d.dest
	}
	require.NoError(t, d.WritePacketBatch(bufs, dests))
	sizes := c.sizes()
	require.Greater(t, len(sizes), 2)
	for _, n := range sizes {
		require.LessOrEqual(t, n, tmPendMax)
	}
}

// A ping stuck behind a tunnel that takes no writes does not keep a session
// alive: the stalled write ends it, so the keepalive need not.
func TestTmuxKeepaliveWithStuckWrites(t *testing.T) {
	oldKA, oldWT := tmKeepAlive, tmWriteTimeout
	tmKeepAlive, tmWriteTimeout = 30*time.Millisecond, 100*time.Millisecond
	t.Cleanup(func() { tmKeepAlive, tmWriteTimeout = oldKA, oldWT })
	pr, pw := io.Pipe()
	c := &stallConn{hookConn: *newHookConn(pr, nil)}
	go func() { _, _ = pw.Write(tmuxPreface) }()
	// The keepalive's own ping is the tunnel's first write, and sticks.
	cl := newTmSession(c, c, c, true, tmClient{})
	select {
	case <-cl.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("a client whose writes are stuck was never closed")
	}
}

// A datagram write that cannot get into the pending buffer gives up at its
// deadline.
func TestTmuxDatagramWriteDeadline(t *testing.T) {
	release, started := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(release) })
	var c *hookConn
	c = newHookConn(nil, blockFirst(release, started, &c))
	s := newTmServerSession(c, c, c, tmClient{})
	t.Cleanup(func() { _ = s.Close() })
	d := newTmDgram(s, 1, true, M.ParseSocksaddr("192.0.2.1:443"))
	go func() { _ = s.writeControl(frPing, 0, 0) }()
	<-started
	for {
		s.wmu.Lock()
		full := len(s.pend) > tmPendMax-70000
		s.wmu.Unlock()
		if full {
			break
		}
		_, err := d.Write(make([]byte, 60000))
		require.NoError(t, err)
	}
	require.NoError(t, d.SetWriteDeadline(time.Now().Add(100*time.Millisecond)))
	start := time.Now()
	_, err := d.Write(make([]byte, 60000))
	require.ErrorIs(t, err, os.ErrDeadlineExceeded)
	require.Less(t, time.Since(start), 3*time.Second)
}

// The writer that found the tunnel idle returns once its own bytes and one
// batch behind them are out, however fast others keep queueing.
func TestTmuxWriterIsNotHeldByLaterWriters(t *testing.T) {
	release, started := make(chan struct{}), make(chan struct{})
	var c *hookConn
	first := blockFirst(release, started, &c)
	// Every flush after the first is slow, so producers always have queued
	// more by the time one ends.
	c = newHookConn(nil, func(i, size int) error {
		if i == 0 {
			return first(i, size)
		}
		time.Sleep(5 * time.Millisecond)
		return nil
	})
	s := newTmServerSession(c, c, c, tmClient{})
	t.Cleanup(func() { _ = s.Close() })
	owner := make(chan error, 1)
	go func() { owner <- s.writeControl(frPing, 0, 0) }()
	<-started
	stop := make(chan struct{})
	var producers sync.WaitGroup
	for range 4 {
		producers.Add(1)
		go func() {
			defer producers.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if s.write(make([]byte, 1000)) != nil {
					return
				}
			}
		}()
	}
	time.Sleep(20 * time.Millisecond)
	close(release)
	select {
	case err := <-owner:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("the first writer was held flushing everyone else's writes")
	}
	close(stop)
	producers.Wait()
}

// A writer whose own frame reached the wire succeeds even when flushing what
// others queued behind it fails.
func TestTmuxWriterKeepsItsOwnSuccess(t *testing.T) {
	release, started := make(chan struct{}), make(chan struct{})
	c := newHookConn(nil, func(i, size int) error {
		if i == 0 {
			close(started)
			<-release
			return nil
		}
		return errors.New("socket gone")
	})
	s := newTmServerSession(c, c, c, tmClient{})
	owner := make(chan error, 1)
	go func() { owner <- s.writeControl(frPing, 0, 0) }()
	<-started
	require.NoError(t, s.write([]byte("queued")))
	close(release)
	require.NoError(t, <-owner)
	<-s.closed
	require.ErrorContains(t, s.err, "socket gone")
}

// A client draining after GO_AWAY writes its last stream's FIN before it
// closes the session, even when the peer's FIN arrives while it is queued.
func TestTmuxDrainedSessionFlushesBeforeClosing(t *testing.T) {
	pr, pw := io.Pipe()
	release, started := make(chan struct{}), make(chan struct{})
	var c *hookConn
	c = newHookConn(pr, blockFirst(release, started, &c))
	cl := newTmSession(c, c, c, true, tmClient{})
	t.Cleanup(func() { _ = cl.Close() })
	go func() { _ = cl.writeControl(frPing, 0, 0) }()
	<-started
	st, err := cl.openStream(context.Background(), "a.example:1")
	require.NoError(t, err)
	require.NoError(t, st.CloseWrite())
	in := append(append([]byte(nil), tmuxPreface...), appendFrameHeader(nil, frGoAway, 0, 0)...)
	in = append(in, appendFrameHeader(nil, frFin, st.id, 0)...)
	go func() { _, _ = pw.Write(in) }()
	require.Eventually(t, func() bool { return cl.active() == 0 }, 5*time.Second, time.Millisecond)
	time.Sleep(20 * time.Millisecond)
	require.False(t, cl.IsClosed(), "the session closed with its last FIN still queued")
	close(release)
	select {
	case <-cl.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("the drained session did not close once flushed")
	}
	require.Len(t, c.sizes(), 2, "the queued OPEN and FIN were not written")
}

// GO_AWAY is advisory on the egress: an OPEN the client sent before it read
// GO_AWAY is still served.
func TestTmuxOpenRacingGoAwayIsServed(t *testing.T) {
	h := sinkHandler{streams: make(chan *tmStream, 1)}
	srv, raw := rawPeer(t, h)
	srv.GoAway()
	_, err := raw.Write(openFrame(1, "a.example:1"))
	require.NoError(t, err)
	select {
	case <-h.streams:
	case <-time.After(5 * time.Second):
		t.Fatal("an OPEN racing GO_AWAY was refused")
	}
	require.False(t, srv.IsClosed())
}

// Concurrent first dials against an egress without tmux all land on yamux.
func TestTmuxConcurrentFirstDialsFallBack(t *testing.T) {
	for _, v := range versions {
		t.Run(v.name, func(t *testing.T) {
			e := startTmEgress(t, v.inbound, &tmRouter{}, true)
			ob := e.client(t, v.outbound, "tmux")
			var wg sync.WaitGroup
			var failed atomic.Int64
			for range 8 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					conn, err := ob.DialContext(context.Background(), N.NetworkTCP, M.ParseSocksaddr("192.0.2.1:80"))
					if err != nil {
						t.Log(err)
						failed.Add(1)
						return
					}
					defer func() { _ = conn.Close() }()
					_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
					if _, err := conn.Write([]byte("ping")); err != nil {
						failed.Add(1)
						return
					}
					if _, err := io.ReadFull(conn, make([]byte, 4)); err != nil {
						t.Log(err)
						failed.Add(1)
					}
				}()
			}
			wg.Wait()
			require.Zero(t, failed.Load())
			require.Equal(t, muxYamux, ob.muxState.Load())
		})
	}
}

// A destination tmux cannot carry fails that dial alone, leaving the tunnel
// and its streams alone.
func TestTmuxBadDestinationKeepsTheTunnel(t *testing.T) {
	e := startTmEgress(t, NewInbound2, &tmRouter{}, false)
	ob := e.client(t, NewOutbound2, "tmux")
	conn, err := ob.DialContext(context.Background(), N.NetworkTCP, M.ParseSocksaddr("192.0.2.1:80"))
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	_, err = ob.DialContext(context.Background(), N.NetworkTCP, M.ParseSocksaddrHostPort(strings.Repeat("a", 5000), 80))
	require.ErrorIs(t, err, errTmBadDestination)
	_, err = ob.ListenPacket(context.Background(), M.Socksaddr{})
	require.ErrorIs(t, err, errTmBadDestination)
	require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
	_, err = conn.Write([]byte("still"))
	require.NoError(t, err)
	_, err = io.ReadFull(conn, make([]byte, 5))
	require.NoError(t, err)
	require.Equal(t, int64(1), e.tunnels.Load())
}

// A datagram larger than sing's 16 KiB packet buffer reaches a caller with
// room for it; a caller without room gets io.ErrShortBuffer.
func TestTmuxLargeDatagramReadFrom(t *testing.T) {
	cl, _ := tmEchoPair(t)
	d, err := cl.openDgram(context.Background(), M.ParseSocksaddr("192.0.2.1:53"), false)
	require.NoError(t, err)
	require.NoError(t, d.SetReadDeadline(time.Now().Add(5*time.Second)))
	p := bytes.Repeat([]byte{7}, 30000)
	for _, room := range []int{65535, 100} {
		_, err = d.WriteTo(p, M.ParseSocksaddr("192.0.2.1:53").UDPAddr())
		require.NoError(t, err)
		got := make([]byte, room)
		n, from, err := d.ReadFrom(got)
		if room < len(p) {
			require.ErrorIs(t, err, io.ErrShortBuffer)
			continue
		}
		require.NoError(t, err)
		require.Equal(t, p, got[:n])
		require.Equal(t, "192.0.2.1:53", from.String())
	}
}

// A connected flow to a domain reports the domain as its remote address, as
// sing's UoT conn does.
func TestTmuxConnectedRemoteAddrKeepsTheDomain(t *testing.T) {
	cl, _ := tmEchoPair(t)
	d, err := cl.openDgram(context.Background(), M.ParseSocksaddrHostPort("example.com", 53), true)
	require.NoError(t, err)
	require.Equal(t, "example.com:53", d.RemoteAddr().String())
}

// Every reader blocked on a stream wakes when it ends or its deadline changes.
func TestTmuxEveryReaderWakes(t *testing.T) {
	h := sinkHandler{streams: make(chan *tmStream, 1)}
	cl, _ := tmPairWith(t, h)
	st, err := cl.openStream(context.Background(), "a.example:1")
	require.NoError(t, err)
	peer := <-h.streams

	read := func() chan error {
		errc := make(chan error, 1)
		go func() {
			_, err := st.Read(make([]byte, 1))
			errc <- err
		}()
		return errc
	}
	a, b := read(), read()
	time.Sleep(20 * time.Millisecond)
	require.NoError(t, st.SetReadDeadline(time.Now().Add(-time.Second)))
	for _, errc := range []chan error{a, b} {
		select {
		case err := <-errc:
			require.ErrorIs(t, err, os.ErrDeadlineExceeded)
		case <-time.After(5 * time.Second):
			t.Fatal("a reader slept through a deadline change")
		}
	}
	require.NoError(t, st.SetReadDeadline(time.Time{}))
	a, b = read(), read()
	time.Sleep(20 * time.Millisecond)
	require.NoError(t, peer.CloseWrite())
	for _, errc := range []chan error{a, b} {
		select {
		case err := <-errc:
			require.ErrorIs(t, err, io.EOF)
		case <-time.After(5 * time.Second):
			t.Fatal("a reader slept through FIN")
		}
	}
}
