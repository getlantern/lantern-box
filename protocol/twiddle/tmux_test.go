package twiddle

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"io"
	"net"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/log"
	boxoption "github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common/buf"
	"github.com/sagernet/sing/common/bufio"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/stretchr/testify/require"

	"github.com/getlantern/lantern-box/option"
	tw "github.com/getlantern/twiddle"
)

func outboundMux(newOutbound func(context.Context, adapter.Router, log.ContextLogger, string, option.TwiddleOutboundOptions) (adapter.Outbound, error), mux string) func(context.Context, adapter.Router, log.ContextLogger, string, option.TwiddleOutboundOptions) (adapter.Outbound, error) {
	return func(ctx context.Context, r adapter.Router, lg log.ContextLogger, tag string, o option.TwiddleOutboundOptions) (adapter.Outbound, error) {
		o.Mux = mux
		return newOutbound(ctx, r, lg, tag, o)
	}
}

// TestTmuxRoutesTCPAndUDP: a tmux client through the same egress the yamux
// clients of TestOutboundRoutesTCPAndUDP use, for every protocol type.
func TestTmuxRoutesTCPAndUDP(t *testing.T) {
	for _, v := range versions {
		for _, mode := range []string{"tcp", "udp", "packet"} {
			t.Run(v.name+"/"+mode, func(t *testing.T) {
				testOutboundRoutes(t, v.inbound, outboundMux(v.outbound, "tmux"), v.typ, mode)
			})
		}
	}
}

func TestOutboundRejectsAnUnknownMux(t *testing.T) {
	_, ticket, psk := creds(t)
	_, err := NewOutbound(context.Background(), nil, log.NewNOPFactory().Logger(), "out", option.TwiddleOutboundOptions{
		ServerOptions: boxoption.ServerOptions{Server: "127.0.0.1", ServerPort: 1},
		Ticket:        ticket, PSK: psk, CoverSNI: "www.cloudflare.com", Mux: "smux",
	})
	require.ErrorContains(t, err, "unknown mux")
}

// --- session-level tests, over a pipe ---

// pipeBuffers gives a net.Conn the WriteBuffers tmux writes through.
type pipeBuffers struct{ net.Conn }

func (p pipeBuffers) WriteBuffers(bufs ...[]byte) (int, error) {
	return p.Write(bytes.Join(bufs, nil))
}

type echoHandler struct{}

func (echoHandler) tmStream(_ context.Context, st *tmStream, _ string) {
	_, _ = io.Copy(st, st)
	_ = st.CloseWrite()
}

func (echoHandler) tmDgram(_ context.Context, d *tmDgram) {
	defer func() { _ = d.Close() }()
	for {
		b := buf.NewSize(65535)
		from, err := d.ReadPacket(b)
		if err != nil {
			b.Release()
			return
		}
		if err := d.WritePacket(b, from); err != nil {
			return
		}
	}
}

// prefaceStripper consumes the client's preface as the egress's
// serveSession does before the session exists.
type prefaceStripper struct {
	net.Conn
	done bool
}

func (p *prefaceStripper) Read(b []byte) (int, error) {
	if !p.done {
		p.done = true
		var pre [4]byte
		if _, err := io.ReadFull(p.Conn, pre[:]); err != nil {
			return 0, err
		}
		if !bytes.Equal(pre[:], tmuxPreface) {
			return 0, io.ErrUnexpectedEOF
		}
	}
	return p.Conn.Read(b)
}

func tmPairWith(t *testing.T, h tmHandler) (cl, srv *tmSession) {
	t.Helper()
	a, b := net.Pipe()
	srv = newTmSession(&prefaceStripper{Conn: b}, pipeBuffers{b}, b, false, h)
	go srv.readLoop()
	cl = newTmSession(a, pipeBuffers{a}, a, true, tmClient{})
	go srv.sendPreface()
	t.Cleanup(func() { _ = cl.Close(); _ = srv.Close() })
	return cl, srv
}

func tmEchoPair(t *testing.T) (cl, srv *tmSession) { return tmPairWith(t, echoHandler{}) }

