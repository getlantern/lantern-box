package meek

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http/httptest"
	"slices"
	"sync"
	"syscall"
	"testing"
	"time"

	M "github.com/sagernet/sing/common/metadata"
	"github.com/sagernet/sing/protocol/socks/socks5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	socksMethodSelect = []byte{socks5.Version, 1, socks5.AuthTypeNotRequired}
	socksMethodReply  = []byte{socks5.Version, socks5.AuthTypeNotRequired}
)

func socksRequest(t *testing.T, command byte, destination string) []byte {
	t.Helper()
	var request writeRecorder
	require.NoError(t, socks5.WriteRequest(&request, socks5.Request{Command: command, Destination: M.ParseSocksaddr(destination)}))
	return request
}

type writeRecorder []byte

func (w *writeRecorder) Write(p []byte) (int, error) {
	*w = append(*w, p...)
	return len(p), nil
}

func socksReply(code byte) []byte {
	return []byte{socks5.Version, code, 0, 0x01, 0, 0, 0, 0, 0, 0}
}

func discardLogger() *slog.Logger { return slog.New(slog.DiscardHandler) }

// readExactly fails the test if want does not arrive from r within five seconds.
func readExactly(t *testing.T, r io.Reader, want []byte) {
	t.Helper()
	if len(want) == 0 {
		return
	}
	got := make([]byte, len(want))
	done := make(chan error, 1)
	go func() {
		_, err := io.ReadFull(r, got)
		done <- err
	}()
	select {
	case err := <-done:
		require.NoError(t, err)
		require.Equal(t, want, got)
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out reading %d bytes", len(want))
	}
}

