package twiddle

import (
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	tw "github.com/getlantern/twiddle"
	"github.com/hashicorp/yamux"
	"github.com/stretchr/testify/require"
)

// writeLog records each write that reaches the conn under muxConn.
type writeLog struct {
	net.Conn
	mu     sync.Mutex
	writes [][]byte
}

func (w *writeLog) Write(b []byte) (int, error) {
	w.mu.Lock()
	w.writes = append(w.writes, bytes.Clone(b))
	w.mu.Unlock()
	return w.Conn.Write(b)
}

// WriteBuffers logs the buffers as the one write twiddle would shape them as.
func (w *writeLog) WriteBuffers(bufs ...[]byte) (int, error) {
	return w.Write(bytes.Join(bufs, nil))
}

func header(typ uint8, length uint32) []byte {
	h := make([]byte, yamuxHeaderLen)
	h[1] = typ
	binary.BigEndian.PutUint32(h[4:8], 1)
	binary.BigEndian.PutUint32(h[8:12], length)
	return h
}

func TestMuxConnSendsADataFrameInOneWrite(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	log := &writeLog{Conn: a}
	c := newMuxConn(log, nil)
	go io.Copy(io.Discard, b)

	n, err := c.Write(header(yamuxTypeData, 5))
	require.NoError(t, err)
	require.Equal(t, yamuxHeaderLen, n)
	require.Empty(t, log.writes, "a data header must wait for its body")
	n, err = c.Write([]byte("hello"))
	require.NoError(t, err)
	require.Equal(t, 5, n)
	require.Equal(t, [][]byte{append(header(yamuxTypeData, 5), "hello"...)}, log.writes)

	// No body follows these, so holding one would stall the peer.
	for _, h := range [][]byte{
		header(1, 1<<16),         // window update
		header(2, 7),             // ping
		header(3, 0),             // go away
		header(yamuxTypeData, 0), // SYN/FIN/RST on an empty data frame
	} {
		log.writes = nil
		_, err := c.Write(h)
		require.NoError(t, err)
		require.Equal(t, [][]byte{h}, log.writes, "type %d went unsent", h[1])
	}
}

// TestYamuxOverMuxConnNeverSendsABareDataHeader runs real yamux so the test
// breaks if a yamux upgrade changes how the send loop writes a frame.
func TestYamuxOverMuxConnNeverSendsABareDataHeader(t *testing.T) {
	ca, cb := net.Pipe()
	log := &writeLog{Conn: ca}
	client, err := yamux.Client(newMuxConn(log, nil), muxConfig())
	require.NoError(t, err)
	defer client.Close()
	server, err := yamux.Server(cb, muxConfig())
	require.NoError(t, err)
	defer server.Close()

	payload := bytes.Repeat([]byte("twiddle!"), 40<<10)
	got := make(chan []byte, 1)
	go func() {
		s, err := server.Accept()
		if err != nil {
			got <- nil
			return
		}
		b, _ := io.ReadAll(s)
		got <- b
	}()
	s, err := client.Open()
	require.NoError(t, err)
	for off := 0; off < len(payload); off += 32 << 10 {
		_, err = s.Write(payload[off:min(off+32<<10, len(payload))])
		require.NoError(t, err)
	}
	require.NoError(t, s.Close())
	require.Equal(t, payload, <-got)

	log.mu.Lock()
	defer log.mu.Unlock()
	frames := 0
	for _, w := range log.writes {
		if len(w) >= yamuxHeaderLen && w[1] == yamuxTypeData && binary.BigEndian.Uint32(w[8:12]) > 0 {
			frames++
			require.Equal(t, yamuxHeaderLen+int(binary.BigEndian.Uint32(w[8:12])), len(w),
				"a data frame must reach the conn whole: header and body in one write")
		}
	}
	require.Greater(t, frames, 1)
}

// serverOverPipe runs a server yamux session over muxConn with the given idle
// timeout, and a client yamux session on the far end of the pipe.
func serverOverPipe(t *testing.T, idle time.Duration, client *yamux.Config) (server, cli *yamux.Session) {
	t.Helper()
	a, b := net.Pipe()
	server, err := yamux.Server(newServerMuxConn(&writeLog{Conn: a}, idle, nil), serverMuxConfig())
	require.NoError(t, err)
	t.Cleanup(func() { server.Close() })
	cli, err = yamux.Client(b, client)
	require.NoError(t, err)
	t.Cleanup(func() { cli.Close() })
	return server, cli
}