// settleGoroutines waits for the goroutine count to fall to at most want.
func settleGoroutines(t *testing.T, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for runtime.NumGoroutine() > want {
		if time.Now().After(deadline) {
			buf := make([]byte, 1<<20)
			n := runtime.Stack(buf, true)
			t.Fatalf("%d goroutines, want at most %d:\n%s", runtime.NumGoroutine(), want, buf[:n])
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestTmuxStreamsUnderLoad pushes more than a window through many streams at
// once, each echoed, so flow control, write gathering and FIN all run, and
// checks that every stream is forgotten on both ends once closed.
func TestTmuxStreamsUnderLoad(t *testing.T) {
	cl, srv := tmEchoPair(t)
	var wg sync.WaitGroup
	for i := range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			st, err := cl.openStream(context.Background(), "example.com:443")
			if !assertNoErr(t, err) {
				return
			}
			data := make([]byte, 1<<20+i*977)
			_, _ = rand.Read(data)
			go func() {
				_, err := st.Write(data)
				assertNoErr(t, err)
				_ = st.CloseWrite()
			}()
			_ = st.SetReadDeadline(time.Now().Add(30 * time.Second))
			got, err := io.ReadAll(st)
			assertNoErr(t, err)
			if !bytes.Equal(data, got) {
				t.Errorf("stream %d corrupted", i)
			}
			_ = st.Close()
		}()
	}
	wg.Wait()
	require.Eventually(t, func() bool { return cl.active() == 0 && srv.active() == 0 }, 5*time.Second, 10*time.Millisecond,
		"closed streams must be forgotten: client %d, egress %d", cl.active(), srv.active())
}

func assertNoErr(t *testing.T, err error) bool {
	t.Helper()
	if err != nil {
		t.Error(err)
		return false
	}
	return true
}

// sinkHandler holds streams open without reading them.
type sinkHandler struct{ streams chan *tmStream }

func (h sinkHandler) tmStream(_ context.Context, st *tmStream, _ string) { h.streams <- st }
func (sinkHandler) tmDgram(_ context.Context, d *tmDgram)                {}

// TestTmuxFlowControl: a writer to a peer that does not read stops at the
// window, and carries on once the peer reads.
func TestTmuxFlowControl(t *testing.T) {
	h := sinkHandler{streams: make(chan *tmStream, 1)}
	cl, _ := tmPairWith(t, h)
	st, err := cl.openStream(context.Background(), "example.com:443")
	require.NoError(t, err)
	peer := <-h.streams
	data := make([]byte, 3*tmWindowSize)
	_, _ = rand.Read(data)
	require.NoError(t, st.SetWriteDeadline(time.Now().Add(300*time.Millisecond)))
	n, err := st.Write(data)
	require.ErrorIs(t, err, os.ErrDeadlineExceeded)
	require.Equal(t, tmWindowSize, n, "a writer must stop at the window")

	require.NoError(t, st.SetWriteDeadline(time.Time{}))
	done := make(chan error, 1)
	go func() {
		_, err := st.Write(data[n:])
		done <- err
	}()
	got, err := io.ReadAll(io.LimitReader(peer, int64(len(data))))
	require.NoError(t, err)
	require.True(t, bytes.Equal(data, got))
	require.NoError(t, <-done)
}

// rawPeer is a client session whose egress end the test drives by hand.
func rawPeer(t *testing.T, h tmHandler) (srv *tmSession, raw net.Conn) {
	t.Helper()
	a, b := net.Pipe()
	srv = newTmSession(b, pipeBuffers{b}, b, false, h)
	go srv.readLoop()
	go func() { _, _ = io.Copy(io.Discard, a) }()
	t.Cleanup(func() { _ = srv.Close(); _ = a.Close() })
	return srv, a
}

// TestTmuxPeerPastTheWindowIsAProtocolError: a peer that sends more than the
// window allows ends the session rather than growing the queue.
func TestTmuxPeerPastTheWindowIsAProtocolError(t *testing.T) {
	h := sinkHandler{streams: make(chan *tmStream, 1)}
	srv, raw := rawPeer(t, h)
	open := appendFrameHeader(nil, frOpen, 1, uint64(len("a.example:1")))
	open = append(open, "a.example:1"...)
	_, err := raw.Write(open)
	require.NoError(t, err)
	<-h.streams
	chunk := appendFrameHeader(nil, frData, 1, tmMaxFrame)
	chunk = append(chunk, make([]byte, tmMaxFrame)...)
	go func() {
		for i := 0; i <= tmWindowSize/tmMaxFrame; i++ {
			if _, err := raw.Write(chunk); err != nil {
				return
			}
		}
	}()
	select {
	case <-srv.closed:
		require.ErrorIs(t, srv.err, errFlowWindow)
	case <-time.After(5 * time.Second):
		t.Fatal("a peer past the window did not end the session")
	}
}

// TestTmuxRejectsMalformedFrames: frames no tmux client sends end the session.
func TestTmuxRejectsMalformedFrames(t *testing.T) {
	for name, frame := range map[string][]byte{
		"even id":       append(appendFrameHeader(nil, frOpen, 2, 3), "a:1"...),
		"empty open":    appendFrameHeader(nil, frOpen, 1, 0),
		"huge open":     appendFrameHeader(nil, frOpen, 1, tmMaxOpen+1),
		"huge data":     appendFrameHeader(nil, frData, 1, tmMaxFrame+1),
		"huge datagram": appendFrameHeader(nil, frDgram, 1, tmMaxDgram+1),
		"unknown type":  appendFrameHeader(nil, 0x3f, 1, 0),
		"id reused":     append(append(appendFrameHeader(nil, frOpen, 3, 3), "a:1"...), append(appendFrameHeader(nil, frOpen, 1, 3), "a:1"...)...),
	} {
		t.Run(name, func(t *testing.T) {
			srv, raw := rawPeer(t, sinkHandler{streams: make(chan *tmStream, 4)})
			go func() { _, _ = raw.Write(frame) }()
			select {
			case <-srv.closed:
			case <-time.After(5 * time.Second):
				t.Fatal("session survived a malformed frame")
			}
		})
	}
}

func TestTmuxDatagrams(t *testing.T) {
	cl, _ := tmEchoPair(t)
	for _, connect := range []bool{true, false} {
		dest := M.ParseSocksaddr("192.0.2.1:443")
		d, err := cl.openDgram(context.Background(), dest, connect)
		require.NoError(t, err)
		targets := []M.Socksaddr{dest, M.ParseSocksaddr("[2001:db8::1]:53"), M.ParseSocksaddrHostPort("example.com", 53), M.ParseSocksaddr("[::ffff:192.0.2.7]:9")}
		if connect {
			targets = []M.Socksaddr{dest}
		}
		require.NoError(t, d.SetReadDeadline(time.Now().Add(10*time.Second)))
		for i := range 300 {
			p := bytes.Repeat([]byte{byte(i)}, 1+i*4)
			to := targets[i%len(targets)]
			if to.IsDomain() {
				require.NoError(t, d.WritePacket(buf.As(bytes.Clone(p)), to))
			} else {
				_, err := d.WriteTo(p, to.UDPAddr())
				require.NoError(t, err)
			}
			got := buf.NewPacket()
			from, err := d.ReadPacket(got)
			require.NoError(t, err)
			require.Equal(t, p, got.Bytes())
			want := to
			if !to.IsDomain() {
				want.Addr = to.Addr.Unmap()
			}
			require.Equal(t, want.String(), from.String())
			got.Release()
		}
		require.NoError(t, d.Close())
	}
	require.Eventually(t, func() bool { return cl.active() == 0 }, 5*time.Second, 10*time.Millisecond)
}

// dgramHandler hands the egress's flows to the test.
type dgramHandler struct{ flows chan *tmDgram }

func (dgramHandler) tmStream(_ context.Context, st *tmStream, _ string) { st.fail(errStreamReset) }
func (h dgramHandler) tmDgram(_ context.Context, d *tmDgram)            { h.flows <- d }

// TestTmuxDatagramBatchRead: the egress hands a copy loop a burst at once,
// no more than it asks for, each datagram with the headroom it asks for.
func TestTmuxDatagramBatchRead(t *testing.T) {
	h := dgramHandler{flows: make(chan *tmDgram, 1)}
	cl, _ := tmPairWith(t, h)
	dest := M.ParseSocksaddr("192.0.2.1:443")
	d, err := cl.openDgram(context.Background(), dest, true)
	require.NoError(t, err)
	_, err = d.Write([]byte("first"))
	require.NoError(t, err)
	egress := <-h.flows

	// The first datagram arrives before the copy loop's options: it is
	// copied into a buffer with headroom. Those after are read into one.
	require.Eventually(t, func() bool { egress.mu.Lock(); defer egress.mu.Unlock(); return len(egress.q) == 1 }, 5*time.Second, time.Millisecond)
	opts := N.ReadWaitOptions{FrontHeadroom: 16, RearHeadroom: 8, BatchSize: 4}
	require.False(t, egress.InitializeReadWaiter(opts))
	bufs := make([]*buf.Buffer, 9)
	dests := make([]M.Socksaddr, 9)
	for i := range bufs {
		bufs[i] = buf.As([]byte{byte(i), 1, 2, 3})
		dests[i] = dest
	}
	require.NoError(t, d.WritePacketBatch(bufs, dests))
	require.Eventually(t, func() bool { egress.mu.Lock(); defer egress.mu.Unlock(); return len(egress.q) == 10 }, 5*time.Second, time.Millisecond)
	var total int
	for total < 10 {
		got, gotDests, err := egress.WaitReadPackets()
		require.NoError(t, err)
		require.LessOrEqual(t, len(got), 4)
		require.Len(t, gotDests, len(got))
		for _, b := range got {
			require.GreaterOrEqual(t, b.Start(), 16)
			require.GreaterOrEqual(t, b.FreeLen(), 8)
			b.ExtendHeader(16)
			b.Extend(8)
		}
		total += len(got)
		buf.ReleaseMulti(got)
	}

	// Through sing's batch copy into a batch writer, a burst already queued
	// is one write.
	bufs = bufs[:0]
	for i := 0; i < 6; i++ {
		bufs = append(bufs, buf.As(bytes.Repeat([]byte{byte(i)}, 100)))
	}
	require.NoError(t, d.WritePacketBatch(bufs, dests[:6]))
	require.Eventually(t, func() bool { egress.mu.Lock(); defer egress.mu.Unlock(); return len(egress.q) == 6 }, 5*time.Second, time.Millisecond)
	w := &batchWriter{}
	go func() {
		_, _ = bufio.CopyPacket(w, egress)
	}()
	require.Eventually(t, func() bool { return w.packets.Load() == 6 }, 5*time.Second, time.Millisecond)
	require.Equal(t, int64(1), w.batches.Load(), "a burst was not read as a batch")
	require.NoError(t, d.Close())
}

type batchWriter struct {
	N.PacketConn
	batches, packets atomic.Int64
}

func (w *batchWriter) WritePacket(b *buf.Buffer, _ M.Socksaddr) error {
	b.Release()
	w.batches.Add(1)
	w.packets.Add(1)
	return nil
}

func (w *batchWriter) WritePacketBatch(bufs []*buf.Buffer, _ []M.Socksaddr) error {
	buf.ReleaseMulti(bufs)
	w.batches.Add(1)
	w.packets.Add(int64(len(bufs)))
	return nil
}

func (w *batchWriter) CreatePacketBatchWriter() (N.PacketBatchWriter, bool) { return w, true }

// TestTmuxDatagramQueueIsBounded: a flow nobody reads drops past its queue.
func TestTmuxDatagramQueueIsBounded(t *testing.T) {
	h := dgramHandler{flows: make(chan *tmDgram, 1)}
	cl, _ := tmPairWith(t, h)
	d, err := cl.openDgram(context.Background(), M.ParseSocksaddr("192.0.2.1:443"), true)
	require.NoError(t, err)
	for range tmDgramQueue + 100 {
		_, err := d.Write([]byte("x"))
		require.NoError(t, err)
	}
	egress := <-h.flows
	_, err = d.Write([]byte("last"))
	require.NoError(t, err)
	// Datagrams after the queue filled are dropped; once it drains, new ones
	// arrive again.
	time.Sleep(100 * time.Millisecond)
	egress.mu.Lock()
	queued := len(egress.q)
	egress.mu.Unlock()
	require.Equal(t, tmDgramQueue, queued)
}

// TestTmuxDatagramIdleTimeout: a flow given a timeout ends its read once
// silent both ways for it, as sing-box's canceler expects.
func TestTmuxDatagramIdleTimeout(t *testing.T) {
	h := dgramHandler{flows: make(chan *tmDgram, 1)}
	cl, _ := tmPairWith(t, h)
	d, err := cl.openDgram(context.Background(), M.ParseSocksaddr("192.0.2.1:443"), true)
	require.NoError(t, err)
	_, err = d.Write([]byte("x"))
	require.NoError(t, err)
	egress := <-h.flows
	require.True(t, egress.SetTimeout(150*time.Millisecond))
	b := buf.NewPacket()
	_, err = egress.ReadPacket(b)
	require.NoError(t, err)
	start := time.Now()
	_, err = egress.ReadPacket(b)
	require.ErrorIs(t, err, os.ErrDeadlineExceeded)
	require.GreaterOrEqual(t, time.Since(start), 100*time.Millisecond)
	b.Release()
}

// TestTmuxCloseReleasesEverything: closing a session fails every stream and
// flow on it, releases what they had queued, and leaves no goroutine behind.
func TestTmuxCloseReleasesEverything(t *testing.T) {
	base := runtime.NumGoroutine()
	h := sinkHandler{streams: make(chan *tmStream, 8)}
	a, b := net.Pipe()
	srv := newTmSession(&prefaceStripper{Conn: b}, pipeBuffers{b}, b, false, h)
	go srv.readLoop()
	cl := newTmSession(a, pipeBuffers{a}, a, true, tmClient{})
	go srv.sendPreface()
	var peers []*tmStream
	var mine []*tmStream
	for range 4 {
		st, err := cl.openStream(context.Background(), "example.com:443")
		require.NoError(t, err)
		_, err = st.Write(make([]byte, 100<<10))
		require.NoError(t, err)
		mine = append(mine, st)
		peers = append(peers, <-h.streams)
	}
	d, err := cl.openDgram(context.Background(), M.ParseSocksaddr("192.0.2.1:53"), false)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		for _, p := range peers {
			p.mu.Lock()
			n := p.qlen
			p.mu.Unlock()
			if n != 100<<10 {
				return false
			}
		}
		return true
	}, 5*time.Second, time.Millisecond)

	blocked := make(chan error, 1)
	go func() {
		_, err := mine[0].Read(make([]byte, 1))
		blocked <- err
	}()
	require.NoError(t, cl.Close())
	select {
	case err := <-blocked:
		require.ErrorIs(t, err, errTmuxClosed)
	case <-time.After(5 * time.Second):
		t.Fatal("a blocked read survived the session")
	}
	<-srv.closed
	for _, p := range peers {
		p.mu.Lock()
		require.Nil(t, p.q, "a closed session's stream kept its queue")
		p.mu.Unlock()
		_, err := p.Write([]byte("x"))
		require.Error(t, err)
	}
	_, err = d.Write([]byte("x"))
	require.Error(t, err)
	_, err = cl.openStream(context.Background(), "example.com:443")
	require.ErrorIs(t, err, errTmuxClosed)
	settleGoroutines(t, base)
}

