package meek

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"sync"

	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/protocol/socks/socks5"
)

// These values are the ATYP field of RFC 1928.
const (
	socksAddrIPv4   = 0x01
	socksAddrDomain = 0x03
	socksAddrIPv6   = 0x04
)

// errEarlyData reports bytes sent after a CONNECT request before the
// destination was connected.
var errEarlyData = errors.New("meek: data before the SOCKS5 CONNECT completed")

type connectState int

const (
	connectAwaitMethods connectState = iota
	connectAwaitRequest
	connectDialing
	connectEstablished
	// connectEnded is terminal: Read drains queued replies, then reports io.EOF.
	connectEnded
)

// connectConn is a session upstream that answers the SOCKS5 no-auth CONNECT
// opening the session, then carries the stream to the destination it dialed.
type connectConn struct {
	dial   func(ctx context.Context, network, address string) (net.Conn, error)
	logger *slog.Logger
	sid    string
	ctx    context.Context
	cancel context.CancelFunc

	mu        sync.Mutex
	cond      *sync.Cond
	state     connectState
	handshake []byte
	replies   []byte
	target    net.Conn
}

func newConnectConn(dial func(ctx context.Context, network, address string) (net.Conn, error), logger *slog.Logger, sid string) *connectConn {
	c := &connectConn{dial: dial, logger: logger, sid: sid}
	c.ctx, c.cancel = context.WithCancel(context.Background())
	c.cond = sync.NewCond(&c.mu)
	return c
}

// Read returns handshake replies, then the destination's bytes. It reports
// io.EOF once a handshake that did not reach the destination has been answered.
func (c *connectConn) Read(p []byte) (int, error) {
	c.mu.Lock()
	for {
		if len(c.replies) > 0 {
			n := copy(p, c.replies)
			c.replies = c.replies[n:]
			c.mu.Unlock()
			return n, nil
		}
		switch c.state {
		case connectEstablished:
			target := c.target
			c.mu.Unlock()
			return target.Read(p)
		case connectEnded:
			c.mu.Unlock()
			return 0, io.EOF
		}
		c.cond.Wait()
	}
}

// Write consumes handshake bytes, then writes to the destination. Data that
// follows the CONNECT request before the dial completes ends the connection
// with errEarlyData.
func (c *connectConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	switch c.state {
	case connectAwaitMethods, connectAwaitRequest:
		c.handshake = append(c.handshake, p...)
		err := c.advance()
		c.mu.Unlock()
		if err != nil {
			return 0, err
		}
		return len(p), nil
	case connectDialing:
		c.end()
		c.mu.Unlock()
		c.cancel()
		return 0, errEarlyData
	case connectEstablished:
		target := c.target
		c.mu.Unlock()
		return target.Write(p)
	default:
		c.mu.Unlock()
		return 0, io.ErrClosedPipe
	}
}

// Close ends the session's connection, aborting a dial in flight.
func (c *connectConn) Close() error {
	c.mu.Lock()
	c.state = connectEnded
	target := c.target
	c.target = nil
	c.cond.Broadcast()
	c.mu.Unlock()
	c.cancel()
	if target != nil {
		return target.Close()
	}
	return nil
}

// advance requires c.mu.
func (c *connectConn) advance() error {
	if c.state == connectAwaitMethods {
		// Method selection: VER, NMETHODS, then NMETHODS method bytes.
		if len(c.handshake) < 2 {
			return nil
		}
		n := 2 + int(c.handshake[1])
		if len(c.handshake) < n {
			return nil
		}
		if c.handshake[0] != socks5.Version {
			c.end()
			return nil
		}
		if !bytes.Contains(c.handshake[2:n], []byte{socks5.AuthTypeNotRequired}) {
			c.replies = append(c.replies, socks5.Version, socks5.AuthTypeNoAcceptedMethods)
			c.end()
			return nil
		}
		c.replies = append(c.replies, socks5.Version, socks5.AuthTypeNotRequired)
		c.handshake = c.handshake[n:]
		c.state = connectAwaitRequest
		c.cond.Broadcast()
	}
	// Request: VER, CMD, RSV, ATYP, address, 2-byte port. A domain address
	// starts with its length byte.
	if len(c.handshake) < 4 {
		return nil
	}
	var n int
	switch c.handshake[3] {
	case socksAddrIPv4:
		n = 4 + 4 + 2
	case socksAddrIPv6:
		n = 4 + 16 + 2
	case socksAddrDomain:
		if len(c.handshake) < 5 {
			return nil
		}
		n = 4 + 1 + int(c.handshake[4]) + 2
	default:
		c.refuse(socks5.ReplyCodeAddressTypeUnsupported)
		return nil
	}
	if len(c.handshake) < n {
		return nil
	}
	if len(c.handshake) > n {
		c.end()
		return errEarlyData
	}
	request, err := socks5.ReadRequest(bytes.NewReader(c.handshake))
	// RSV must be zero (RFC 1928).
	if err != nil || c.handshake[2] != 0 {
		c.refuse(socks5.ReplyCodeFailure)
		return nil
	}
	if request.Command != socks5.CommandConnect {
		c.refuse(socks5.ReplyCodeUnsupported)
		return nil
	}
	c.handshake = nil
	c.state = connectDialing
	// Socksaddr.String panics on an IPv4-mapped address in sing's debug builds.
	go c.connect(request.Destination.Unwrap())
	return nil
}

func (c *connectConn) connect(destination M.Socksaddr) {
	target, err := c.dial(c.ctx, N.NetworkTCP, destination.String())

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.state == connectEnded {
		if err == nil {
			_ = target.Close()
		}
		return
	}
	if err != nil {
		if errors.Is(err, errDestinationNotPublic) {
			c.logger.Warn("meek server: destination refused",
				slog.String("sid", c.sid), slog.String("destination", destination.String()), slog.Any("error", err))
			c.refuse(socks5.ReplyCodeNotAllowed)
		} else {
			c.logger.Debug("meek server: destination dial failed", slog.String("sid", c.sid), slog.Any("error", err))
			c.refuse(socks5.ReplyCodeForError(err))
		}
		return
	}
	c.target = target
	c.reply(socks5.ReplyCodeSuccess)
	c.state = connectEstablished
	c.cond.Broadcast()
}

// reply queues a CONNECT reply with an unspecified bound address. It requires
// c.mu.
func (c *connectConn) reply(code byte) {
	c.replies = append(c.replies, socks5.Version, code, 0, socksAddrIPv4, 0, 0, 0, 0, 0, 0)
}

// refuse requires c.mu.
func (c *connectConn) refuse(code byte) {
	c.reply(code)
	c.end()
}

// end requires c.mu.
func (c *connectConn) end() {
	c.handshake = nil
	c.state = connectEnded
	c.cond.Broadcast()
}
