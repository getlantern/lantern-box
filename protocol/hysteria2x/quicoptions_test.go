//go:build with_quic

package hysteria2x

import (
	"context"
	"net"
	"testing"

	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"

	"github.com/stretchr/testify/require"
)

// The QUIC options leave room for what the spec adds to an Initial, honour
// the spec's own initial packet size, and keep PMTUD off under glamour.
func TestShapingQUICOptions(t *testing.T) {
	s, err := compileShaping(shapingOpts(builtinSpec(t, "pre-initial-junk"), ""))
	require.NoError(t, err)
	q := s.quicOptions()
	require.Equal(t, 1232, q.InitialPacketSize)
	require.True(t, q.DisablePathMTUDiscovery)

	s, err = compileShaping(shapingOpts(builtinSpec(t, "initial-split"), ""))
	require.NoError(t, err)
	require.Equal(t, int(s.prog.QUICHints(false).InitialPacketSize), s.quicOptions().InitialPacketSize)
	require.Less(t, s.quicOptions().InitialPacketSize, 1232, "an Initial rewrite reserves room to grow")

	s, err = compileShaping(shapingOpts(`{"shaping":1,"transport":{"quic":{"initial_packet_size":1210}}}`, ""))
	require.NoError(t, err)
	require.Equal(t, 1210, s.quicOptions().InitialPacketSize)
}

// pre_initial_junk keeps its own path: the junk goes out as the socket is
// dialed, before QUIC writes anything, and QUIC gets the dialed socket
// itself, so it keeps its own Initial size and path MTU discovery.
func TestJunkDialerWritesAtDial(t *testing.T) {
	rc := &recordConn{}
	d := &junkDialer{Dialer: fixedDialer{rc}}
	conn, err := d.DialContext(context.Background(), N.NetworkUDP, M.ParseSocksaddrHostPort("127.0.0.1", 443))
	require.NoError(t, err)
	require.Same(t, rc, conn)
	require.Len(t, rc.sent, 1)
	require.GreaterOrEqual(t, len(rc.sent[0]), 8)
	require.LessOrEqual(t, len(rc.sent[0]), 64)
	require.NotZero(t, rc.sent[0][0]&0x80)
}

type fixedDialer struct{ conn net.Conn }

func (d fixedDialer) DialContext(context.Context, string, M.Socksaddr) (net.Conn, error) {
	return d.conn, nil
}

func (d fixedDialer) ListenPacket(context.Context, M.Socksaddr) (net.PacketConn, error) {
	return nil, net.ErrClosed
}