// TestTmuxGoAway: a session told to go away refuses new streams and keeps
// those running, then closes once they end.
func TestTmuxGoAway(t *testing.T) {
	cl, srv := tmEchoPair(t)
	st, err := cl.openStream(context.Background(), "example.com:443")
	require.NoError(t, err)
	d, err := cl.openDgram(context.Background(), M.ParseSocksaddr("192.0.2.1:53"), true)
	require.NoError(t, err)
	_, err = st.Write([]byte("before"))
	require.NoError(t, err)
	require.Eventually(t, func() bool { return srv.active() == 2 }, 5*time.Second, time.Millisecond)

	srv.GoAway()
	require.Eventually(t, cl.goingAway, 5*time.Second, time.Millisecond)
	_, err = cl.openStream(context.Background(), "example.com:443")
	require.ErrorIs(t, err, errTmGoAway)
	_, err = cl.openDgram(context.Background(), M.ParseSocksaddr("192.0.2.1:53"), true)
	require.ErrorIs(t, err, errTmGoAway)

	_, err = st.Write([]byte(" after"))
	require.NoError(t, err)
	require.NoError(t, st.CloseWrite())
	got, err := io.ReadAll(st)
	require.NoError(t, err)
	require.Equal(t, "before after", string(got))
	_, err = d.Write([]byte("dgram"))
	require.NoError(t, err)
	p := make([]byte, 16)
	n, err := d.Read(p)
	require.NoError(t, err)
	require.Equal(t, "dgram", string(p[:n]))
	require.False(t, cl.IsClosed())

	require.NoError(t, st.Close())
	require.NoError(t, d.Close())
	for _, s := range []*tmSession{cl, srv} {
		select {
		case <-s.closed:
		case <-time.After(5 * time.Second):
			t.Fatal("a drained session did not close")
		}
	}
}

