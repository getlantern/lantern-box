package admission

import (
	"net"

	"github.com/sagernet/sing/common/buf"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
)

// flowConn is the connection of an admitted stream flow. Only its Close
// matters: the relay reads and writes the connection beneath directly.
type flowConn struct {
	net.Conn
	release func()
}

func (c *flowConn) Close() error {
	c.release()
	return c.Conn.Close()
}

func (c *flowConn) Upstream() any           { return c.Conn }
func (c *flowConn) ReaderReplaceable() bool { return true }
func (c *flowConn) WriterReplaceable() bool { return true }

// flowPacketConn is flowConn for a packet flow.
type flowPacketConn struct {
	N.PacketConn
	release func()
}

func (c *flowPacketConn) Close() error {
	c.release()
	return c.PacketConn.Close()
}

func (c *flowPacketConn) Upstream() any           { return c.PacketConn }
func (c *flowPacketConn) ReaderReplaceable() bool { return true }
func (c *flowPacketConn) WriterReplaceable() bool { return true }

// Refused reports whether conn, as a tracker added to the router after this
// one gets it, is that of a refused flow.
func Refused(conn any) bool {
	switch conn.(type) {
	case *refusedConn, *refusedPacketConn:
		return true
	}
	return false
}

// refusedConn is the connection of a refused stream flow. The router cannot
// be told of a refusal and still opens the flow's destination; the relay then
// ends on its first read and closes both. The connection beneath is closed
// already: closing it again could hold up the relay.
type refusedConn struct{ net.Conn }

func (*refusedConn) Close() error { return nil }

func (*refusedConn) Read([]byte) (int, error)  { return 0, net.ErrClosed }
func (*refusedConn) Write([]byte) (int, error) { return 0, net.ErrClosed }

// refusedPacketConn is refusedConn for a packet flow.
type refusedPacketConn struct{ N.PacketConn }

func (*refusedPacketConn) Close() error { return nil }

func (*refusedPacketConn) ReadPacket(*buf.Buffer) (M.Socksaddr, error) {
	return M.Socksaddr{}, net.ErrClosed
}

func (*refusedPacketConn) WritePacket(buffer *buf.Buffer, _ M.Socksaddr) error {
	buffer.Release()
	return net.ErrClosed
}
