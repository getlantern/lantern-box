//go:build with_quic

package unbounded

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	UBClientcore "github.com/getlantern/broflake/clientcore"
	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/common/tls"
	sblog "github.com/sagernet/sing-box/log"
	sbOption "github.com/sagernet/sing-box/option"
	qtls "github.com/sagernet/sing-quic"
	"github.com/sagernet/sing-quic/hysteria2"
	"github.com/sagernet/sing/common/bufio"
	"github.com/sagernet/sing/common/json/badoption"
	"github.com/sagernet/sing/common/logger"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/getlantern/lantern-box/protocol/internal/quicjunk"
	"github.com/getlantern/lantern-box/protocol/unbounded/exit"
)

const (
	// exitFailureLimit path failures in a row turn direct exits off for exitBackoff.
	exitFailureLimit = 3
	exitBackoff      = 10 * time.Minute
	// exitHandshakeTimeout bounds a path's QUIC handshake, after which a dial tries the next path.
	exitHandshakeTimeout = 5 * time.Second
)

var (
	errPathDead   = errors.New("unbounded: direct exit path is gone")
	errPathClosed = errors.New("unbounded: direct exit path closed")
)

// exitPathAddr is the address a direct exit path's conn writes to. The conn has one peer, the
// volunteer, and ignores it.
var exitPathAddr = &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 1}

// exitPaths holds the direct exit paths broflake hands the outbound, each with its own
// Hysteria2 client to the volunteer's exit, and dials through the newest live one.
//
// A path carries hysteria2x's evasions, always on: one random datagram before the QUIC
// Initial (pathDialer), and Salamander on every packet after it, both ways, under a key both
// ends derive from the session password (exit.SalamanderPassword). So a DPI box sees neither a
// QUIC Initial nor its SNI. A v0.0.239 exit, which speaks stock Hysteria2, can't serve it:
// broflake pairs only peers that both obfuscate.
//
// A path is personal, served under its volunteer's personal policy with no allowlist, or pool,
// served under the residential allowlist. A dial takes the newest personal path, else the
// newest pool path, and only for what that pool path's allowlist admits: anything else takes
// today's relay path rather than a pool exit's refusal.
//
// Nothing about a path is ever logged: its pin, password and conn are the session's
// credentials, and the client's errors can carry the pin.
type exitPaths struct {
	ctx        context.Context
	cancel     context.CancelFunc
	logger     logger.ContextLogger
	serverName string
	// allowlist is what a pool path admits; nil admits nothing.
	allowlist *poolAllowlist
	// idleTimeout is the clients' QUIC idle timeout; zero means sing-quic's default.
	idleTimeout time.Duration
	now         func() time.Time
	metrics     *exitPathMetrics

	*exitPathState
	paths  []*exitPath // oldest first
	closed bool
}

// exitPathState keeps the direct-exit backoff across consumer restarts.
type exitPathState struct {
	// mu also protects each consumer's paths and closed flag.
	mu sync.Mutex
	// failures counts path failures since the last success or back-off.
	failures     int
	backoffUntil time.Time
}

type exitPath struct {
	client *hysteria2.Client
	conn   *packetConnAsConn
	// personal is set for a path served under its volunteer's personal policy.
	personal bool
	// succeeded is set once the path has carried a dial, which proves its QUIC handshake, pin
	// and password. After that, an error is the destination's, not the path's.
	succeeded atomic.Bool
	// failed is set by the first dial to find the path failed: dials racing on it count it once.
	failed    atomic.Bool
	closeOnce sync.Once
}

// dead reports whether the path's conn is closed: its QUIC connection failed or ended, or its
// client tried to dial a second one.
func (p *exitPath) dead() bool { return p.conn.closed.Load() }

func (p *exitPath) close() {
	p.closeOnce.Do(func() {
		if p.client != nil {
			_ = p.client.CloseWithError(errPathClosed)
		}
		_ = p.conn.Close()
	})
}

// newExitPaths shares the backoff across restarts but keeps live paths local to one consumer.
func newExitPaths(ctx context.Context, lg logger.ContextLogger, serverName string, allowlist *poolAllowlist, state *exitPathState) *exitPaths {
	ctx, cancel := context.WithCancel(ctx)
	return &exitPaths{
		exitPathState: state,
		ctx:           ctx,
		cancel:        cancel,
		logger:        lg,
		serverName:    serverName,
		allowlist:     allowlist,
		now:           time.Now,
		metrics:       &exitPathMetrics{},
	}
}