// TestTmuxStreamCloseTimesOut: a stream closed locally whose peer never sends
// FIN is reset and forgotten after tmCloseTimeout.
func TestTmuxStreamCloseTimesOut(t *testing.T) {
	old := tmCloseTimeout
	tmCloseTimeout = 100 * time.Millisecond
	t.Cleanup(func() { tmCloseTimeout = old })
	h := sinkHandler{streams: make(chan *tmStream, 1)}
	cl, srv := tmPairWith(t, h)
	st, err := cl.openStream(context.Background(), "example.com:443")
	require.NoError(t, err)
	_, err = st.Write([]byte("x"))
	require.NoError(t, err)
	peer := <-h.streams
	require.NoError(t, st.Close())
	_, err = st.Read(make([]byte, 1))
	require.ErrorIs(t, err, net.ErrClosed)
	// The peer reads what was sent, then EOF, and never closes.
	got, err := io.ReadAll(peer)
	require.NoError(t, err)
	require.Equal(t, "x", string(got))
	require.Eventually(t, func() bool { return cl.active() == 0 && srv.active() == 0 }, 5*time.Second, 10*time.Millisecond)
	_, err = peer.Write([]byte("late"))
	require.ErrorIs(t, err, errStreamReset)
}

// TestTmuxCloseWriteHalfCloses: CloseWrite leaves the stream readable.
func TestTmuxCloseWriteHalfCloses(t *testing.T) {
	h := sinkHandler{streams: make(chan *tmStream, 1)}
	cl, _ := tmPairWith(t, h)
	st, err := cl.openStream(context.Background(), "example.com:443")
	require.NoError(t, err)
	require.NoError(t, st.CloseWrite())
	_, err = st.Write([]byte("x"))
	require.ErrorIs(t, err, net.ErrClosed)
	peer := <-h.streams
	got, err := io.ReadAll(peer)
	require.NoError(t, err)
	require.Empty(t, got)
	_, err = peer.Write([]byte("reply"))
	require.NoError(t, err)
	require.NoError(t, peer.Close())
	got, err = io.ReadAll(st)
	require.NoError(t, err)
	require.Equal(t, "reply", string(got))
	require.Eventually(t, func() bool { return cl.active() == 0 }, 5*time.Second, 10*time.Millisecond)
}

