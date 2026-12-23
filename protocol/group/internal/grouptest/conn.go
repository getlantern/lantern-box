package grouptest

import (
	"net"
	"sync/atomic"
	"syscall"
	"time"
)

// CloseCountConn counts every Close without closing the embedded connection.
type CloseCountConn struct {
	net.Conn
	Closes atomic.Int32
}

func (c *CloseCountConn) Close() error { c.Closes.Add(1); return nil }

// FailingConn returns up to FirstN bytes once before failing reads with Err. FailWrite also fails writes.
type FailingConn struct {
	net.Conn
	Err       error
	FirstN    int
	FailWrite bool
	firstDone atomic.Bool
}

func (c *FailingConn) Read(p []byte) (int, error) {
	if c.FirstN > 0 && c.firstDone.CompareAndSwap(false, true) {
		n := min(c.FirstN, len(p))
		return n, nil
	}
	return 0, c.Err
}

func (c *FailingConn) Write(p []byte) (int, error) {
	if c.FailWrite {
		return 0, c.Err
	}
	return len(p), nil
}

func (c *FailingConn) Close() error { return nil }

// ConnResetErr returns a TCP read error wrapping a connection reset.
func ConnResetErr() error {
	return &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}
}

// TimeoutErr is a temporary network error that reports a timeout.
type TimeoutErr struct{}

func (TimeoutErr) Error() string { return "i/o timeout" }

func (TimeoutErr) Timeout() bool { return true }

func (TimeoutErr) Temporary() bool { return false }

// EchoConn accepts reads and writes at their requested length without blocking.
type EchoConn struct{ net.Conn }

func (EchoConn) Read(p []byte) (int, error) { return len(p), nil }

func (EchoConn) Write(p []byte) (int, error) { return len(p), nil }

func (EchoConn) Close() error { return nil }

func (EchoConn) LocalAddr() net.Addr { return nil }

func (EchoConn) RemoteAddr() net.Addr { return nil }

func (EchoConn) SetDeadline(time.Time) error { return nil }

func (EchoConn) SetReadDeadline(time.Time) error { return nil }

func (EchoConn) SetWriteDeadline(time.Time) error { return nil }
