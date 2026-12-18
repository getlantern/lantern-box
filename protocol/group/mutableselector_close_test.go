package group

import (
	"context"
	"net"
	"sync/atomic"
	"testing"

	A "github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/log"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/getlantern/lantern-box/option"
)

type closeCountConn struct {
	net.Conn
	closes atomic.Int32
}

func (c *closeCountConn) Close() error { c.closes.Add(1); return nil }

type closeCountPacketConn struct {
	N.PacketConn
	closes atomic.Int32
}

func (c *closeCountPacketConn) Close() error { c.closes.Add(1); return nil }

// With no outbound selected, a routed connection is closed, not only
// reported closed: the trackers wrapping it release what they hold on its
// close.
func TestMutableSelectorNoOutboundClosesConn(t *testing.T) {
	ob, err := NewMutableSelector(context.Background(), nil, log.NewNOPFactory().Logger(), "sel", option.MutableSelectorOutboundOptions{})
	require.NoError(t, err)
	s := ob.(*MutableSelector)

	var reported atomic.Int32
	onClose := func(error) { reported.Add(1) }

	conn := &closeCountConn{}
	s.NewConnection(context.Background(), conn, A.InboundContext{Destination: M.ParseSocksaddr("1.2.3.4:443")}, onClose)
	assert.Equal(t, int32(1), conn.closes.Load(), "the conn wasn't closed")

	pc := &closeCountPacketConn{}
	s.NewPacketConnection(context.Background(), pc, A.InboundContext{Destination: M.ParseSocksaddr("1.2.3.4:443")}, onClose)
	assert.Equal(t, int32(1), pc.closes.Load(), "the packet conn wasn't closed")
	assert.Equal(t, int32(2), reported.Load(), "the close callback wasn't called once each")
}