// onExitPath is broflake's WebRTCOptions.OnExitPath. It runs on the consumer worker, so it only
// builds the path's client; nothing connects until a dial.
func (p *exitPaths) onExitPath(ep UBClientcore.ExitPath) {
	conn := &packetConnAsConn{PacketConn: ep.Conn}
	path := &exitPath{conn: conn, personal: ep.Personal}
	pin, err := base64.StdEncoding.DecodeString(ep.CertPin)
	if err != nil || len(pin) != sha256.Size {
		path.close()
		p.fail()
		p.logger.DebugContext(p.ctx, "unbounded direct exit path dropped: bad certificate pin")
		return
	}
	// sing-box's TLS and sing-quic's client get no logger: what they log about a failed
	// handshake can include the pin.
	nop := sblog.NewNOPFactory().Logger()
	tlsConfig, err := tls.NewClient(p.ctx, nop, p.serverName, sbOption.OutboundTLSOptions{
		Enabled:                    true,
		ServerName:                 p.serverName,
		ALPN:                       badoption.Listable[string]{"h3"},
		CertificatePublicKeySHA256: badoption.Listable[[]byte]{pin},
		// sing-quic takes this as the QUIC handshake's idle timeout. sing-box's default, 15s,
		// would stall every dial that long on a newest path whose volunteer has gone quiet.
		HandshakeTimeout: badoption.Duration(exitHandshakeTimeout),
	})
	if err != nil {
		path.close()
		p.logger.DebugContext(p.ctx, "unbounded direct exit path dropped: TLS config")
		return
	}
	client, err := hysteria2.NewClient(hysteria2.ClientOptions{
		Context:       p.ctx,
		Dialer:        &pathDialer{conn: conn},
		Logger:        nop,
		ServerAddress: M.ParseSocksaddrHostPort(p.serverName, 443),
		// BBR: a zero send rate never negotiates Brutal.
		SendBPS:            0,
		ReceiveBPS:         0,
		Password:           ep.Password,
		SalamanderPassword: exit.SalamanderPassword(ep.Password),
		TLSConfig:          tlsConfig,
		QUICOptions:        qtls.QUICOptions{IdleTimeout: p.idleTimeout},
	})
	if err != nil {
		path.close()
		p.logger.DebugContext(p.ctx, "unbounded direct exit path dropped: client")
		return
	}
	path.client = client

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		path.close()
		return
	}
	dead := p.sweepLocked()
	p.paths = append(p.paths, path)
	p.mu.Unlock()
	closePaths(dead)
	p.metrics.path(ep.Relayed)
}

// takeExit is broflake's WebRTCOptions.TakeExit: false while backing off after repeated path
// failures, and once closed.
func (p *exitPaths) takeExit() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return !p.closed && !p.now().Before(p.backoffUntil)
}

// dial dials destination through the newest live path that admits it (see exitPaths), or
// returns errNoExitPath. TCP to an IP names the host sniffed from the connection instead
// (sniffedDestination).
func (p *exitPaths) dial(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	switch N.NetworkName(network) {
	case N.NetworkTCP:
		sent := sniffedDestination(ctx, destination)
		return usePath(p, ctx, N.NetworkTCP, sent, func(c *hysteria2.Client) (net.Conn, error) {
			return c.DialConn(ctx, sent)
		})
	case N.NetworkUDP:
		pc, err := p.listenPacket(ctx, destination)
		if err != nil {
			return nil, err
		}
		return bufio.NewBindPacketConn(pc, destination), nil
	}
	return nil, errors.New("unbounded: unsupported network for a direct exit")
}

// listenPacket opens a UDP session to destination, its first, through the newest live path
// that admits it, or returns errNoExitPath. The exit box checks only a session's first
// destination and connects the session to it, so that is the one checked here.
func (p *exitPaths) listenPacket(ctx context.Context, destination M.Socksaddr) (net.PacketConn, error) {
	return usePath(p, ctx, N.NetworkUDP, destination, func(c *hysteria2.Client) (net.PacketConn, error) {
		return c.ListenPacket(ctx)
	})
}

