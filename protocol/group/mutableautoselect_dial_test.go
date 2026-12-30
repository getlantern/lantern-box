package group

import (
	"context"
	"net"
	"testing"

	"github.com/sagernet/sing/common/metadata"
	"github.com/stretchr/testify/require"

	"github.com/getlantern/lantern-box/adapter"
)

func TestBackgroundProbe_SucceedingAfterCloseReturnsNoConn(t *testing.T) {
	t.Run("stream", func(t *testing.T) {
		s, obs := newTestMUR(t, "a")
		late := &closeCountConn{}
		obs["a"].dial = func(context.Context) (net.Conn, error) {
			s.Close()
			return late, nil
		}

		conn, err := s.DialContext(adapter.ContextWithProbe(t.Context()), "tcp", metadata.Socksaddr{})
		require.ErrorIs(t, err, net.ErrClosed)
		require.Nil(t, conn)
		require.EqualValues(t, 1, late.closes.Load())
	})

	t.Run("packet", func(t *testing.T) {
		s, obs := newTestMUR(t, "a")
		late := newScriptedPacketConn()
		obs["a"].listen = func(context.Context) (net.PacketConn, error) {
			s.Close()
			return late, nil
		}

		conn, err := s.ListenPacket(adapter.ContextWithProbe(t.Context()), metadata.Socksaddr{})
		require.ErrorIs(t, err, net.ErrClosed)
		require.Nil(t, conn)
		select {
		case <-late.closed:
		default:
			t.Fatal("packet connection leaked after group close")
		}
	})
}
