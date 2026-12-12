package uotrouter

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/sagernet/sing/common/buf"
	"github.com/sagernet/sing/common/bufio"
	"github.com/sagernet/sing/common/canceler"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/common/uot"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The server conn speaks UoT v2 with sing's own uot.Conn as the client, both
// ways, connected and not, datagrams bigger than its read buffer included.
func TestServerConnSpeaksSingUoT(t *testing.T) {
	for _, connect := range []bool{false, true} {
		a, b := net.Pipe()
		t.Cleanup(func() { _ = a.Close(); _ = b.Close() })
		req := uot.Request{IsConnect: connect, Destination: M.ParseSocksaddr("192.0.2.1:443")}
		client := uot.NewConn(a, req)
		server := newServerConn(b, req)
		server.InitializeReadWaiter(N.ReadWaitOptions{MTU: 65535})
		dests := []M.Socksaddr{
			M.ParseSocksaddr("192.0.2.1:443"), M.ParseSocksaddr("[2001:db8::1]:5353"),
			M.ParseSocksaddrHostPort("example.com", 53), M.ParseSocksaddr("192.0.2.2:443"),
		}
		if connect {
			dests = []M.Socksaddr{req.Destination, req.Destination, req.Destination, req.Destination}
		}
		payloads := [][]byte{bytes.Repeat([]byte{1}, 1200), {2}, bytes.Repeat([]byte{3}, 9000), bytes.Repeat([]byte{4}, 40000)}

		go func() {
			bufs := make([]*buf.Buffer, len(payloads))
			for i, p := range payloads {
				bufs[i] = buf.As(bytes.Clone(p))
			}
			_ = client.WritePacketBatch(bufs, dests)
		}()
		var got [][]byte
		var gotDests []M.Socksaddr
		require.NoError(t, server.SetReadDeadline(time.Now().Add(5*time.Second)))
		for len(got) < len(payloads) {
			bs, ds, err := server.WaitReadPackets()
			require.NoError(t, err)
			for i, x := range bs {
				got = append(got, bytes.Clone(x.Bytes()))
				gotDests = append(gotDests, ds[i])
				x.Release()
			}
		}
		require.Equal(t, payloads, got)
		for i := range dests {
			require.Equal(t, dests[i].String(), gotDests[i].String())
		}

		go func() {
			bufs := make([]*buf.Buffer, len(payloads))
			for i, p := range payloads {
				bufs[i] = buf.As(bytes.Clone(p))
			}
			_ = server.WritePacketBatch(bufs, dests)
		}()
		require.NoError(t, a.SetReadDeadline(time.Now().Add(5*time.Second)))
		for i, p := range payloads {
			pb := buf.NewSize(65535)
			d, err := client.ReadPacket(pb)
			require.NoError(t, err)
			require.Equal(t, p, pb.Bytes())
			require.Equal(t, dests[i].String(), d.String())
			pb.Release()
		}
	}
}

// Datagrams that arrive together are read as one batch.
func TestServerConnReadsBurstAsOneBatch(t *testing.T) {
	a, b := net.Pipe()
	t.Cleanup(func() { _ = a.Close(); _ = b.Close() })
	req := uot.Request{Destination: M.ParseSocksaddr("192.0.2.1:443")}
	server := newServerConn(b, req)
	server.InitializeReadWaiter(N.ReadWaitOptions{})
	var frames []byte
	for range 8 {
		frames, _ = appendAddr(frames, req.Destination)
		frames = append(frames, 0, 3, 'a', 'b', 'c')
	}
	go func() { _, _ = a.Write(frames) }()
	bs, _, err := server.WaitReadPackets()
	require.NoError(t, err)
	assert.Len(t, bs, 8)
	buf.ReleaseMulti(bs)
}

// yamuxPipe returns the two ends of a yamux stream, the stream twiddle
// carries UoT on, whose deadline error is yamux's own rather than
// os.ErrDeadlineExceeded.
func yamuxPipe(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	ca, cb := net.Pipe()
	client, err := yamux.Client(ca, nil)
	require.NoError(t, err)
	server, err := yamux.Server(cb, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close(); _ = server.Close() })
	accepted := make(chan net.Conn, 1)
	go func() {
		s, err := server.AcceptStream()
		if err == nil {
			accepted <- s
		}
		close(accepted)
	}()
	a, err := client.OpenStream()
	require.NoError(t, err)
	// yamux announces a stream with its first frame.
	_, err = a.Write([]byte{})
	require.NoError(t, err)
	b, ok := <-accepted
	require.True(t, ok)
	return a, b
}