// TestServerDropsASilentClient: with no keepalive of its own, the egress
// still drops a client that has stopped sending anything.
func TestServerDropsASilentClient(t *testing.T) {
	cfg := muxConfig()
	cfg.EnableKeepAlive = false // a client that vanished sends nothing
	server, _ := serverOverPipe(t, 200*time.Millisecond, cfg)
	select {
	case <-server.CloseChan():
	case <-time.After(5 * time.Second):
		t.Fatal("the server kept a silent client's session open past its idle timeout")
	}
}

// TestServerKeepsAPingingClient: a client whose keepalive pings arrive within
// the idle timeout is never dropped, however long it is otherwise idle.
func TestServerKeepsAPingingClient(t *testing.T) {
	cfg := muxConfig()
	cfg.KeepAliveInterval = 40 * time.Millisecond
	server, _ := serverOverPipe(t, 200*time.Millisecond, cfg)
	select {
	case <-server.CloseChan():
		t.Fatal("the server dropped a client that was pinging within its idle timeout")
	case <-time.After(time.Second):
	}
}

// TestServerSendsNoKeepalive: the egress leaves pinging to the client. Its own
// pings would add a goroutine and timer per session, and periodic traffic of
// its own to an idle connection.
func TestServerSendsNoKeepalive(t *testing.T) {
	require.False(t, serverMuxConfig().EnableKeepAlive)
	require.True(t, muxConfig().EnableKeepAlive, "clients must keep pinging: the egress's idle timeout relies on it")
	require.Less(t, 2*muxConfig().KeepAliveInterval, serverIdleTimeout*(idleSlack-1)/idleSlack,
		"the idle timeout must outlast two missed client pings")
}

// TestServerReleasesAVanishedClientWithDataQueued: a client that vanishes
// while the egress still has data for it leaves yamux's send loop blocked in
// a socket write. The idle timeout must still release the session: close
// must not wait behind that write. net.Pipe blocks writes until the far end
// reads, which here it never does.
func TestServerReleasesAVanishedClientWithDataQueued(t *testing.T) {
	defer func(g time.Duration) { closeGrace = g }(closeGrace)
	closeGrace = 100 * time.Millisecond

	a, b := net.Pipe()
	defer b.Close()
	sess, err := tw.DeriveSession(make([]byte, 32), make([]byte, 32), tw.TLS_AES_128_GCM_SHA256, []byte("transcript"))
	require.NoError(t, err)
	conn, err := tw.NewConn(a, sess, false, tw.BrowsingShaper(true))
	require.NoError(t, err)
	server, err := yamux.Server(newServerMuxConn(conn, 200*time.Millisecond, nil), serverMuxConfig())
	require.NoError(t, err)

	// Opening a stream writes to the pipe, which nobody reads: the send loop
	// is now stuck holding the twiddle conn's write lock.
	go server.Open()
	<-server.CloseChan() // the idle timeout fired

	closed := make(chan struct{})
	go func() { server.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("closing the session waited behind a socket write that would never finish")
	}
}

// noDeadlineConn rejects read deadlines, as some wrapped conns do, and
// records whether a write deadline was set.
type noDeadlineConn struct {
	*writeLog
	writeDeadline atomic.Bool
}

func (*noDeadlineConn) SetReadDeadline(time.Time) error { return os.ErrInvalid }

func (c *noDeadlineConn) SetWriteDeadline(t time.Time) error {
	c.writeDeadline.Store(true)
	return c.writeLog.SetWriteDeadline(t)
}

// TestServerMuxConnWorksWithoutReadDeadlines: a conn that cannot take a read
// deadline loses the idle bound, not the session, and its close is still
// bounded. Read falls back while Close runs on another goroutine, as yamux
// does, so the race detector checks they share nothing unsynchronized.
func TestServerMuxConnWorksWithoutReadDeadlines(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	conn := &noDeadlineConn{writeLog: &writeLog{Conn: a}}
	c := newServerMuxConn(conn, time.Second, nil)
	go b.Write([]byte("hello"))
	buf := make([]byte, 5)
	n, err := c.Read(buf)
	require.NoError(t, err)
	require.Equal(t, "hello", string(buf[:n]))

	read := make(chan error, 1)
	go func() { _, err := c.Read(buf); read <- err }()
	require.NoError(t, c.Close())
	require.Error(t, <-read)
	require.True(t, conn.writeDeadline.Load(), "close must still bound its writes on a conn without read deadlines")
}

