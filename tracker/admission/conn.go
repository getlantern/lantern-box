package admission

import (
	"net"

	N "github.com/sagernet/sing/common/network"

	"github.com/getlantern/lantern-box/internal/readwait"
)

// flowConn is the connection of a registered stream flow. It records when the
// flow moves data and when its data has nowhere to go, and takes the flow
// out of the registry when it closes.
//
// The router's relay reads and writes through it, as it does through the
// wrappers of the metrics and datacap trackers: only a wrapper that the
// relay calls sees a read deliver the client's data and a write to the
// client begin, which is what tells a stalled flow from a moving one. A sing
// read/write counter, which the relay unwraps, is told of a write when it has
// returned and of nothing before. The connection beneath therefore gives the
// relay no path of its own, splice or a vectorised write, through this
// wrapper; the connections of a proxy's clients have none to give, behind
// the wrappers they already carry.
//
// The registry ends a flow by closing the connection beneath and the
// connection to the flow's destination, which the router reports to this
// wrapper: the relay's pending reads and writes fail, and the relay closes
// both of its sides, this wrapper included.
type flowConn struct {
	net.Conn
	flow
}

// ConnHandshakeSuccess is the router's report that the flow's destination
// is connected. It records the destination's connection and passes the
// report on to the client's connection, where an inbound that answers its
// client only then takes it.
//
// For a flow the registry has ended meanwhile it has the destination's
// connection closed and returns an error, on which the router drops the flow
// and tells the inbound so.
func (c *flowConn) ConnHandshakeSuccess(remote net.Conn) error {
	if !c.setRemote(remote) {
		c.reg.closers.close(orphan{remote})
		return errFlowEnded
	}
	return N.ReportConnHandshakeSuccess(c.Conn, remote)
}

// Read is the relay's read of what the client sends. The relay comes back to
// it once it has written what the last call returned to the destination, so
// the client's data is on its way from the moment a call returns it until
// the next call: longer than a moment only when the destination does not
// take it.
func (c *flowConn) Read(b []byte) (int, error) {
	c.readBegins()
	n, err := c.Conn.Read(b)
	c.readReturned(n > 0)
	return n, err
}

// CreateReadWaiter has sing's relay loop read the connection through a
// readwait.Waiter, so an idle connection holds a small buffer rather than
// one of the loop's. The waiter reads through Read.
func (c *flowConn) CreateReadWaiter() (N.ReadWaiter, bool) {
	return readwait.New(c), true
}

// Write is the relay's write of what the destination sends. It returns when
// the client's connection has taken the data: not before, when the client
// does not read.
func (c *flowConn) Write(b []byte) (int, error) {
	c.writeBegins()
	n, err := c.Conn.Write(b)
	c.writeReturned(n > 0)
	return n, err
}

// Close removes the flow from the registry, once, and forwards the close:
// the router closes a relayed connection more than once. Reads and writes
// made afterwards go to the connection beneath like any before.
func (c *flowConn) Close() error {
	c.release()
	return c.Conn.Close()
}

func (c *flowConn) Upstream() any {
	return c.Conn
}

// duplexFlowConn is a flowConn over a connection that can half-close. The
// router half-closes a destination only if it is itself an N.WriteCloser, so
// the wrapper is one exactly when the connection beneath is.
type duplexFlowConn struct {
	*flowConn
	closeWriter N.WriteCloser
}

func (c *duplexFlowConn) CloseWrite() error {
	return c.closeWriter.CloseWrite()
}

// refusedConn is the connection of a refused stream flow, which the registry
// closes. It fails every read and write itself rather than rely on how the
// connection beneath behaves once closed, and it hides that connection: the
// router's reports stop here.
type refusedConn struct {
	net.Conn
	reg *Registry
}

func (c *refusedConn) Read([]byte) (int, error)  { return 0, net.ErrClosed }
func (c *refusedConn) Write([]byte) (int, error) { return 0, net.ErrClosed }

// ConnHandshakeSuccess has the destination connection the router opened for
// the refused flow closed. It reports no error: the router then starts its
// relay, which ends on the first read without the error-level log line a
// failed report gets.
func (c *refusedConn) ConnHandshakeSuccess(remote net.Conn) error {
	c.reg.closers.close(orphan{remote})
	return nil
}