// dialTunnel returns a meek session to a server built from cfg. The session has
// a five-second deadline.
func dialTunnel(t *testing.T, cfg ServerConfig) *Conn {
	t.Helper()
	cfg.ResponseHoldoff = 10 * time.Millisecond
	if cfg.Logger == nil {
		cfg.Logger = discardLogger()
	}
	srv, err := NewServer(cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Close() })
	hs := httptest.NewServer(srv)
	t.Cleanup(hs.Close)

	conn, err := Dial(context.Background(), Config{
		URL:          hs.URL,
		HTTPClient:   hs.Client(),
		PollInterval: 10 * time.Millisecond,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
	return conn
}

func TestServer_ConnectsToDestination(t *testing.T) {
	destination := newEchoUpstream(t)
	t.Cleanup(destination.Close)
	conn := dialTunnel(t, ServerConfig{DialDestination: (&net.Dialer{}).DialContext})

	require.NoError(t, socks5ConnectSequenced(conn, M.ParseSocksaddr(destination.addr)))
	_, err := conn.Write([]byte("ping"))
	require.NoError(t, err)
	readExactly(t, conn, []byte("ping"))
}

func TestServer_RefusesNonPublicDestinationByDefault(t *testing.T) {
	target := newConnectionCounter(t)
	conn := dialTunnel(t, ServerConfig{})

	err := socks5ConnectSequenced(conn, M.ParseSocksaddr(target.listener.Addr().String()))
	require.ErrorContains(t, err, "reply code 0x2", "want the SOCKS5 \"not allowed\" reply")
	assert.Zero(t, target.accepted.Load(), "the refused destination must not be connected to")
}

func TestConnectConn_ParsesHandshakeSplitAcrossWrites(t *testing.T) {
	for _, destination := range []string{"example.com:443", "93.184.216.34:80", "[2606:2800:220:1::7]:8443"} {
		t.Run(destination, func(t *testing.T) {
			near, far := net.Pipe()
			t.Cleanup(func() { _ = far.Close() })
			dialed := make(chan string, 1)
			conn := newConnectConn(func(_ context.Context, _, address string) (net.Conn, error) {
				dialed <- address
				return near, nil
			}, discardLogger(), "sid")
			t.Cleanup(func() { _ = conn.Close() })

			handshake := append(append([]byte(nil), socksMethodSelect...), socksRequest(t, socks5.CommandConnect, destination)...)
			for _, b := range handshake {
				_, err := conn.Write([]byte{b})
				require.NoError(t, err)
			}
			readExactly(t, conn, socksMethodReply)
			readExactly(t, conn, socksReply(socks5.ReplyCodeSuccess))
			assert.Equal(t, destination, <-dialed)

			go func() { _, _ = conn.Write([]byte("to destination")) }()
			readExactly(t, far, []byte("to destination"))
			go func() { _, _ = far.Write([]byte("from destination")) }()
			readExactly(t, conn, []byte("from destination"))
		})
	}
}

func TestConnectConn_DialsIPv4MappedDomainAsIPv4(t *testing.T) {
	dialed := make(chan string, 1)
	conn := newConnectConn(func(_ context.Context, _, address string) (net.Conn, error) {
		dialed <- address
		return nil, io.ErrClosedPipe
	}, discardLogger(), "sid")
	t.Cleanup(func() { _ = conn.Close() })

	const name = "::ffff:10.0.0.1"
	request := append([]byte{socks5.Version, socks5.CommandConnect, 0, 0x03, byte(len(name))}, name...)
	_, err := conn.Write(append(append([]byte(nil), socksMethodSelect...), append(request, 0, 80)...))
	require.NoError(t, err)
	select {
	case address := <-dialed:
		assert.Equal(t, "10.0.0.1:80", address)
	case <-time.After(5 * time.Second):
		t.Fatal("the destination was never dialed")
	}
}

func TestConnectConn_RejectsBytesBeforeConnected(t *testing.T) {
	request := socksRequest(t, socks5.CommandConnect, "example.com:443")

	t.Run("with the request", func(t *testing.T) {
		conn := newConnectConn(func(context.Context, string, string) (net.Conn, error) {
			t.Error("dialed a destination for a pipelined request")
			return nil, io.ErrClosedPipe
		}, discardLogger(), "sid")
		t.Cleanup(func() { _ = conn.Close() })

		_, err := conn.Write(socksMethodSelect)
		require.NoError(t, err)
		_, err = conn.Write(append(append([]byte(nil), request...), "early"...))
		assert.ErrorIs(t, err, errEarlyData)
		readExactly(t, conn, socksMethodReply)
		_, err = conn.Read(make([]byte, 1))
		assert.ErrorIs(t, err, io.EOF)
	})

	t.Run("during the dial", func(t *testing.T) {
		dialing := make(chan struct{})
		cancelled := make(chan struct{})
		conn := newConnectConn(func(ctx context.Context, _, _ string) (net.Conn, error) {
			close(dialing)
			<-ctx.Done()
			close(cancelled)
			return nil, ctx.Err()
		}, discardLogger(), "sid")
		t.Cleanup(func() { _ = conn.Close() })

		_, err := conn.Write(append(append([]byte(nil), socksMethodSelect...), request...))
		require.NoError(t, err)
		<-dialing
		_, err = conn.Write([]byte("early"))
		assert.ErrorIs(t, err, errEarlyData)
		select {
		case <-cancelled:
		case <-time.After(5 * time.Second):
			t.Fatal("the dial was not cancelled")
		}
		readExactly(t, conn, socksMethodReply)
		_, err = conn.Read(make([]byte, 1))
		assert.ErrorIs(t, err, io.EOF)
	})
}

func TestConnectConn_RefusesHandshakeWithoutDialing(t *testing.T) {
	udpAssociate := socksRequest(t, socks5.CommandUDPAssociate, "8.8.8.8:53")
	// Only the header: the refusal must not wait for an address.
	unknownAddressType := []byte{socks5.Version, socks5.CommandConnect, 0, 0x05}
	nonZeroReserved := socksRequest(t, socks5.CommandConnect, "8.8.8.8:53")
	nonZeroReserved[2] = 1
	for name, tc := range map[string]struct {
		handshake []byte
		replies   []byte
	}{
		"no acceptable method": {
			handshake: []byte{socks5.Version, 1, socks5.AuthTypeUsernamePassword},
			replies:   []byte{socks5.Version, socks5.AuthTypeNoAcceptedMethods},
		},
		"wrong version": {
			handshake: []byte{4, 1, 0},
		},
		"command other than CONNECT": {
			handshake: append(append([]byte(nil), socksMethodSelect...), udpAssociate...),
			replies:   append(append([]byte(nil), socksMethodReply...), socksReply(socks5.ReplyCodeUnsupported)...),
		},
		"unknown address type": {
			handshake: append(append([]byte(nil), socksMethodSelect...), unknownAddressType...),
			replies:   append(append([]byte(nil), socksMethodReply...), socksReply(socks5.ReplyCodeAddressTypeUnsupported)...),
		},
		"non-zero reserved byte": {
			handshake: append(append([]byte(nil), socksMethodSelect...), nonZeroReserved...),
			replies:   append(append([]byte(nil), socksMethodReply...), socksReply(socks5.ReplyCodeFailure)...),
		},
	} {
		t.Run(name, func(t *testing.T) {
			conn := newConnectConn(func(context.Context, string, string) (net.Conn, error) {
				t.Error("dialed a destination for a refused handshake")
				return nil, io.ErrClosedPipe
			}, discardLogger(), "sid")
			t.Cleanup(func() { _ = conn.Close() })

			_, err := conn.Write(tc.handshake)
			require.NoError(t, err)
			readExactly(t, conn, tc.replies)
			_, err = conn.Read(make([]byte, 1))
			assert.ErrorIs(t, err, io.EOF)
			_, err = conn.Write([]byte("more"))
			assert.Error(t, err)
		})
	}
}

func TestConnectConn_ReportsFailedDial(t *testing.T) {
	for name, tc := range map[string]struct {
		dialErr        error
		reply          byte
		refusalsLogged int
	}{
		"refused destination": {errDestinationNotPublic, socks5.ReplyCodeNotAllowed, 1},
		"connection refused":  {syscall.ECONNREFUSED, socks5.ReplyCodeConnectionRefused, 0},
		"host unreachable":    {syscall.EHOSTUNREACH, socks5.ReplyCodeHostUnreachable, 0},
		"other failure":       {context.DeadlineExceeded, socks5.ReplyCodeFailure, 0},
	} {
		t.Run(name, func(t *testing.T) {
			logs := &logRecorder{}
			conn := newConnectConn(func(context.Context, string, string) (net.Conn, error) {
				return nil, &net.OpError{Op: "dial", Err: tc.dialErr}
			}, slog.New(logs), "sid")
			t.Cleanup(func() { _ = conn.Close() })

			_, err := conn.Write(append(append([]byte(nil), socksMethodSelect...), socksRequest(t, socks5.CommandConnect, "10.0.0.1:80")...))
			require.NoError(t, err)
			readExactly(t, conn, socksMethodReply)
			readExactly(t, conn, socksReply(tc.reply))
			_, err = conn.Read(make([]byte, 1))
			assert.ErrorIs(t, err, io.EOF)

			refusals := 0
			for _, record := range logs.records() {
				if record.Level == slog.LevelWarn && record.Message == "meek server: destination refused" {
					refusals++
				}
			}
			assert.Equal(t, tc.refusalsLogged, refusals)
		})
	}
}

type logRecorder struct {
	mu   sync.Mutex
	kept []slog.Record
}

func (r *logRecorder) Enabled(context.Context, slog.Level) bool { return true }
func (r *logRecorder) WithAttrs([]slog.Attr) slog.Handler       { return r }
func (r *logRecorder) WithGroup(string) slog.Handler            { return r }

func (r *logRecorder) Handle(_ context.Context, record slog.Record) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.kept = append(r.kept, record)
	return nil
}