func netPipe(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	a, b := net.Pipe()
	t.Cleanup(func() { _ = a.Close(); _ = b.Close() })
	return a, b
}

// An association idle both ways for its timeout ends with its next read;
// writes the other way keep it open, with nothing read, whichever error the
// stream gives for a passed deadline.
func TestServerConnIdleTimeout(t *testing.T) {
	for name, streams := range map[string]func(*testing.T) (net.Conn, net.Conn){"pipe": netPipe, "yamux": yamuxPipe} {
		t.Run(name, func(t *testing.T) { testServerConnIdleTimeout(t, streams) })
	}
}

func testServerConnIdleTimeout(t *testing.T, streams func(*testing.T) (net.Conn, net.Conn)) {
	a, b := streams(t)
	go func() { _, _ = io.Copy(io.Discard, a) }()
	server := newServerConn(b, uot.Request{IsConnect: true, Destination: M.ParseSocksaddr("192.0.2.1:443")})
	require.True(t, server.SetTimeout(300*time.Millisecond))
	server.InitializeReadWaiter(N.ReadWaitOptions{})

	stop := make(chan struct{})
	go func() {
		tick := time.NewTicker(50 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
				_ = server.WritePacket(buf.As([]byte("down")), M.Socksaddr{})
			}
		}
	}()
	start := time.Now()
	done := make(chan error, 1)
	go func() {
		_, _, err := server.WaitReadPackets()
		done <- err
	}()
	time.Sleep(700 * time.Millisecond)
	select {
	case err := <-done:
		t.Fatalf("read ended while the association was active: %v", err)
	default:
	}
	close(stop)
	select {
	case err := <-done:
		require.True(t, isTimeout(err), "read ended with %v", err)
		assert.Less(t, time.Since(start), 1500*time.Millisecond)
	case <-time.After(3 * time.Second):
		t.Fatal("an idle association's read never ended")
	}
}

// The idle timeout counts whole datagrams, not bytes: a peer trickling the
// fragments of one it never finishes doesn't keep the association open,
// and one sending whole datagrams does.
func TestServerConnIdleCountsWholeDatagrams(t *testing.T) {
	trickle := func(a net.Conn, frame []byte, every time.Duration) {
		go func() {
			for {
				for i := range frame {
					if _, err := a.Write(frame[i : i+1]); err != nil {
						return
					}
					time.Sleep(every)
				}
			}
		}()
	}

	t.Run("fragments", func(t *testing.T) {
		a, b := netPipe(t)
		server := newServerConn(b, uot.Request{IsConnect: true, Destination: M.ParseSocksaddr("192.0.2.1:443")})
		require.True(t, server.SetTimeout(300*time.Millisecond))
		// A frame announcing 1000 bytes, sent a byte every 50ms.
		trickle(a, append([]byte{0x03, 0xe8}, make([]byte, 1000)...), 50*time.Millisecond)
		start := time.Now()
		done := make(chan error, 1)
		go func() {
			_, err := server.ReadPacket(buf.NewSize(2048))
			done <- err
		}()
		select {
		case err := <-done:
			require.True(t, isTimeout(err), "read ended with %v", err)
			assert.Less(t, time.Since(start), 1500*time.Millisecond)
		case <-time.After(3 * time.Second):
			t.Fatal("trickled fragments kept the association open")
		}
	})
	t.Run("datagrams", func(t *testing.T) {
		a, b := netPipe(t)
		server := newServerConn(b, uot.Request{IsConnect: true, Destination: M.ParseSocksaddr("192.0.2.1:443")})
		require.True(t, server.SetTimeout(300*time.Millisecond))
		// Whole two-byte datagrams, a byte every 25ms: one every 100ms.
		trickle(a, []byte{0, 2, 'h', 'i'}, 25*time.Millisecond)
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			pb := buf.New()
			_, err := server.ReadPacket(pb)
			pb.Release()
			require.NoError(t, err)
		}
	})
}

