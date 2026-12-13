package glamour

import (
	"net"
	"testing"

	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common/bufio"
	N "github.com/sagernet/sing/common/network"
	"github.com/stretchr/testify/require"

	lopt "github.com/getlantern/lantern-box/option"
)

type plainConn struct{ net.Conn }

// closesWrite counts its half-closes.
type closesWrite struct {
	net.Conn
	n *int
}

func (c closesWrite) CloseWrite() error { *c.n++; return nil }

// hidesWriter wraps a conn without letting sing replace it as a writer.
type hidesWriter struct {
	net.Conn
	up net.Conn
}

func (h *hidesWriter) Upstream() any { return h.up }

// halfCloseable offers CloseWrite exactly where sing's relay would find
// one: on the conn, or under a write counter; not under a writer sing
// can't replace, nor where there is none.
func TestHalfCloseable(t *testing.T) {
	n := 0
	cw := closesWrite{n: &n}
	for _, c := range []net.Conn{cw, bufio.NewCounterConn(cw, nil, []N.CountFunc{func(int64) {}})} {
		h, ok := halfCloseable(c).(interface{ CloseWrite() error })
		require.True(t, ok, "%T", c)
		require.NoError(t, h.CloseWrite())
	}
	require.Equal(t, 2, n)
	for _, c := range []net.Conn{&plainConn{}, &hidesWriter{up: cw}} {
		_, ok := halfCloseable(c).(interface{ CloseWrite() error })
		require.False(t, ok, "%T", c)
	}
}

// validate refuses tcp_fast_open, which merges the writes a spec cuts, and
// a detour, through which a TCP Fast Open conn could arrive.
func TestValidateRefusesTCPFastOpen(t *testing.T) {
	spec := `{"shaping":1,"rules":[{"on":{"unit":"tls.client_hello","dir":"out"},"do":[{"segment":{"pieces":2}}]}]}`
	_, err := validate(lopt.GlamourOutboundOptions{Spec: spec})
	require.NoError(t, err)
	_, err = validate(lopt.GlamourOutboundOptions{DialerOptions: option.DialerOptions{AbstractDialerOptions: option.AbstractDialerOptions{TCPFastOpen: true}}, Spec: spec})
	require.ErrorContains(t, err, "tcp_fast_open")
	_, err = validate(lopt.GlamourOutboundOptions{DialerOptions: option.DialerOptions{Detour: "other"}, Spec: spec})
	require.ErrorContains(t, err, "detour")
}