func (r *logRecorder) records() []slog.Record {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.kept)
}

// expectClosed fails the test unless the next Read on conn reports io.EOF
// within five seconds.
func expectClosed(t *testing.T, conn net.Conn, message string) {
	t.Helper()
	read := make(chan error, 1)
	go func() {
		_, err := conn.Read(make([]byte, 1))
		read <- err
	}()
	select {
	case err := <-read:
		assert.ErrorIs(t, err, io.EOF, message)
	case <-time.After(5 * time.Second):
		t.Fatal(message)
	}
}

// writeSignalConn signals the start of its first Write and panics on a second.
type writeSignalConn struct {
	net.Conn
	writing chan struct{}
}

func (c *writeSignalConn) Write(p []byte) (int, error) {
	close(c.writing)
	return c.Conn.Write(p)
}

func TestConnectConn_CloseDuringBlockedWrite(t *testing.T) {
	near, far := net.Pipe()
	t.Cleanup(func() { _ = far.Close() })
	target := &writeSignalConn{Conn: near, writing: make(chan struct{})}
	conn := newConnectConn(func(context.Context, string, string) (net.Conn, error) {
		return target, nil
	}, discardLogger(), "sid")

	_, err := conn.Write(append(append([]byte(nil), socksMethodSelect...), socksRequest(t, socks5.CommandConnect, "example.com:443")...))
	require.NoError(t, err)
	readExactly(t, conn, socksMethodReply)
	readExactly(t, conn, socksReply(socks5.ReplyCodeSuccess))
	// Leaving far unread keeps this Write from succeeding.
	written := make(chan error, 1)
	go func() {
		_, err := conn.Write([]byte("data"))
		written <- err
	}()
	<-target.writing

	require.NoError(t, conn.Close())

	expectClosed(t, far, "Close must close a destination that a Write is blocked on")
	select {
	case err := <-written:
		assert.Error(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("the Write stayed blocked after Close")
	}
}

func TestConnectConn_CloseDuringDial(t *testing.T) {
	near, far := net.Pipe()
	t.Cleanup(func() { _ = far.Close() })
	dialing := make(chan struct{})
	conn := newConnectConn(func(ctx context.Context, _, _ string) (net.Conn, error) {
		close(dialing)
		<-ctx.Done()
		return near, nil
	}, discardLogger(), "sid")

	_, err := conn.Write(append(append([]byte(nil), socksMethodSelect...), socksRequest(t, socks5.CommandConnect, "example.com:443")...))
	require.NoError(t, err)
	readExactly(t, conn, socksMethodReply)
	<-dialing
	read := make(chan error, 1)
	go func() {
		_, err := conn.Read(make([]byte, 1))
		read <- err
	}()
	require.NoError(t, conn.Close())

	select {
	case err := <-read:
		assert.ErrorIs(t, err, io.EOF)
	case <-time.After(5 * time.Second):
		t.Fatal("Read stayed blocked after Close")
	}
	expectClosed(t, far, "the late connection must be closed")
}