// The idle deadline is timed on the monotonic clock, so a step in the wall
// clock neither ends an active association nor keeps an idle one open.
func TestServerConnIdleDeadlineMonotonic(t *testing.T) {
	_, b := netPipe(t)
	server := newServerConn(b, uot.Request{IsConnect: true})
	idle := server.idleFrom(time.Minute)
	assert.Contains(t, idle.String(), " m=", "the idle deadline has no monotonic reading")
	assert.InDelta(t, float64(time.Minute), float64(time.Until(idle)), float64(time.Second))
}

// touch only ever moves the last activity on, whichever of the reader and
// the writer gets there last.
func TestServerConnTouchNeverGoesBack(t *testing.T) {
	_, b := netPipe(t)
	server := newServerConn(b, uot.Request{IsConnect: true})
	later := server.active.Load() + int64(time.Hour)
	server.active.Store(later)
	server.touch()
	assert.Equal(t, later, server.active.Load())

	server = newServerConn(b, uot.Request{IsConnect: true})
	var wg sync.WaitGroup
	stop := make(chan struct{})
	backwards := atomic.Bool{}
	go func() {
		last := server.active.Load()
		for {
			select {
			case <-stop:
				return
			default:
			}
			now := server.active.Load()
			if now < last {
				backwards.Store(true)
			}
			last = now
		}
	}()
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 20000 {
				server.touch()
			}
		}()
	}
	wg.Wait()
	close(stop)
	assert.False(t, backwards.Load(), "the last activity moved back")
}

// slowWriter's writes each take a while to get through, as a stream's do
// under backpressure, and go nowhere.
type slowWriter struct {
	net.Conn
	delay time.Duration
}

func (c *slowWriter) Write(p []byte) (int, error) {
	time.Sleep(c.delay)
	return len(p), nil
}