// TestTmuxKeepaliveClosesASilentEgress: a client that hears nothing from the
// egress across two pings closes the session.
func TestTmuxKeepaliveClosesASilentEgress(t *testing.T) {
	old := tmKeepAlive
	tmKeepAlive = 50 * time.Millisecond
	t.Cleanup(func() { tmKeepAlive = old })
	a, b := net.Pipe()
	t.Cleanup(func() { _ = b.Close() })
	go func() {
		_, _ = b.Write(tmuxPreface)
		_, _ = io.Copy(io.Discard, b)
	}()
	cl := newTmSession(a, pipeBuffers{a}, a, true, tmClient{})
	select {
	case <-cl.closed:
		require.ErrorContains(t, cl.err, "no reply")
	case <-time.After(5 * time.Second):
		t.Fatal("a silent egress kept the session open")
	}
}

// TestTmuxKeepaliveSparesALiveEgress: pongs keep a quiet session open.
func TestTmuxKeepaliveSparesALiveEgress(t *testing.T) {
	old := tmKeepAlive
	tmKeepAlive = 20 * time.Millisecond
	t.Cleanup(func() { tmKeepAlive = old })
	cl, _ := tmEchoPair(t)
	time.Sleep(200 * time.Millisecond)
	require.False(t, cl.IsClosed())
}

// writeRecorder records each tunnel write's size, blocking the first until
// released, so the writes behind it queue.
type writeRecorder struct {
	mu      sync.Mutex
	sizes   []int
	first   chan struct{}
	started chan struct{}
	once    sync.Once
	done    chan struct{}
	closing sync.Once
}

func (w *writeRecorder) WriteBuffers(bufs ...[]byte) (int, error) {
	n := 0
	for _, b := range bufs {
		n += len(b)
	}
	w.once.Do(func() {
		close(w.started)
		<-w.first
	})
	w.mu.Lock()
	w.sizes = append(w.sizes, n)
	w.mu.Unlock()
	return n, nil
}

func (w *writeRecorder) Read([]byte) (int, error) {
	<-w.done
	return 0, net.ErrClosed
}
func (w *writeRecorder) Write(b []byte) (int, error) { return w.WriteBuffers(b) }
func (w *writeRecorder) Close() error {
	w.closing.Do(func() { close(w.done) })
	return nil
}
func (w *writeRecorder) LocalAddr() net.Addr                { return tmAddr{} }
func (w *writeRecorder) RemoteAddr() net.Addr               { return tmAddr{} }
func (w *writeRecorder) SetDeadline(time.Time) error        { return nil }
func (w *writeRecorder) SetReadDeadline(time.Time) error    { return nil }
func (w *writeRecorder) SetWriteDeadline(t time.Time) error { return nil }

