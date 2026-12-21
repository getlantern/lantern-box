//go:build with_quic && unix

package hysteria2x

import (
	"context"
	"net"
	"syscall"
	"testing"

	qtls "github.com/sagernet/sing-quic"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/stretchr/testify/require"
)

func socketBuffers(t *testing.T, c *net.UDPConn) (rcv, snd int) {
	t.Helper()
	raw, err := c.SyscallConn()
	require.NoError(t, err)
	var gerr error
	require.NoError(t, raw.Control(func(fd uintptr) {
		rcv, gerr = syscall.GetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF)
		if gerr == nil {
			snd, gerr = syscall.GetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_SNDBUF)
		}
	}))
	if gerr != nil {
		t.Skipf("getsockopt: %v", gerr)
	}
	return rcv, snd
}

func dialUDP(t *testing.T) *net.UDPConn {
	t.Helper()
	c, err := net.DialUDP("udp", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 9})
	require.NoError(t, err)
	t.Cleanup(func() { c.Close() })
	return c
}

// A glamour.Conn hides the socket from quic-go, which would size its
// buffers, so the shaping dialer sizes them as quic-go and sing-quic do.
func TestShapingDialerSizesBuffers(t *testing.T) {
	defaultRcv, defaultSnd := socketBuffers(t, dialUDP(t))
	want := dialUDP(t)
	qtls.SetDesiredBufferSizes(want)
	wantRcv, wantSnd := socketBuffers(t, want)
	if wantRcv == defaultRcv && wantSnd == defaultSnd {
		t.Skip("the OS doesn't let UDP buffers grow past their defaults")
	}

	s, err := compileShaping(shapingOpts(builtinSpec(t, "pre-initial-junk"), ""))
	require.NoError(t, err)
	raw := dialUDP(t)
	d := &shapingDialer{Dialer: fixedDialer{raw}, shaping: s}
	conn, err := d.DialContext(context.Background(), N.NetworkUDP, M.ParseSocksaddrHostPort("127.0.0.1", 9))
	require.NoError(t, err)
	// sing-quic sizes the conn it gets again under obfs; on a glamour.Conn
	// that finds no setters and does nothing.
	qtls.SetDesiredBufferSizes(conn)
	rcv, snd := socketBuffers(t, raw)
	require.Equal(t, wantRcv, rcv, "SO_RCVBUF")
	require.Equal(t, wantSnd, snd, "SO_SNDBUF")
}