// closeHeldConn's Close waits until its socket is closed, as twiddle2's does
// behind what a start schedule left queued for a peer that stopped reading.
type closeHeldConn struct {
	*writeLog
	socketClosed chan struct{}
}

func (c *closeHeldConn) Close() error {
	<-c.socketClosed
	return c.writeLog.Close()
}

// socketConn is the socket under closeHeldConn.
type socketConn struct {
	net.Conn
	once   sync.Once
	closed chan struct{}
}

func (s *socketConn) Close() error {
	s.once.Do(func() { close(s.closed) })
	return s.Conn.Close()
}

// TestCloseClosesTheSocketAfterTheGrace: a twiddle conn whose Close waits
// longer than socketCloseGrace, which no deadline reaches, still releases the
// session by then, because the socket under it is closed, and not before: the
// grace is twiddle's own to use. Both ends' mux conns do it, and tmux's client
// closer.
func TestCloseClosesTheSocketAfterTheGrace(t *testing.T) {
	defer func(g time.Duration) { socketCloseGrace = g }(socketCloseGrace)
	socketCloseGrace = 200 * time.Millisecond
	for _, side := range []string{"client", "server", "tmux client"} {
		t.Run(side, func(t *testing.T) {
			a, b := net.Pipe()
			defer b.Close()
			socket := &socketConn{Conn: a, closed: make(chan struct{})}
			conn := &closeHeldConn{writeLog: &writeLog{Conn: a}, socketClosed: socket.closed}
			var c io.Closer = newMuxConn(conn, socket)
			switch side {
			case "server":
				c = newServerMuxConn(conn, time.Second, socket)
			case "tmux client":
				c = graceCloser{Conn: conn, raw: socket}
			}
			start := time.Now()
			closed := make(chan struct{})
			go func() { c.Close(); close(closed) }()
			select {
			case <-closed:
			case <-time.After(5 * time.Second):
				t.Fatal("Close waited past socketCloseGrace on a twiddle conn that would not close")
			}
			if waited := time.Since(start); waited < socketCloseGrace {
				t.Fatalf("the socket was closed after %v, inside the grace", waited)
			}
		})
	}
}

// TestPromptCloseLeavesTheSocket: a Close that returns in time leaves the
// socket to twiddle, which closes it after its close_notify.
func TestPromptCloseLeavesTheSocket(t *testing.T) {
	defer func(g time.Duration) { socketCloseGrace = g }(socketCloseGrace)
	socketCloseGrace = 100 * time.Millisecond
	a, b := net.Pipe()
	defer b.Close()
	socket := &socketConn{Conn: a, closed: make(chan struct{})}
	c := newServerMuxConn(&writeLog{Conn: a}, time.Second, socket)
	require.NoError(t, c.Close())
	time.Sleep(3 * socketCloseGrace)
	select {
	case <-socket.closed:
		t.Fatal("the socket was closed after a Close that returned in time")
	default:
	}
}

// TestSlowCloseLeavesTheOutboundFree: closing a session can wait up to
// socketCloseGrace, and neither retiring it nor closing the outbound holds
// the session lock meanwhile, so dials do not wait behind it.
func TestSlowCloseLeavesTheOutboundFree(t *testing.T) {
	for _, how := range []string{"retire", "close"} {
		t.Run(how, func(t *testing.T) {
			a, b := net.Pipe()
			defer b.Close()
			socket := &socketConn{Conn: a, closed: make(chan struct{})}
			defer socket.Close()
			conn := &closeHeldConn{writeLog: &writeLog{Conn: a}, socketClosed: socket.closed}
			sess, err := yamux.Client(newMuxConn(conn, nil), muxConfig())
			require.NoError(t, err)
			o := &Outbound{sess: sess}
			go func() {
				if how == "retire" {
					o.retireSession(sess, true)
				} else {
					o.Close()
				}
			}()
			select {
			case <-sess.CloseChan():
			case <-time.After(5 * time.Second):
				t.Fatal("the session never started closing")
			}
			deadline := time.Now().Add(2 * time.Second)
			for !o.sessMu.TryLock() {
				if time.Now().After(deadline) {
					t.Fatal("the session lock was held while the session closed")
				}
				time.Sleep(10 * time.Millisecond)
			}
			o.sessMu.Unlock()
		})
	}
}