// A batch written in several stream writes counts as activity as each
// write gets through, so a download-only flow whose batch waits on the
// stream isn't timed out with part of it delivered.
func TestServerConnChunkedWriteKeepsActive(t *testing.T) {
	_, b := netPipe(t)
	stream := &slowWriter{Conn: b, delay: 250 * time.Millisecond}
	server := newServerConn(stream, uot.Request{IsConnect: true, Destination: M.ParseSocksaddr("192.0.2.1:443")})
	require.True(t, server.SetTimeout(300*time.Millisecond))
	done := make(chan error, 1)
	go func() {
		_, err := server.ReadPacket(buf.New())
		done <- err
	}()
	// Two datagrams too big for one write: two stream writes, 250ms each.
	bufs := []*buf.Buffer{buf.As(make([]byte, 40000)), buf.As(make([]byte, 40000))}
	dests := []M.Socksaddr{{}, {}}
	require.NoError(t, server.WritePacketBatch(bufs, dests))
	select {
	case err := <-done:
		t.Fatalf("the read ended while the batch was being written: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
}

// A read deadline a caller sets ends a read even with an idle timeout set.
func TestServerConnCallerDeadline(t *testing.T) {
	a, b := net.Pipe()
	t.Cleanup(func() { _ = a.Close(); _ = b.Close() })
	server := newServerConn(b, uot.Request{IsConnect: true})
	require.True(t, server.SetTimeout(time.Minute))
	require.NoError(t, server.SetReadDeadline(time.Now().Add(100*time.Millisecond)))
	start := time.Now()
	_, err := server.ReadPacket(buf.New())
	require.ErrorIs(t, err, os.ErrDeadlineExceeded)
	assert.Less(t, time.Since(start), time.Second)
}

// Changing the timeout under a blocked read keeps the caller's deadline and
// applies the new idle one, rather than leaving the read without either.
func TestServerConnSetTimeoutDuringRead(t *testing.T) {
	read := func(server *serverConn) <-chan error {
		done := make(chan error, 1)
		go func() {
			_, err := server.ReadPacket(buf.New())
			done <- err
		}()
		time.Sleep(50 * time.Millisecond)
		return done
	}
	wait := func(t *testing.T, done <-chan error) {
		t.Helper()
		select {
		case err := <-done:
			require.ErrorIs(t, err, os.ErrDeadlineExceeded)
		case <-time.After(2 * time.Second):
			t.Fatal("the blocked read lost its deadline")
		}
	}

	t.Run("caller deadline", func(t *testing.T) {
		_, b := netPipe(t)
		server := newServerConn(b, uot.Request{IsConnect: true})
		require.True(t, server.SetTimeout(time.Minute))
		require.NoError(t, server.SetReadDeadline(time.Now().Add(300*time.Millisecond)))
		done := read(server)
		require.True(t, server.SetTimeout(2*time.Minute))
		wait(t, done)
	})
	t.Run("shorter timeout", func(t *testing.T) {
		_, b := netPipe(t)
		server := newServerConn(b, uot.Request{IsConnect: true})
		require.True(t, server.SetTimeout(time.Minute))
		done := read(server)
		require.True(t, server.SetTimeout(200*time.Millisecond))
		wait(t, done)
	})
}

// staleTimerConn's first read blocks until fire is closed and then fails
// with yamux's timeout error, as a yamux read does when the deadline timer
// it armed fires after the deadline was changed.
type staleTimerConn struct {
	net.Conn
	entered chan struct{}
	fire    chan struct{}
	fired   atomic.Bool
}

func (c *staleTimerConn) Read(p []byte) (int, error) {
	if !c.fired.Swap(true) {
		close(c.entered)
		<-c.fire
		return 0, yamux.ErrTimeout
	}
	return c.Conn.Read(p)
}

// A timeout from a deadline that SetTimeout(0) has since cleared, with the
// caller's deadline still ahead, doesn't end the read: it reads again.
func TestServerConnStaleTimeoutAfterSetTimeoutZero(t *testing.T) {
	a, b := netPipe(t)
	stream := &staleTimerConn{Conn: b, entered: make(chan struct{}), fire: make(chan struct{})}
	server := newServerConn(stream, uot.Request{IsConnect: true, Destination: M.ParseSocksaddr("192.0.2.1:443")})
	require.True(t, server.SetTimeout(time.Minute))
	require.NoError(t, server.SetReadDeadline(time.Now().Add(10*time.Second)))

	done := make(chan error, 1)
	pb := buf.New()
	defer pb.Release()
	go func() {
		_, err := server.ReadPacket(pb)
		done <- err
	}()
	<-stream.entered
	require.True(t, server.SetTimeout(0))
	close(stream.fire)
	go func() { _, _ = a.Write([]byte{0, 2, 'h', 'i'}) }()
	select {
	case err := <-done:
		require.NoError(t, err)
		assert.Equal(t, "hi", string(pb.Bytes()))
	case <-time.After(5 * time.Second):
		t.Fatal("the read never retried")
	}
}

// An IPv4 destination sent in IPv4-mapped IPv6 form reads as IPv4, as sing's
// UoT reader gives it, so route rules and destination NAT match it.
func TestServerConnUnmapsMappedIPv4(t *testing.T) {
	mapped := netip.MustParseAddr("::ffff:192.0.2.9").As16()
	frame := append([]byte{0x01}, mapped[:]...)
	frame = append(frame, 0, 53, 0, 2, 'h', 'i')

	a, b := netPipe(t)
	go func() { _, _ = a.Write(frame) }()
	server := newServerConn(b, uot.Request{})
	server.InitializeReadWaiter(N.ReadWaitOptions{})
	bs, ds, err := server.WaitReadPackets()
	require.NoError(t, err)
	buf.ReleaseMulti(bs)

	c, d := netPipe(t)
	go func() { _, _ = c.Write(frame) }()
	sing := uot.NewConn(d, uot.Request{})
	pb := buf.New()
	defer pb.Release()
	want, err := sing.ReadPacket(pb)
	require.NoError(t, err)

	require.Equal(t, want, ds[0])
	assert.True(t, ds[0].Addr.Is4(), "got %v", ds[0])
}

// writeCounter counts the writes to the stream beneath.
type writeCounter struct {
	net.Conn
	writes atomic.Int32
}

func (c *writeCounter) Write(p []byte) (int, error) {
	c.writes.Add(1)
	return c.Conn.Write(p)
}

// A batch from the destination goes out in one stream write, not one per
// datagram.
func TestServerConnWritesBatchInOneWrite(t *testing.T) {
	a, b := netPipe(t)
	go func() { _, _ = io.Copy(io.Discard, a) }()
	stream := &writeCounter{Conn: b}
	server := newServerConn(stream, uot.Request{})
	bufs := make([]*buf.Buffer, 16)
	dests := make([]M.Socksaddr, 16)
	for i := range bufs {
		bufs[i] = buf.As(bytes.Repeat([]byte{byte(i)}, 1200))
		dests[i] = M.ParseSocksaddr("192.0.2.1:443")
	}
	require.NoError(t, server.WritePacketBatch(bufs, dests))
	assert.Equal(t, int32(1), stream.writes.Load())
}

// An empty batch writes nothing, as sing's UoT batch writer does: no
// blocking on a stream nobody reads, no error from a passed write deadline.
func TestServerConnEmptyBatchWritesNothing(t *testing.T) {
	_, b := netPipe(t)
	stream := &writeCounter{Conn: b}
	server := newServerConn(stream, uot.Request{})
	require.NoError(t, server.SetWriteDeadline(time.Now().Add(-time.Second)))
	done := make(chan error, 1)
	go func() { done <- server.WritePacketBatch(nil, nil) }()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("an empty batch blocked")
	}
	assert.Zero(t, stream.writes.Load())
	require.ErrorIs(t, server.WritePacketBatch(nil, []M.Socksaddr{{}}), os.ErrInvalid)
}

type noDeadlineConn struct{ net.Conn }

func (noDeadlineConn) SetReadDeadline(time.Time) error { return errors.ErrUnsupported }

// passConn stands in for a tracker: a packet conn wrapping another.
type passConn struct{ N.PacketConn }

func (c passConn) Upstream() any { return c.PacketConn }

// The canceler takes the conn's own idle timeout, through the trackers
// wrapping it, rather than wrapping it in a timeout conn that would hide its
// batch reads; a stream without read deadlines leaves it to the canceler.
func TestServerConnTimeoutTakenByCanceler(t *testing.T) {
	a, b := net.Pipe()
	t.Cleanup(func() { _ = a.Close(); _ = b.Close() })
	server := newServerConn(b, uot.Request{})
	var wrapped N.PacketConn = passConn{server}
	_, got := canceler.NewPacketConn(context.Background(), wrapped, time.Minute)
	assert.Equal(t, wrapped, got, "the canceler wrapped the conn")
	assert.Equal(t, time.Minute, server.Timeout())
	_, ok := bufio.CreatePacketBatchReadWaiter(server)
	assert.True(t, ok)

	plain := newServerConn(noDeadlineConn{b}, uot.Request{})
	_, got = canceler.NewPacketConn(context.Background(), plain, time.Minute)
	assert.NotEqual(t, N.PacketConn(plain), got, "a conn that can't time out reads wasn't wrapped")
}

// A datagram too big for the copy loop's buffers is dropped, and the flow
// carries on.
func TestServerConnDropsOversizedDatagram(t *testing.T) {
	a, b := net.Pipe()
	t.Cleanup(func() { _ = a.Close(); _ = b.Close() })
	req := uot.Request{IsConnect: true, Destination: M.ParseSocksaddr("192.0.2.1:443")}
	client := uot.NewConn(a, req)
	server := newServerConn(b, req)
	server.InitializeReadWaiter(N.ReadWaitOptions{})
	go func() {
		_ = client.WritePacket(buf.As(bytes.Repeat([]byte{1}, 40000)), req.Destination)
		_ = client.WritePacket(buf.As([]byte("small")), req.Destination)
	}()
	require.NoError(t, server.SetReadDeadline(time.Now().Add(5*time.Second)))
	bs, _, err := server.WaitReadPackets()
	require.NoError(t, err)
	require.Len(t, bs, 1)
	assert.Equal(t, "small", string(bs[0].Bytes()))
	buf.ReleaseMulti(bs)
}