// sniffedDestination swaps an IP TCP destination for the host sniffed from the connection (TLS
// SNI or HTTP Host), as sing-box's sniff_override_destination does: the volunteer's exit
// rejects IP literals before DNS and admits only allowlisted hostnames. A claimed host never
// unlocks the original IP, since the exit resolves the name itself and dials the address it
// resolved. Copied from protocol/samizdatreverse.
func sniffedDestination(ctx context.Context, destination M.Socksaddr) M.Socksaddr {
	if !destination.IsIP() {
		return destination
	}
	metadata := adapter.ContextFrom(ctx)
	if metadata == nil || !M.IsDomainName(metadata.Domain) {
		return destination
	}
	return M.Socksaddr{Fqdn: metadata.Domain, Port: destination.Port}
}

// usePath runs f on the newest live path's client, the newest personal one if any. A pool
// path that doesn't admit network to destination ends it with errNoExitPath, so the outbound
// takes today's path rather than the exit's refusal. sing-quic's DialConn and ListenPacket finish
// the QUIC handshake and Hysteria2 authentication before they return (only a stream's request
// waits for its first write), so f succeeding proves the path. An error on a path that never
// succeeded is the path's: it counts as a failure, and the next path is tried. An error on a
// path that has succeeded is the destination's, and is returned, unless the path has since
// died.
func usePath[T any](p *exitPaths, ctx context.Context, network string, destination M.Socksaddr, f func(*hysteria2.Client) (T, error)) (T, error) {
	var zero T
	for {
		path := p.newest()
		if path == nil {
			return zero, errNoExitPath
		}
		if !path.personal && !p.allowlist.admits(network, destination) {
			return zero, errNoExitPath
		}
		v, err := f(path.client)
		if err == nil {
			p.succeed(path)
			return v, nil
		}
		if ctx.Err() != nil {
			// The caller gave up, which says nothing about the path. Its error, not the
			// client's, which can carry the pin.
			if path.dead() {
				p.drop(path)
			}
			return zero, ctx.Err()
		}
		switch {
		case !path.succeeded.Load():
			p.drop(path)
			if path.failed.CompareAndSwap(false, true) {
				p.fail()
				p.logger.DebugContext(ctx, "unbounded direct exit path failed")
			}
		case path.dead():
			p.drop(path)
		default:
			return zero, err
		}
	}
}

// newest returns the newest live personal path, else the newest live path, or nil, dropping
// every dead one.
func (p *exitPaths) newest() *exitPath {
	p.mu.Lock()
	dead := p.sweepLocked()
	var path *exitPath
	for i := len(p.paths) - 1; i >= 0; i-- {
		if path == nil || p.paths[i].personal {
			path = p.paths[i]
		}
		if path.personal {
			break
		}
	}
	p.mu.Unlock()
	closePaths(dead)
	return path
}

// sweepLocked drops every dead path and returns them, for the caller to close once it has let
// go of mu.
func (p *exitPaths) sweepLocked() []*exitPath {
	var dead []*exitPath
	p.paths = slices.DeleteFunc(p.paths, func(path *exitPath) bool {
		if path.dead() {
			dead = append(dead, path)
			return true
		}
		return false
	})
	return dead
}

func closePaths(paths []*exitPath) {
	for _, path := range paths {
		path.close()
	}
}

func (p *exitPaths) drop(path *exitPath) {
	p.mu.Lock()
	for i, q := range p.paths {
		if q == path {
			p.paths = append(p.paths[:i], p.paths[i+1:]...)
			break
		}
	}
	p.mu.Unlock()
	path.close()
}

func (p *exitPaths) succeed(path *exitPath) {
	path.succeeded.Store(true)
	p.mu.Lock()
	if !p.closed {
		p.failures = 0
	}
	p.mu.Unlock()
}

func (p *exitPaths) fail() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return
	}
	p.failures++
	if p.failures >= exitFailureLimit {
		p.failures = 0
		p.backoffUntil = p.now().Add(exitBackoff)
	}
}

func (p *exitPaths) failureCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.failures
}