// TestTmuxClientCoalescingIsCapped: datagrams queued behind a client's write
// leave in writes of at most tmClientCoalesce bytes, so they make
// packet-sized records; the egress sends what is queued as one write.
func TestTmuxClientCoalescingIsCapped(t *testing.T) {
	for _, client := range []bool{true, false} {
		w := &writeRecorder{first: make(chan struct{}), started: make(chan struct{}), done: make(chan struct{})}
		s := newTmSession(w, w, w, client, tmClient{})
		s.preface = nil
		d := newTmDgram(s, 1, true, M.ParseSocksaddr("192.0.2.1:443"))
		go func() { _ = s.writeControl(frPing, 0, 0) }()
		<-w.started
		const n, size = 40, 300
		for range n {
			_, err := d.Write(make([]byte, size))
			require.NoError(t, err)
		}
		// One datagram larger than the cap still goes whole.
		_, err := d.Write(make([]byte, 3000))
		require.NoError(t, err)
		close(w.first)
		require.Eventually(t, func() bool {
			w.mu.Lock()
			defer w.mu.Unlock()
			if len(w.sizes) < 2 {
				return false
			}
			total := 0
			for _, sz := range w.sizes[1:] {
				total += sz
			}
			return len(w.sizes) > 1 && total == n*(size+4)+3000+4
		}, 5*time.Second, time.Millisecond)
		w.mu.Lock()
		sizes := w.sizes[1:]
		w.mu.Unlock()
		if client {
			for i, sz := range sizes {
				if sz > tmClientCoalesce && sz != 3004 {
					t.Errorf("client write %d of %d bytes past the cap", i, sz)
				}
			}
			require.Greater(t, len(sizes), 2)
		} else {
			require.Len(t, sizes, 1, "the egress sends what is queued as one write")
		}
		_ = s.Close()
	}
}

// TestTmuxClientPadsItsFirstWrite: a client's first write is long enough for
// a yamux-only egress to read a whole header and reject it.
func TestTmuxClientPadsItsFirstWrite(t *testing.T) {
	a, b := net.Pipe()
	t.Cleanup(func() { _ = a.Close(); _ = b.Close() })
	cl := newTmSession(a, pipeBuffers{a}, a, true, tmClient{})
	t.Cleanup(func() { _ = cl.Close() })
	go func() { _ = cl.writeControl(frPing, 0, 0) }()
	got := make([]byte, 64)
	n, err := b.Read(got)
	require.NoError(t, err)
	require.GreaterOrEqual(t, n, yamuxHeaderMin)
	require.Equal(t, tmuxPreface, got[:4])
}

// --- end-to-end through the inbound and outbound ---

// tmRouter echoes streams and datagrams without blocking on a channel, and
// can hand each routed conn to wrap first.
type tmRouter struct {
	adapter.Router
	wrap       func(ctx context.Context, conn net.Conn, md adapter.InboundContext) net.Conn
	wrapPacket func(ctx context.Context, conn N.PacketConn, md adapter.InboundContext) N.PacketConn
	streams    atomic.Int64
	flows      atomic.Int64
}

func (r *tmRouter) RouteConnection(ctx context.Context, conn net.Conn, md adapter.InboundContext) error {
	r.RouteConnectionEx(ctx, conn, md, nil)
	return nil
}

func (r *tmRouter) RoutePacketConnection(ctx context.Context, conn N.PacketConn, md adapter.InboundContext) error {
	r.RoutePacketConnectionEx(ctx, conn, md, nil)
	return nil
}

func (r *tmRouter) RouteConnectionEx(ctx context.Context, conn net.Conn, md adapter.InboundContext, onClose N.CloseHandlerFunc) {
	r.streams.Add(1)
	if r.wrap != nil {
		conn = r.wrap(ctx, conn, md)
	}
	go func() {
		_, err := io.Copy(conn, conn)
		_ = conn.Close()
		closeHandled(onClose, err)
	}()
}

func (r *tmRouter) RoutePacketConnectionEx(ctx context.Context, conn N.PacketConn, md adapter.InboundContext, onClose N.CloseHandlerFunc) {
	r.flows.Add(1)
	if r.wrapPacket != nil {
		conn = r.wrapPacket(ctx, conn, md)
	}
	go func() {
		defer func() { _ = conn.Close() }()
		for {
			packet := buf.NewPacket()
			destination, err := conn.ReadPacket(packet)
			if err == nil {
				err = conn.WritePacket(packet, destination)
			} else {
				packet.Release()
			}
			if err != nil {
				closeHandled(onClose, err)
				return
			}
		}
	}()
}

type inboundFunc = func(context.Context, adapter.Router, log.ContextLogger, string, option.TwiddleInboundOptions) (adapter.Inbound, error)

// egress is an inbound behind a listener that serves every connection with
// whichever inbound is current.
type egress struct {
	ib      atomic.Pointer[Inbound]
	ln      net.Listener
	key     string
	tunnels atomic.Int64
}

func newTestInbound(t *testing.T, newInbound inboundFunc, router adapter.Router, yamuxOnly bool, key string) *Inbound {
	t.Helper()
	in, err := newInbound(context.Background(), router, log.NewNOPFactory().Logger(), "in", option.TwiddleInboundOptions{
		TicketKey: key, MasqueradeUpstream: "www.cloudflare.com:443",
	})
	require.NoError(t, err)
	ib := in.(*Inbound)
	ib.yamuxOnly = yamuxOnly
	t.Cleanup(func() { _ = ib.Close() })
	return ib
}

