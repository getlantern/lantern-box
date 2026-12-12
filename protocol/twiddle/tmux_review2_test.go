package twiddle

import (
	"context"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sagernet/sing/common/buf"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/stretchr/testify/require"
)

// A failed open hands dialTmux a nil net.Conn, never a nil *tmStream or
// *tmDgram inside one, which its error path would Close.
func TestTmuxFailedOpenIsANilConn(t *testing.T) {
	cl, _ := tmEchoPair(t)
	require.NoError(t, cl.Close())
	c, err := openStreamConn("a.example:1")(context.Background(), cl)
	require.Error(t, err)
	require.True(t, c == nil, "a failed stream open returned a non-nil net.Conn")
	c, err = openDgramConn(M.ParseSocksaddr("192.0.2.1:53"), true)(context.Background(), cl)
	require.Error(t, err)
	require.True(t, c == nil, "a failed flow open returned a non-nil net.Conn")
}

// GO_AWAY's allowance for racing opens ends after tmGoAwayGrace, and a
// session still carrying streams closes at tmDrainTimeout.
func TestTmuxGoAwayIsBounded(t *testing.T) {
	oldGrace, oldDrain := tmGoAwayGrace, tmDrainTimeout
	tmGoAwayGrace, tmDrainTimeout = 50*time.Millisecond, 300*time.Millisecond
	t.Cleanup(func() { tmGoAwayGrace, tmDrainTimeout = oldGrace, oldDrain })
	h := sinkHandler{streams: make(chan *tmStream, 4)}
	srv, raw := rawPeer(t, h)
	_, err := raw.Write(openFrame(1, "a.example:1"))
	require.NoError(t, err)
	<-h.streams
	srv.GoAway()
	_, err = raw.Write(openFrame(3, "a.example:1"))
	require.NoError(t, err)
	<-h.streams
	time.Sleep(100 * time.Millisecond)
	_, err = raw.Write(openFrame(5, "a.example:1"))
	require.NoError(t, err)
	select {
	case <-h.streams:
		t.Fatal("an open long after GO_AWAY was served")
	case <-time.After(100 * time.Millisecond):
	}
	select {
	case <-srv.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("a session going away outlived its drain timeout")
	}
}

// A session going away closes once its last stream ends after the grace.
func TestTmuxGoAwayClosesWhenDrained(t *testing.T) {
	oldGrace := tmGoAwayGrace
	tmGoAwayGrace = 50 * time.Millisecond
	t.Cleanup(func() { tmGoAwayGrace = oldGrace })
	h := sinkHandler{streams: make(chan *tmStream, 1)}
	srv, raw := rawPeer(t, h)
	_, err := raw.Write(openFrame(1, "a.example:1"))
	require.NoError(t, err)
	<-h.streams
	srv.GoAway()
	time.Sleep(100 * time.Millisecond)
	require.False(t, srv.IsClosed())
	_, err = raw.Write(appendFrameHeader(nil, frRst, 1, 0))
	require.NoError(t, err)
	select {
	case <-srv.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("a drained session going away stayed open")
	}
}

// blockingHandler routes nothing: each route waits for release or its
// context, as a slow upstream dial does.
type blockingHandler struct {
	started  chan context.Context
	release  chan struct{}
	finished chan error
}

func (h blockingHandler) route(ctx context.Context) {
	h.started <- ctx
	select {
	case <-h.release:
		h.finished <- nil
	case <-ctx.Done():
		h.finished <- ctx.Err()
	}
}

func (h blockingHandler) tmStream(ctx context.Context, _ *tmStream, _ string) { h.route(ctx) }
func (h blockingHandler) tmDgram(ctx context.Context, _ *tmDgram)             { h.route(ctx) }

// A reset cancels the route it ends, and the stream's admission is held until
// its route returns.
func TestTmuxResetCancelsRouteAndHoldsTheSlot(t *testing.T) {
	h := blockingHandler{started: make(chan context.Context, 4), release: make(chan struct{}), finished: make(chan error, 4)}
	a, b := net.Pipe()
	srv := newTmServerSession(b, pipeBuffers{b}, b, h)
	srv.maxActive = 1
	srv.setContext(context.Background())
	go srv.readLoop()
	go func() { _, _ = io.Copy(io.Discard, a) }()
	t.Cleanup(func() { _ = srv.Close(); _ = a.Close() })

	_, err := a.Write(openFrame(1, "a.example:1"))
	require.NoError(t, err)
	ctx := <-h.started
	_, err = a.Write(appendFrameHeader(nil, frRst, 1, 0))
	require.NoError(t, err)
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("a reset did not cancel its route")
	}
	require.ErrorIs(t, <-h.finished, context.Canceled)

	// A route that ignores its context keeps its slot after a reset.
	ign := blockingHandler{started: make(chan context.Context, 4), release: make(chan struct{}), finished: make(chan error, 4)}
	srv.h = ignoringHandler{ign}
	_, err = a.Write(openFrame(3, "a.example:1"))
	require.NoError(t, err)
	<-ign.started
	_, err = a.Write(appendFrameHeader(nil, frRst, 3, 0))
	require.NoError(t, err)
	_, err = a.Write(openFrame(5, "a.example:1"))
	require.NoError(t, err)
	select {
	case <-ign.started:
		t.Fatal("a reset freed the slot of a route still running")
	case <-time.After(100 * time.Millisecond):
	}
	close(ign.release)
	require.NoError(t, <-ign.finished)
	require.Eventually(t, func() bool { srv.mu.Lock(); defer srv.mu.Unlock(); return srv.admitted == 0 }, 5*time.Second, time.Millisecond)
	_, err = a.Write(openFrame(7, "a.example:1"))
	require.NoError(t, err)
	select {
	case <-ign.started:
	case <-time.After(5 * time.Second):
		t.Fatal("a freed slot was not reused")
	}
}