// close closes every path's client and conn. Paths that arrive later are closed at once.
func (p *exitPaths) close() {
	p.mu.Lock()
	p.closed = true
	paths := p.paths
	p.paths = nil
	p.mu.Unlock()
	p.cancel()
	for _, path := range paths {
		path.close()
	}
}

// pathDialer hands a path's client its conn. sing-quic dials once per QUIC connection, so a
// second dial means the first connection died: the path is done, and the dial fails.
type pathDialer struct {
	conn *packetConnAsConn
	used atomic.Bool
}

func (d *pathDialer) DialContext(_ context.Context, network string, _ M.Socksaddr) (net.Conn, error) {
	if N.NetworkName(network) != N.NetworkUDP {
		return nil, errors.New("unbounded: a direct exit path carries only UDP")
	}
	if d.used.Swap(true) {
		_ = d.conn.Close()
		return nil, errPathDead
	}
	// The junk goes first, so the QUIC Initial is never the path's first datagram.
	if err := quicjunk.Write(d.conn); err != nil {
		_ = d.conn.Close()
		return nil, errPathDead
	}
	return d.conn, nil
}

func (d *pathDialer) ListenPacket(context.Context, M.Socksaddr) (net.PacketConn, error) {
	return nil, errors.New("unbounded: a direct exit path carries only UDP")
}

// packetConnAsConn is a net.Conn over a packet conn with one peer, as a direct exit path's is.
// Closing it closes the path's conn, which ends the ICE session and frees broflake's slot.
type packetConnAsConn struct {
	net.PacketConn
	closed atomic.Bool
}

func (c *packetConnAsConn) Read(b []byte) (int, error) {
	n, _, err := c.PacketConn.ReadFrom(b)
	return n, err
}

func (c *packetConnAsConn) Write(b []byte) (int, error) {
	return c.PacketConn.WriteTo(b, exitPathAddr)
}

func (c *packetConnAsConn) RemoteAddr() net.Addr { return exitPathAddr }

func (c *packetConnAsConn) Close() error {
	if c.closed.Swap(true) {
		return nil
	}
	return c.PacketConn.Close()
}

// exitPathMetrics counts the direct exit paths the outbound takes. Never an address.
type exitPathMetrics struct {
	// provider is the meter provider; nil means the global one, looked up at each path through
	// lookup (nil: otel.GetMeterProvider) so that it is whatever the embedder installed last.
	// Tests set lookup rather than OpenTelemetry's global.
	provider metric.MeterProvider
	lookup   func() metric.MeterProvider

	// current holds the counter of the provider it was made from.
	current atomic.Pointer[exitPathCounter]
}

type exitPathCounter struct {
	provider metric.MeterProvider
	paths    metric.Int64Counter
}

var (
	exitPathDirect  = metric.WithAttributeSet(attribute.NewSet(attribute.String("kind", "ice"), attribute.Bool("relayed", false)))
	exitPathRelayed = metric.WithAttributeSet(attribute.NewSet(attribute.String("kind", "ice"), attribute.Bool("relayed", true)))
)

func (m *exitPathMetrics) path(relayed bool) {
	c := m.counter()
	if relayed {
		c.paths.Add(context.Background(), 1, exitPathRelayed)
	} else {
		c.paths.Add(context.Background(), 1, exitPathDirect)
	}
}

// counter returns the current provider's counter, making it when the provider has changed since
// the last path, as protocol/group's currentHedgeTelemetry does.
func (m *exitPathMetrics) counter() *exitPathCounter {
	pr := m.provider
	switch {
	case pr != nil:
	case m.lookup != nil:
		pr = m.lookup()
	default:
		pr = otel.GetMeterProvider()
	}
	// A provider that can't be compared, by its type or by what its value holds, would make ==
	// panic; it gets a fresh counter at every path instead.
	comparable := reflect.ValueOf(pr).Comparable()
	if cur := m.current.Load(); cur != nil && comparable && cur.provider == pr {
		return cur
	}
	c := &exitPathCounter{provider: pr}
	var err error
	if c.paths, err = pr.Meter("lantern-box/unbounded").Int64Counter("unbounded.path",
		metric.WithDescription("Paths the Unbounded outbound took, by kind and whether ICE chose a TURN relay")); err != nil {
		c.paths, _ = noop.Meter{}.Int64Counter("")
	}
	m.current.Store(c)
	return c
}
