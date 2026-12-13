package glamour

import (
	"net"
	"testing"

	"github.com/stretchr/testify/require"
)

type plainConn struct{ net.Conn }

type wrapsWriteCloser struct {
	net.Conn
	up net.Conn
}

func (w *wrapsWriteCloser) Upstream() any           { return w.up }
func (w *wrapsWriteCloser) WriterReplaceable() bool { return true }

type closesWrite struct{ net.Conn }

func (closesWrite) CloseWrite() error { return nil }

// halfCloseable offers CloseWrite exactly where sing would find one: on the
// conn, through a replaceable writer, or nowhere.
func TestHalfCloseable(t *testing.T) {
	cw := closesWrite{}
	require.Equal(t, net.Conn(cw), halfCloseable(cw), "a conn that half-closes passes as is")

	_, ok := halfCloseable(&wrapsWriteCloser{up: cw}).(interface{ CloseWrite() error })
	require.True(t, ok, "a replaceable writer over one that half-closes")

	for _, c := range []net.Conn{&plainConn{}, &struct {
		net.Conn
		up net.Conn
	}{up: cw}} {
		_, ok := halfCloseable(c).(interface{ CloseWrite() error })
		require.False(t, ok, "%T: nothing sing would half-close", c)
	}
}