func startTmEgress(t *testing.T, newInbound inboundFunc, router adapter.Router, yamuxOnly bool) *egress {
	t.Helper()
	key, _, _ := creds(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	e := &egress{ln: ln, key: key}
	e.ib.Store(newTestInbound(t, newInbound, router, yamuxOnly, key))
	var mu sync.Mutex
	var open []net.Conn
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			e.tunnels.Add(1)
			mu.Lock()
			open = append(open, c)
			mu.Unlock()
			go e.ib.Load().NewConnection(context.Background(), c, adapter.InboundContext{}, func(error) {})
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		for _, c := range open {
			_ = c.Close()
		}
		mu.Unlock()
	})
	return e
}

// client builds an outbound with its own credential for the egress.
func (e *egress) client(t *testing.T, newOutbound func(context.Context, adapter.Router, log.ContextLogger, string, option.TwiddleOutboundOptions) (adapter.Outbound, error), mux string) *Outbound {
	t.Helper()
	ticket, psk := issue(t, e.key)
	ob, err := newOutbound(context.Background(), nil, log.NewNOPFactory().Logger(), "out", option.TwiddleOutboundOptions{
		ServerOptions: boxoption.ServerOptions{Server: "127.0.0.1", ServerPort: uint16(e.ln.Addr().(*net.TCPAddr).Port)},
		Ticket:        ticket, PSK: psk, CoverSNI: "www.cloudflare.com", Mux: mux, ConnectTimeout: "10s",
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = ob.(*Outbound).Close() })
	return ob.(*Outbound)
}

var clientIDs atomic.Uint64

func issue(t *testing.T, keyHex string) (ticketB64, pskHex string) {
	t.Helper()
	raw, err := hex.DecodeString(keyHex)
	require.NoError(t, err)
	key, err := tw.TicketKeyFromWire(raw)
	require.NoError(t, err)
	c, err := key.Issue(clientIDs.Add(1)+100, tw.DefaultTicketLen)
	require.NoError(t, err)
	return base64.StdEncoding.EncodeToString(c.Ticket), hex.EncodeToString(c.PSK[:])
}

// echoTCP checks a TCP round trip of n bytes through ob.
func echoTCP(t *testing.T, ob *Outbound, n int) {
	t.Helper()
	conn, err := ob.DialContext(context.Background(), N.NetworkTCP, M.ParseSocksaddr("192.0.2.1:80"))
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	require.NoError(t, conn.SetDeadline(time.Now().Add(20*time.Second)))
	data := make([]byte, n)
	_, _ = rand.Read(data)
	errc := make(chan error, 1)
	go func() {
		_, err := conn.Write(data)
		errc <- err
	}()
	got := make([]byte, n)
	_, err = io.ReadFull(conn, got)
	require.NoError(t, err)
	require.NoError(t, <-errc)
	require.True(t, bytes.Equal(data, got))
}

// echoUDP checks datagram round trips through ob, connected and not.
func echoUDP(t *testing.T, ob *Outbound) {
	t.Helper()
	dest := M.ParseSocksaddr("192.0.2.1:53")
	conn, err := ob.DialContext(context.Background(), N.NetworkUDP, dest)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	require.NoError(t, conn.SetDeadline(time.Now().Add(10*time.Second)))
	for _, size := range []int{1, 1200, 4000} {
		p := bytes.Repeat([]byte{byte(size)}, size)
		_, err = conn.Write(p)
		require.NoError(t, err)
		got := make([]byte, 8192)
		n, err := conn.Read(got)
		require.NoError(t, err)
		require.Equal(t, p, got[:n])
	}
	pc, err := ob.ListenPacket(context.Background(), dest)
	require.NoError(t, err)
	defer func() { _ = pc.Close() }()
	require.NoError(t, pc.SetDeadline(time.Now().Add(10*time.Second)))
	for _, to := range []M.Socksaddr{dest, M.ParseSocksaddr("[2001:db8::1]:5353")} {
		_, err = pc.WriteTo([]byte("hello"), to.UDPAddr())
		require.NoError(t, err)
		got := make([]byte, 64)
		n, from, err := pc.ReadFrom(got)
		require.NoError(t, err)
		require.Equal(t, "hello", string(got[:n]))
		require.Equal(t, to.String(), M.SocksaddrFromNet(from).String())
	}
}

// TestTmuxFallsBackToYamuxOnAnOldEgress: against an egress that speaks only
// yamux, a tmux client's first dial lands on yamux, and so does every later
// one, without a failed connection.
func TestTmuxFallsBackToYamuxOnAnOldEgress(t *testing.T) {
	for _, v := range versions {
		t.Run(v.name, func(t *testing.T) {
			e := startTmEgress(t, v.inbound, &tmRouter{}, true)
			ob := e.client(t, v.outbound, "tmux")
			echoTCP(t, ob, 64<<10)
			require.Equal(t, muxYamux, ob.muxState.Load())
			echoUDP(t, ob)
			echoTCP(t, ob, 1000)
			// The rejected tmux tunnel, then one yamux tunnel.
			require.Equal(t, int64(2), e.tunnels.Load())
			ob.sessMu.Lock()
			tm := ob.tm
			ob.sessMu.Unlock()
			require.Nil(t, tm)
		})
	}
}