type ignoringHandler struct{ h blockingHandler }

func (i ignoringHandler) route() {
	i.h.started <- nil
	<-i.h.release
	i.h.finished <- nil
}
func (i ignoringHandler) tmStream(context.Context, *tmStream, string) { i.route() }
func (i ignoringHandler) tmDgram(context.Context, *tmDgram)           { i.route() }

// A flow nobody reads holds no more than tmFlowDgramBytes of buffers.
func TestTmuxDatagramBytesAreBounded(t *testing.T) {
	h := dgramHandler{flows: make(chan *tmDgram, 1)}
	cl, srv := tmPairWith(t, h)
	d, err := cl.openDgram(context.Background(), M.ParseSocksaddr("192.0.2.1:443"), true)
	require.NoError(t, err)
	big := make([]byte, 60000)
	for range 64 {
		_, err := d.Write(big)
		require.NoError(t, err)
	}
	egress := <-h.flows
	_, err = d.Write([]byte("sync"))
	require.NoError(t, err)
	time.Sleep(100 * time.Millisecond)
	egress.mu.Lock()
	held := egress.qbytes
	egress.mu.Unlock()
	require.LessOrEqual(t, held, tmFlowDgramBytes)
	require.LessOrEqual(t, srv.dgramHeld.Load(), int64(tmSessionDgramBytes))
}

// stallConn takes no writes until its write deadline, as a socket to a peer
// that stopped reading.
type stallConn struct {
	hookConn
	mu       sync.Mutex
	deadline time.Time
}

func (c *stallConn) SetWriteDeadline(t time.Time) error {
	c.mu.Lock()
	c.deadline = t
	c.mu.Unlock()
	return nil
}

func (c *stallConn) WriteBuffers(...[]byte) (int, error) {
	c.mu.Lock()
	d := c.deadline
	c.mu.Unlock()
	if d.IsZero() {
		<-c.done
		return 0, net.ErrClosed
	}
	select {
	case <-time.After(time.Until(d)):
		return 0, os.ErrDeadlineExceeded
	case <-c.done:
		return 0, net.ErrClosed
	}
}

// A write the peer never takes ends the session after tmWriteTimeout.
func TestTmuxStalledWriteEndsTheSession(t *testing.T) {
	old := tmWriteTimeout
	tmWriteTimeout = 100 * time.Millisecond
	t.Cleanup(func() { tmWriteTimeout = old })
	c := &stallConn{hookConn: *newHookConn(nil, nil)}
	s := newTmServerSession(c, c, c, tmClient{})
	t.Cleanup(func() { _ = s.Close() })
	errc := make(chan error, 1)
	go func() { errc <- s.write([]byte("x")) }()
	select {
	case err := <-errc:
		require.ErrorIs(t, err, os.ErrDeadlineExceeded)
	case <-time.After(5 * time.Second):
		t.Fatal("a stalled write was never bounded")
	}
	<-s.closed
}

// A write past its deadline fails even when the tunnel is idle, and a writer
// waiting for room wakes when its deadline is set.
func TestTmuxWriteDeadlines(t *testing.T) {
	cl, _ := tmEchoPair(t)
	st, err := cl.openStream(context.Background(), "a.example:1")
	require.NoError(t, err)
	require.NoError(t, st.SetWriteDeadline(time.Now().Add(-time.Second)))
	_, err = st.Write([]byte("late"))
	require.ErrorIs(t, err, os.ErrDeadlineExceeded)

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
	errc := make(chan error, 1)
	go func() {
		_, err := d.Write(make([]byte, 60000))
		errc <- err
	}()
	time.Sleep(50 * time.Millisecond)
	require.NoError(t, d.SetWriteDeadline(time.Now().Add(-time.Second)))
	select {
	case err := <-errc:
		require.ErrorIs(t, err, os.ErrDeadlineExceeded)
	case <-time.After(5 * time.Second):
		t.Fatal("a writer waiting for room slept through its new deadline")
	}
}

