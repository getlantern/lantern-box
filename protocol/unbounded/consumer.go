package unbounded

import (
	"context"
	"errors"
	"net"
	"sync"
	"time"

	UBClientcore "github.com/getlantern/broflake/clientcore"
	"github.com/sagernet/sing/common/bufio"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"

	lbAdapter "github.com/getlantern/lantern-box/adapter"
)

// A consumer owns its exit callbacks so a retired worker can't add paths to its successor.
type consumer struct {
	rtc    UBClientcore.WebRTCOptions
	ctx    context.Context
	cancel context.CancelFunc
	dial   UBClientcore.SOCKS5Dialer
	ui     UBClientcore.UI
	ql     *UBClientcore.QUICLayer
	exits  *exitPaths
}

func (o *Outbound) newConsumer() *consumer {
	ctx, cancel := context.WithCancel(context.Background())
	c := &consumer{ctx: ctx, cancel: cancel, rtc: *o.rtcOpt}
	if o.newExits != nil {
		c.exits = o.newExits()
	}
	if c.exits != nil {
		c.rtc.OnExitPath = c.exits.onExitPath
		c.rtc.TakeExit = c.exits.takeExit
	}
	return c
}

func (c *consumer) close() {
	if c == nil {
		return
	}
	c.cancel()
	// Workers can block sending into QUIC, so keep the drain alive until they stop.
	if c.ui != nil {
		c.ui.Stop()
	}
	if c.exits != nil {
		c.exits.close()
	}
	if c.ql != nil {
		c.ql.Close()
	}
}

// Close cancels pending dials, including ones still waiting for their first peer.
func (o *Outbound) Close() error {
	o.mu.Lock()
	o.closed = true
	if o.idle != nil {
		o.idle.Stop()
		o.idle = nil
	}
	c := o.current
	o.current = nil
	o.mu.Unlock()
	c.close()
	return nil
}

// WarmUp starts discovery for a manual selection without waiting for a peer.
func (o *Outbound) WarmUp() {
	_, release, err := o.acquire(context.Background())
	if err != nil {
		if !errors.Is(err, net.ErrClosed) {
			o.logger.Warn("unbounded: cannot warm selected consumer: ", err)
		}
		return
	}
	if release != nil {
		release()
	}
}

// acquire returns a nil release for background probes and always-on helpers.
func (o *Outbound) acquire(ctx context.Context) (*consumer, func(), error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		return nil, nil, net.ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if lbAdapter.IsBackgroundProbe(ctx) {
		if o.current == nil {
			return nil, nil, lbAdapter.ErrProbeSkipped
		}
		return o.current, nil, nil
	}
	if !o.ready {
		return nil, nil, errors.New("unbounded: not started")
	}
	if err := o.startLocked(); err != nil {
		return nil, nil, err
	}
	if o.rtcOpt.ConsumerRoomsOnly {
		return o.current, nil, nil
	}
	if o.idle != nil {
		o.idle.Stop()
		o.idle = nil
	}
	o.users++
	return o.current, sync.OnceFunc(o.release), nil
}

func (o *Outbound) release() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.users--
	if o.users != 0 || o.closed {
		return
	}
	var timer *time.Timer
	timer = time.AfterFunc(o.retention, func() {
		o.mu.Lock()
		// A stopped timer may already be waiting for the lock.
		if o.idle != timer {
			o.mu.Unlock()
			return
		}
		c := o.current
		o.current = nil
		o.idle = nil
		o.mu.Unlock()
		c.close()
	})
	o.idle = timer
}

func (c *consumer) probeError(err error) error {
	if err != nil && c.ctx.Err() != nil {
		return lbAdapter.ErrProbeSkipped
	}
	return err
}

func (c *consumer) withShutdown(ctx context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(c.ctx, cancel)
	return ctx, func() { stop(); cancel() }
}

// DialContext retains the pairing until the connection closes, except for background probes.
func (o *Outbound) DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	c, release, err := o.acquire(ctx)
	if err != nil {
		return nil, err
	}
	ctx, done := c.withShutdown(ctx)
	defer done()
	conn, err := o.dialContext(ctx, c, network, destination)
	if release == nil {
		if !lbAdapter.IsBackgroundProbe(ctx) {
			return conn, err
		}
		// Rooms-only helpers have no idle timer.
		if err != nil || c.rtc.ConsumerRoomsOnly {
			return conn, c.probeError(err)
		}
		return &probeConn{conn, c}, nil
	}
	if err != nil {
		release()
		return nil, err
	}
	return &flowConn{conn, release}, nil
}

// ListenPacket shares the same consumer as TCP and connected UDP dials.
func (o *Outbound) ListenPacket(ctx context.Context, destination M.Socksaddr) (net.PacketConn, error) {
	c, release, err := o.acquire(ctx)
	if err != nil {
		return nil, err
	}
	ctx, done := c.withShutdown(ctx)
	defer done()
	pc, err := o.listenPacket(ctx, c, destination)
	if release == nil {
		if lbAdapter.IsBackgroundProbe(ctx) {
			err = c.probeError(err)
		}
		return pc, err
	}
	if err != nil {
		release()
		return nil, err
	}
	return &flowPacketConn{bufio.NewPacketConn(pc), release}, nil
}

// probeConn reports a skipped probe if the idle timer closes the path mid-request.
type probeConn struct {
	net.Conn
	owner *consumer
}

func (c *probeConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	return n, c.owner.probeError(err)
}

func (c *probeConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	return n, c.owner.probeError(err)
}

type flowConn struct {
	net.Conn
	release func()
}

func (c *flowConn) Close() error {
	defer c.release()
	return c.Conn.Close()
}

func (c *flowConn) Upstream() any { return c.Conn }

type flowPacketConn struct {
	N.NetPacketConn
	release func()
}

func (c *flowPacketConn) Close() error {
	defer c.release()
	return c.NetPacketConn.Close()
}

func (c *flowPacketConn) Upstream() any { return c.NetPacketConn }