// TestTmuxConfirmsOnANewEgress: against an egress with tmux the outbound
// stays on tmux, on one tunnel, and its later dials do not wait.
func TestTmuxConfirmsOnANewEgress(t *testing.T) {
	for _, v := range versions {
		t.Run(v.name, func(t *testing.T) {
			e := startTmEgress(t, v.inbound, &tmRouter{}, false)
			ob := e.client(t, v.outbound, "tmux")
			echoTCP(t, ob, 64<<10)
			require.Equal(t, muxTmux, ob.muxState.Load())
			echoUDP(t, ob)
			echoTCP(t, ob, 1000)
			require.Equal(t, int64(1), e.tunnels.Load())
			ob.sessMu.Lock()
			sess := ob.sess
			ob.sessMu.Unlock()
			require.Nil(t, sess, "a tmux outbound opened a yamux tunnel")
		})
	}
}

// TestMixedClientsShareAnEgress: yamux and tmux clients at once through one
// inbound, for every protocol type.
func TestMixedClientsShareAnEgress(t *testing.T) {
	for _, v := range versions {
		t.Run(v.name, func(t *testing.T) {
			router := &tmRouter{}
			e := startTmEgress(t, v.inbound, router, false)
			var wg sync.WaitGroup
			for i := range 6 {
				mux := []string{"yamux", "tmux", ""}[i%3]
				ob := e.client(t, v.outbound, mux)
				wg.Add(1)
				go func() {
					defer wg.Done()
					for range 3 {
						echoTCP(t, ob, 200<<10)
					}
					echoUDP(t, ob)
				}()
			}
			wg.Wait()
			require.Equal(t, int64(6*3), router.streams.Load())
		})
	}
}

// TestInboundCloseSendsTmuxClientsAway: closing the inbound tells tmux
// sessions to go away. A stream running carries on; the next dial opens a
// new tunnel.
func TestInboundCloseSendsTmuxClientsAway(t *testing.T) {
	for _, v := range versions {
		t.Run(v.name, func(t *testing.T) {
			router := &tmRouter{}
			e := startTmEgress(t, v.inbound, router, false)
			ob := e.client(t, v.outbound, "tmux")
			conn, err := ob.DialContext(context.Background(), N.NetworkTCP, M.ParseSocksaddr("192.0.2.1:80"))
			require.NoError(t, err)
			defer func() { _ = conn.Close() }()
			require.NoError(t, conn.SetDeadline(time.Now().Add(10*time.Second)))
			_, err = conn.Write([]byte("one"))
			require.NoError(t, err)
			_, err = io.ReadFull(conn, make([]byte, 3))
			require.NoError(t, err)

			// A new inbound takes the listener, as after a reload.
			old := e.ib.Load()
			e.ib.Store(newTestInbound(t, v.inbound, router, false, e.key))
			require.NoError(t, old.Close())
			ob.sessMu.Lock()
			s := ob.tm
			ob.sessMu.Unlock()
			require.Eventually(t, s.goingAway, 5*time.Second, time.Millisecond)

			_, err = conn.Write([]byte("two"))
			require.NoError(t, err)
			got := make([]byte, 3)
			_, err = io.ReadFull(conn, got)
			require.NoError(t, err)
			require.Equal(t, "two", string(got))

			echoTCP(t, ob, 1000)
			require.Equal(t, int64(2), e.tunnels.Load())
			require.False(t, s.IsClosed(), "a session going away closed with a stream on it")
			require.NoError(t, conn.Close())
			select {
			case <-s.closed:
			case <-time.After(5 * time.Second):
				t.Fatal("the drained session did not close")
			}
		})
	}
}

// TestTmuxOutboundCloseLeavesNothing: closing outbound and inbound ends every
// session, stream and flow, with no goroutine left.
func TestTmuxOutboundCloseLeavesNothing(t *testing.T) {
	base := runtime.NumGoroutine()
	func() {
		router := &tmRouter{}
		e := startTmEgress(t, NewInbound2, router, false)
		ob := e.client(t, NewOutbound2, "tmux")
		var conns []net.Conn
		for range 4 {
			c, err := ob.DialContext(context.Background(), N.NetworkTCP, M.ParseSocksaddr("192.0.2.1:80"))
			require.NoError(t, err)
			_, err = c.Write(make([]byte, 64<<10))
			require.NoError(t, err)
			conns = append(conns, c)
		}
		pc, err := ob.ListenPacket(context.Background(), M.ParseSocksaddr("192.0.2.1:53"))
		require.NoError(t, err)
		_, err = pc.WriteTo([]byte("x"), M.ParseSocksaddr("192.0.2.1:53").UDPAddr())
		require.NoError(t, err)
		require.Eventually(t, func() bool { return router.streams.Load() == 4 && router.flows.Load() == 1 }, 10*time.Second, time.Millisecond)
		require.NoError(t, ob.Close())
		for _, c := range conns {
			_, err := c.Read(make([]byte, 1<<20))
			for err == nil {
				_, err = c.Read(make([]byte, 1<<20))
			}
		}
		_, err = ob.DialContext(context.Background(), N.NetworkTCP, M.ParseSocksaddr("192.0.2.1:80"))
		require.ErrorIs(t, err, net.ErrClosed)
		_ = e.ln.Close()
		_ = e.ib.Load().Close()
	}()
	settleGoroutines(t, base+2)
}