// A draining client writes the RST a close timeout queued before it closes
// the session.
func TestTmuxDrainWaitsForQueuedReset(t *testing.T) {
	oldClose := tmCloseTimeout
	tmCloseTimeout = 20 * time.Millisecond
	t.Cleanup(func() { tmCloseTimeout = oldClose })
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
	in := append(append([]byte(nil), tmuxPreface...), appendFrameHeader(nil, frGoAway, 0, 0)...)
	go func() { _, _ = pw.Write(in) }()
	require.Eventually(t, cl.goingAway, 5*time.Second, time.Millisecond)
	require.NoError(t, st.Close())
	require.Eventually(t, func() bool { return cl.active() == 0 }, 5*time.Second, time.Millisecond)
	time.Sleep(20 * time.Millisecond)
	require.False(t, cl.IsClosed(), "the session closed with its last RST still queued")
	close(release)
	select {
	case <-cl.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("the drained session did not close")
	}
	var all []int
	all = append(all, c.sizes()...)
	require.GreaterOrEqual(t, len(all), 2)
}

// A peer FIN that arrives once our FIN is on its way forgets the stream at
// once, even while the call that sent FIN is still flushing others' frames.
func TestTmuxFinIsPublishedWhenOrdered(t *testing.T) {
	pr, pw := io.Pipe()
	slowFlush := make(chan struct{})
	var cl *tmSession
	c := newHookConn(pr, func(i, size int) error {
		switch i {
		case 1:
			// FIN is going out; a frame queues behind it, so the call
			// that sent FIN goes on to flush it.
			_ = cl.write([]byte("other"))
		case 2:
			<-slowFlush
		}
		return nil
	})
	cl = newTmSession(c, c, c, true, tmClient{})
	t.Cleanup(func() { close(slowFlush); _ = cl.Close() })
	go func() { _, _ = pw.Write(tmuxPreface) }()
	<-cl.confirmed
	st, err := cl.openStream(context.Background(), "a.example:1")
	require.NoError(t, err)
	finDone := make(chan error, 1)
	go func() { finDone <- st.CloseWrite() }()
	require.Eventually(t, func() bool { return len(c.sizes()) == 3 }, 5*time.Second, time.Millisecond)
	go func() { _, _ = pw.Write(appendFrameHeader(nil, frFin, st.id, 0)) }()
	require.Eventually(t, func() bool { return cl.active() == 0 }, 2*time.Second, time.Millisecond,
		"a peer FIN after ours left the stream registered")
	select {
	case err := <-finDone:
		t.Fatal(err, "the FIN call returned before its flush, so the test proves nothing")
	default:
	}
}

// Two readers blocked on one flow each get one of two datagrams that arrive
// together. Run many times: the readers race the arrivals into their waits.
func TestTmuxEveryDatagramReaderWakes(t *testing.T) {
	cl, _ := tmEchoPair(t)
	for i := range 2000 {
		d := newTmDgram(cl, uint64(1001+2*i), true, M.ParseSocksaddr("192.0.2.1:443"))
		got := make(chan error, 2)
		for range 2 {
			go func() {
				b := buf.NewPacket()
				defer b.Release()
				_, err := d.ReadPacket(b)
				got <- err
			}()
		}
		d.push(buf.As([]byte("a")).ToOwned(), d.dest)
		d.push(buf.As([]byte("b")).ToOwned(), d.dest)
		for range 2 {
			select {
			case err := <-got:
				require.NoError(t, err)
			case <-time.After(3 * time.Second):
				t.Fatalf("iteration %d: a reader slept with a datagram queued", i)
			}
		}
	}
}

// A dial waiting behind another's negotiation gives up with its context.
func TestTmuxNegotiationWaitHonoursContext(t *testing.T) {
	e := startTmEgress(t, NewInbound, &tmRouter{}, false)
	ob := e.client(t, NewOutbound, "tmux")
	ob.negSem <- struct{}{}
	t.Cleanup(func() { <-ob.negSem })
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := ob.DialContext(ctx, N.NetworkTCP, M.ParseSocksaddr("192.0.2.1:80"))
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Less(t, time.Since(start), 2*time.Second)
}

// A destination tmux cannot carry fails before any tunnel is dialed.
func TestTmuxBadDestinationDialsNothing(t *testing.T) {
	e := startTmEgress(t, NewInbound, &tmRouter{}, false)
	ob := e.client(t, NewOutbound, "tmux")
	_, err := ob.DialContext(context.Background(), N.NetworkTCP, M.ParseSocksaddrHostPort(strings.Repeat("a", 5000), 80))
	require.ErrorIs(t, err, errTmBadDestination)
	_, err = ob.DialContext(context.Background(), N.NetworkUDP, M.Socksaddr{})
	require.ErrorIs(t, err, errTmBadDestination)
	require.Zero(t, e.tunnels.Load())
}
