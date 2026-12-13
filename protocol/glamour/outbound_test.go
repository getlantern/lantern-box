package glamour

import (
	"errors"
	"net"
	"testing"

	"github.com/sagernet/sing/common/bufio"
	N "github.com/sagernet/sing/common/network"
	"github.com/stretchr/testify/require"
)

type plainConn struct{ net.Conn }

// closesWrite counts its half-closes.
type closesWrite struct {
	net.Conn
	n *int
}

func (c closesWrite) CloseWrite() error { *c.n++; return nil }

// lateReplaceable is a writer that, like a TCP Fast Open conn, exposes the
// conn beneath it only once it is ready.
type lateReplaceable struct {
	net.Conn
	up    net.Conn
	ready bool
}

func (l *lateReplaceable) Upstream() any           { return l.up }
func (l *lateReplaceable) WriterReplaceable() bool { return l.ready }

// halfCloseable's CloseWrite finds the write side when it is called, as
// sing's relay does: directly, under a write counter, or once a late writer
// is ready; and reports ErrUnsupported where there is none.
func TestHalfCloseable(t *testing.T) {
	n := 0
	cw := closesWrite{n: &n}
	half := func(c net.Conn) error { return halfCloseable(c).(interface{ CloseWrite() error }).CloseWrite() }

	require.NoError(t, half(cw))
	require.NoError(t, half(bufio.NewCounterConn(cw, nil, []N.CountFunc{func(int64) {}})))
	late := &lateReplaceable{up: cw}
	require.ErrorIs(t, half(late), errors.ErrUnsupported, "not ready yet")
	late.ready = true
	require.NoError(t, half(late))
	require.Equal(t, 3, n)

	require.ErrorIs(t, half(&plainConn{}), errors.ErrUnsupported)
}
