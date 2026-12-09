package twiddle

import (
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"sync"
	"testing"
	"time"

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
	c := newMuxConn(log)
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
	client, err := yamux.Client(newMuxConn(log), muxConfig())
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
	server, err := yamux.Server(newServerMuxConn(&writeLog{Conn: a}, idle), serverMuxConfig())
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
