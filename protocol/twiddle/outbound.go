// Package twiddle adapts the twiddle transport to sing-box.
//
// The transport itself lives in github.com/getlantern/twiddle and carries no
// sing-box dependency; this package is the thin layer that registers it,
// parses options and wires the dialer, following the samizdat and algeneva
// pattern rather than reflex's fully in-tree one.
package twiddle

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/hashicorp/yamux"
	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/adapter/outbound"
	"github.com/sagernet/sing-box/common/dialer"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing/common/logger"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/common/uot"

	"github.com/getlantern/lantern-box/constant"
	"github.com/getlantern/lantern-box/option"
	tw "github.com/getlantern/twiddle"
)

func RegisterOutbound(registry *outbound.Registry) {
	outbound.Register[option.TwiddleOutboundOptions](registry, constant.TypeTwiddle, NewOutbound)
	outbound.Register[option.TwiddleOutboundOptions](registry, constant.TypeTwiddle2, NewOutbound2)
}

type Outbound struct {
	outbound.Adapter
	logger  logger.ContextLogger
	dialer  N.Dialer
	server  string
	port    uint16
	timeout time.Duration

	mu    sync.Mutex
	creds []*tw.Credential
	cfg   tw.ClientConfig

	sessMu sync.Mutex
	sess   *yamux.Session
	closed bool
	// draining holds sessions retired without closing, on the GO_AWAY path.
	// They are unreferenced once o.sess moves on, so without this Close could
	// not reach them and an outbound shutdown would leave tunnels open until
	// each peer got round to closing its own.
	draining map[*yamux.Session]struct{}

	poolOrigin tw.Origin
	uotClient  *uot.Client

	// wantTmux is the mux option's choice of tmux, and muxState what has
	// been learned of whether this outbound's egress speaks it.
	wantTmux bool
	muxState atomic.Int32
	// negSem lets one dial at a time wait for an egress's first answer; the
	// rest wait for it, or for their own context.
	negSem chan struct{}
	// tm is the tmux tunnel, and tmDraining the tunnels retired on GO_AWAY,
	// as sess and draining are for yamux. Guarded by sessMu.
	tm         *tmSession
	tmDraining map[*tmSession]struct{}
}

const (
	// muxUnknown: tmux was asked for and no egress has answered yet. Dials
	// wait for the egress's preface, so a yamux-only egress is caught on the
	// first dial rather than by failing the connections on it.
	muxUnknown int32 = iota
	// muxTmux: the egress has answered with tmux's preface.
	muxTmux
	// muxYamux: the egress does not speak tmux, so this outbound uses yamux
	// for the rest of its life.
	muxYamux
)

const maxCredPool = 32

func NewOutbound(ctx context.Context, router adapter.Router, lg log.ContextLogger, tag string, options option.TwiddleOutboundOptions) (adapter.Outbound, error) {
	return newOutbound(ctx, router, lg, tag, options, constant.TypeTwiddle)
}

// NewOutbound2 is twiddle2: twiddle with start shaping. See startModel.
func NewOutbound2(ctx context.Context, router adapter.Router, lg log.ContextLogger, tag string, options option.TwiddleOutboundOptions) (adapter.Outbound, error) {
	return newOutbound(ctx, router, lg, tag, options, constant.TypeTwiddle2)
}

func newOutbound(ctx context.Context, router adapter.Router, lg log.ContextLogger, tag string, options option.TwiddleOutboundOptions, typ string) (adapter.Outbound, error) {
	model, mode, err := startModel(typ, options.StartShaping)
	if err != nil {
		return nil, err
	}
	ticket, err := base64.StdEncoding.DecodeString(options.Ticket)
	if err != nil {
		return nil, fmt.Errorf("twiddle: bad ticket: %w", err)
	}
	psk, err := hex.DecodeString(options.PSK)
	if err != nil {
		return nil, fmt.Errorf("twiddle: bad psk: %w", err)
	}
	// Optional: provisioning gained full_ticket after clients were already
	// deployed with ticket and psk alone, and a nil companion degrades to
	// resumption-only rather than failing.
	var fullTicket []byte
	if options.FullTicket != "" {
		if fullTicket, err = base64.StdEncoding.DecodeString(options.FullTicket); err != nil {
			return nil, fmt.Errorf("twiddle: bad full_ticket: %w", err)
		}
	}
	cred, err := tw.CredentialFromWireFull(ticket, fullTicket, psk)
	if err != nil {
		return nil, err
	}

	if options.CoverSNI == "" {
		return nil, fmt.Errorf("twiddle: cover_sni is required; it must agree with the egress's masquerade_upstream")
	}
	cover, err := tw.CoverFor(options.CoverSNI)
	if err != nil {
		return nil, err
	}
	if len(cred.Ticket) != cover.TicketLen {
		return nil, fmt.Errorf("twiddle: credential ticket length %d does not match cover %d", len(cred.Ticket), cover.TicketLen)
	}

	pool, err := tw.LoadPool(tw.Sources{
		Device:       options.HelloPoolDevicePath,
		Config:       options.HelloPoolPath,
		ConfigInline: options.HelloPool,
		// The built-in pool is opt-in in the core because it is stale by
		// construction. It is enabled here for the reason argued at
		// TestOutboundDegradesToEmbeddedOnACorruptPool: a stale fingerprint on
		// every client beats no outbound on every client, and both need the same
		// config push to clear.
		AllowEmbedded: true,
	})
	if err != nil {
		return nil, err
	}
	for _, skipped := range pool.Skipped {
		lg.Warn("twiddle: ", skipped)
	}
	lg.Info("twiddle: ", len(pool.Hellos), " hellos from the ", pool.Origin, " pool")

	timeout := 15 * time.Second
	if options.ConnectTimeout != "" {
		if timeout, err = time.ParseDuration(options.ConnectTimeout); err != nil {
			return nil, fmt.Errorf("twiddle: invalid connect_timeout: %w", err)
		}
	}
	outboundDialer, err := dialer.New(ctx, options.DialerOptions, options.ServerIsDomain())
	if err != nil {
		return nil, err
	}

	// The contact memory decides the opening shape per connection: full on
	// first contact with an egress, resumed afterwards, full again once a
	// censor can no longer be assumed to remember. Nil disables it entirely and
	// restores resumption-only behaviour.
	//
	// Safe to enable before anything else is ready. It degrades to resumption
	// unless ALL THREE of a probed full profile, a pool hello whose ECH payload
	// can carry the ticket, and a companion ticket are present -- and the cover
	// table ships no full profile at all, so today it always degrades. That is
	// deliberate: when per-egress probing and full_ticket provisioning land, the
	// path activates without another lantern-box release.
	var contacts *tw.ContactMemory
	if !options.DisableFullHandshake {
		contacts = tw.NewContactMemory(0, 0)
	}

	o := &Outbound{
		Adapter:    outbound.NewAdapterWithDialerOptions(typ, tag, []string{N.NetworkTCP, N.NetworkUDP}, options.DialerOptions),
		logger:     lg,
		dialer:     outboundDialer,
		server:     options.Server,
		port:       options.ServerPort,
		timeout:    timeout,
		creds:      []*tw.Credential{cred},
		poolOrigin: pool.Origin,
		cfg: tw.ClientConfig{
			Pool:     pool.Hellos,
			Cover:    cover,
			Shaper:   tw.BrowsingShaper(false),
			Contacts: contacts,

			StartShaping: model,
			StartMode:    mode,
		},
	}
	o.uotClient = &uot.Client{Dialer: (*uotDialer)(o), Version: uot.Version}
	o.negSem = make(chan struct{}, 1)
	switch options.Mux {
	case "", "yamux":
	case "tmux":
		o.wantTmux = true
	default:
		return nil, fmt.Errorf("twiddle: unknown mux %q", options.Mux)
	}
	return o, nil
}

// scheduleProbeTimeout is twiddle2's probe timeout in schedule mode, whose
// turns on the first packets after the opening cost a probe that opens a new
// tunnel about four extra round trips: at Iran's 300ms, over a second more
// than twiddle needs. With the default a route twiddle passes would fail
// twiddle2, skewing the bandit's comparison.
const scheduleProbeTimeout = 5 * time.Second

// ProbeTimeoutHint gives autoselect groups scheduleProbeTimeout for an
// outbound in schedule mode, and 0, the type's default, otherwise: sizes mode
// takes no turns and needs no more than twiddle.
func (o *Outbound) ProbeTimeoutHint() time.Duration {
	if o.cfg.StartShaping != nil && o.cfg.StartMode == tw.StartSchedule {
		return scheduleProbeTimeout
	}
	return 0
}

func (o *Outbound) DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	if o.useTmux() {
		var conn net.Conn
		var err error
		switch N.NetworkName(network) {
		case N.NetworkUDP:
			if err := checkDgramDest(destination); err != nil {
				return nil, err
			}
			conn, err = o.dialTmux(ctx, openDgramConn(destination, true))
		case N.NetworkTCP:
			dest := destination.String()
			if err := checkStreamDest(dest); err != nil {
				return nil, err
			}
			conn, err = o.dialTmux(ctx, openStreamConn(dest))
		default:
			return nil, fmt.Errorf("twiddle: unsupported network: %s", network)
		}
		if !errors.Is(err, errTmuxFallback) {
			return conn, err
		}
	}
	switch N.NetworkName(network) {
	case N.NetworkUDP:
		return o.uotClient.DialContext(ctx, network, destination)
	case N.NetworkTCP:
	default:
		return nil, fmt.Errorf("twiddle: unsupported network: %s", network)
	}
	return o.dialTunnel(ctx, destination)
}

// dialTunnel opens one multiplexed stream to destination on the shared outer
// connection, building that connection if there is not a live one.
//
// Both the TCP path and UoT's inner dial land here, which is the point: a UDP
// association rides the same tunnel as everything else rather than opening one
// of its own. A twiddle connection per association would put a fresh opening on
// the wire for every DNS lookup, which is the pattern muxing exists to remove.
func (o *Outbound) dialTunnel(ctx context.Context, destination M.Socksaddr) (net.Conn, error) {
	var openErr error
	for attempt := 0; attempt < 2; attempt++ {
		sess, err := o.ensureSession(ctx)
		if err != nil {
			return nil, err
		}
		stream, err := sess.Open()
		if err != nil {
			// GO_AWAY means the egress will take no NEW streams. The ones
			// already running on this tunnel are still live and still carrying
			// user traffic, and yamux's Close takes down the session AND every
			// stream on it -- so closing here would drop unrelated connections
			// because an unrelated dial arrived late. The session is retired
			// from the cache and left to drain instead; the peer closes the
			// socket once it is done, which shuts the session down on its own.
			// Any other Open failure means the session is already unusable, so
			// there is nothing to drain and the socket should go back now.
			o.retireSession(sess, !errors.Is(err, yamux.ErrRemoteGoAway))
			openErr = err
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			continue
		}
		if err := writeDestination(stream, destination.String()); err != nil {
			stream.Close()
			return nil, err
		}
		return stream, nil
	}
	return nil, fmt.Errorf("twiddle: open stream after replacing session: %w", openErr)
}

func (o *Outbound) ensureSession(ctx context.Context) (*yamux.Session, error) {
	o.sessMu.Lock()
	defer o.sessMu.Unlock()
	// Close nils the session, so without this a dial arriving afterwards would
	// read that as "no tunnel yet" and build a fresh one -- an outbound that
	// quietly resurrects itself, holding a connection nothing will ever close.
	if o.closed {
		return nil, net.ErrClosed
	}
	if o.sess != nil && !o.sess.IsClosed() {
		return o.sess, nil
	}
	o.logger.TraceContext(ctx, "opening twiddle tunnel to ", o.server, ":", o.port)
	conn, err := o.openTunnel(ctx)
	if err != nil {
		return nil, err
	}
	sess, err := yamux.Client(newMuxConn(conn), muxConfig())
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("twiddle: mux: %w", err)
	}
	o.sess = sess
	return sess, nil
}

// openTunnel dials the egress and runs twiddle's opening, with a credential
// of its own. Call with sessMu held.
func (o *Outbound) openTunnel(ctx context.Context) (*tw.Conn, error) {
	cred := o.takeCredential()
	if cred == nil {
		return nil, fmt.Errorf("twiddle: no unused ticket; refusing to reuse")
	}
	raw, err := o.dialer.DialContext(ctx, N.NetworkTCP, M.ParseSocksaddrHostPort(o.server, o.port))
	if err != nil {
		o.putCredential(cred)
		return nil, fmt.Errorf("twiddle: TCP dial failed: %w", err)
	}
	raw.SetDeadline(time.Now().Add(o.timeout))
	cfg := o.cfg
	cfg.Credential = cred
	conn, next, err := tw.Client(raw, cfg)
	if err != nil {
		raw.Close()
		return nil, fmt.Errorf("twiddle: opening failed: %w", err)
	}
	raw.SetDeadline(time.Time{})
	if next != nil {
		o.putCredential(next)
	}
	return conn, nil
}

// errTmuxFallback sends a dial to yamux: the egress does not speak tmux.
var errTmuxFallback = errors.New("twiddle: egress does not speak tmux")

func (o *Outbound) useTmux() bool { return o.wantTmux && o.muxState.Load() != muxYamux }

// dialTmux opens a stream or flow with open on the shared tmux tunnel,
// building it if there is not a live one, as dialTunnel does for yamux.
//
// Until an egress has answered with tmux's preface, a dial waits for it: an
// egress from before tmux reads the preface as a yamux header with a bad
// version and closes the tunnel, and the dial then returns errTmuxFallback,
// having moved the outbound to yamux for good. That costs one round trip on
// the outbound's first tunnel, and no connection fails over it.
func (o *Outbound) dialTmux(ctx context.Context, open func(context.Context, *tmSession) (net.Conn, error)) (net.Conn, error) {
	if o.muxState.Load() == muxUnknown {
		// One dial at a time learns whether the egress speaks tmux; the rest
		// wait for its answer rather than racing it onto tunnels of their own.
		select {
		case o.negSem <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		switch o.muxState.Load() {
		case muxUnknown:
			defer func() { <-o.negSem }()
			return o.negotiateTmux(ctx, open)
		case muxYamux:
			<-o.negSem
			return nil, errTmuxFallback
		}
		<-o.negSem
	}
	var openErr error
	for attempt := 0; attempt < 2; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		s, err := o.ensureTmSession(ctx)
		if err != nil {
			return nil, err
		}
		c, err := open(ctx, s)
		if errors.Is(err, errTmBadDestination) {
			// The caller's mistake, not the tunnel's.
			return nil, err
		}
		if err != nil {
			// See dialTunnel: a tunnel going away still carries live
			// streams, so it drains rather than closes.
			o.retireTmSession(s, !errors.Is(err, errTmGoAway))
			openErr = err
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			continue
		}
		return c, nil
	}
	return nil, fmt.Errorf("twiddle: open tmux stream after replacing session: %w", openErr)
}

// negotiateTmux is a dial on an outbound whose egress has not answered yet:
// it opens a tunnel, opens with open on it, and waits for the egress's
// preface or the tunnel's end. Call holding negSem.
func (o *Outbound) negotiateTmux(ctx context.Context, open func(context.Context, *tmSession) (net.Conn, error)) (net.Conn, error) {
	s, err := o.ensureTmSession(ctx)
	if err != nil {
		return nil, err
	}
	c, openErr := open(ctx, s)
	if errors.Is(openErr, errTmBadDestination) {
		return nil, openErr
	}
	// An open that failed to write has closed the tunnel, with the error an
	// egress that rejected the preface causes: awaitTmux classifies it.
	if err := o.awaitTmux(ctx, s); err != nil {
		if c != nil {
			_ = c.Close()
		}
		return nil, err
	}
	if openErr != nil {
		o.retireTmSession(s, true)
		return nil, openErr
	}
	return c, nil
}

// awaitTmux waits for the egress's answer on a tunnel of an outbound that has
// not had one yet.
func (o *Outbound) awaitTmux(ctx context.Context, s *tmSession) error {
	t := time.NewTimer(o.timeout)
	defer t.Stop()
	select {
	case <-s.confirmed:
		o.muxState.CompareAndSwap(muxUnknown, muxTmux)
		return nil
	case <-s.closed:
		select {
		case <-s.confirmed:
			// It answered, then closed.
			o.muxState.CompareAndSwap(muxUnknown, muxTmux)
			o.retireTmSession(s, true)
			return fmt.Errorf("twiddle: tmux tunnel closed: %w", s.err)
		default:
		}
		if !rejectedTmux(s.err) {
			o.retireTmSession(s, true)
			return fmt.Errorf("twiddle: tmux tunnel closed before the egress answered: %w", s.err)
		}
		// Published before the tunnel is retired, so no dial builds another
		// tmux tunnel in between.
		if o.muxState.CompareAndSwap(muxUnknown, muxYamux) {
			o.logger.Warn("twiddle: egress ", o.server, ":", o.port, " does not speak tmux (", s.err, "); using yamux")
		}
		o.retireTmSession(s, true)
		return errTmuxFallback
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		o.retireTmSession(s, true)
		return fmt.Errorf("twiddle: no tmux answer from the egress in %v", o.timeout)
	}
}

// rejectedTmux reports whether a tunnel that ended before the egress
// answered, after an opening that succeeded, was rejected by an egress that
// speaks only yamux. Such an egress closes the tunnel as soon as it has read
// the preface: the client reads twiddle's close_notify, or, when it was
// writing (twiddle2 sends its start schedule's padding), finds the socket
// gone. A tunnel that times out is not taken as a rejection. A reset on the
// way is, wrongly: that costs the outbound tmux's savings, not its
// connectivity, since every egress speaks yamux.
func rejectedTmux(err error) bool {
	return errors.Is(err, errNotTmux) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNRESET)
}

func (o *Outbound) ensureTmSession(ctx context.Context) (*tmSession, error) {
	o.sessMu.Lock()
	defer o.sessMu.Unlock()
	if o.closed {
		return nil, net.ErrClosed
	}
	if o.muxState.Load() == muxYamux {
		return nil, errTmuxFallback
	}
	if o.tm != nil && !o.tm.IsClosed() && !o.tm.goingAway() {
		return o.tm, nil
	}
	if o.tm != nil && !o.tm.IsClosed() {
		o.drainTm(o.tm)
	}
	o.tm = nil
	o.logger.TraceContext(ctx, "opening twiddle tmux tunnel to ", o.server, ":", o.port)
	conn, err := o.openTunnel(ctx)
	if err != nil {
		return nil, err
	}
	o.tm = newTmSession(conn, conn, graceCloser{conn}, true, tmClient{})
	return o.tm, nil
}

// retireTmSession is retireSession for tmux.
func (o *Outbound) retireTmSession(s *tmSession, closeIt bool) {
	o.sessMu.Lock()
	defer o.sessMu.Unlock()
	if o.tm != s {
		return
	}
	o.tm = nil
	if closeIt {
		_ = s.Close()
		return
	}
	o.drainTm(s)
}

// drainTm keeps s, going away, where Close can reach it until it closes. Call
// with sessMu held.
func (o *Outbound) drainTm(s *tmSession) {
	if o.tmDraining == nil {
		o.tmDraining = make(map[*tmSession]struct{})
	}
	o.tmDraining[s] = struct{}{}
	go func() {
		<-s.closed
		o.sessMu.Lock()
		delete(o.tmDraining, s)
		o.sessMu.Unlock()
	}()
}

// tmClient is a client session's handler: the egress opens nothing, and a
// session that tries is closed before either is called.
type tmClient struct{}

func (tmClient) tmStream(_ context.Context, st *tmStream, _ string) { st.fail(errStreamReset) }
func (tmClient) tmDgram(_ context.Context, d *tmDgram)              { d.fail() }

// uotDialer carries UoT's inner dial without routing it back through Outbound.
//
// uot.Client needs an N.Dialer and Outbound is one, but wiring it to itself
// makes both DialContext(udp) and ListenPacket self-referential: their
// termination then rests on uot.Client never handing UDP back to DialContext
// and never calling Dialer.ListenPacket at all. Both hold in sing v0.8.13 --
// and both are upstream details that a dependency bump could change, at which
// point the failure is an unbounded recursion in production rather than a
// compile error. Cutting the loop here costs nothing and matches how unbounded,
// samizdat and water each wire their own UoT client.
//
// It reaches dialTunnel, so UoT's inner connection is a stream on the shared
// session rather than a tunnel of its own.
type uotDialer Outbound

func (d *uotDialer) DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	if N.NetworkName(network) != N.NetworkTCP {
		return nil, fmt.Errorf("twiddle: uot inner dial must be TCP, got %q: %w", network, os.ErrInvalid)
	}
	return (*Outbound)(d).dialTunnel(ctx, destination)
}

func (d *uotDialer) ListenPacket(ctx context.Context, destination M.Socksaddr) (net.PacketConn, error) {
	return nil, fmt.Errorf("twiddle: uotDialer does not support ListenPacket: %w", os.ErrInvalid)
}

// retireSession removes sess as the cached tunnel so the next dial builds a
// fresh one. It closes sess only when closeIt is set -- see the GO_AWAY note in
// dialTunnel for why that is not always wanted.
func (o *Outbound) retireSession(sess *yamux.Session, closeIt bool) {
	o.sessMu.Lock()
	defer o.sessMu.Unlock()
	if o.sess != sess {
		return
	}
	o.sess = nil
	if closeIt {
		sess.Close()
		return
	}
	if o.draining == nil {
		o.draining = make(map[*yamux.Session]struct{})
	}
	o.draining[sess] = struct{}{}
	go func() {
		// Drop it once the peer finishes with it, so a long-lived outbound does
		// not accumulate a record per GO_AWAY.
		<-sess.CloseChan()
		o.sessMu.Lock()
		delete(o.draining, sess)
		o.sessMu.Unlock()
	}()
}

// takeCredential claims one unused ticket. It never reuses: a parallel burst
// with one ticket opens one tunnel (via ensureSession's lock) and the rest
// ride streams. An exhausted pool fails rather than emitting the same PSK
// identity on two connections.
func (o *Outbound) takeCredential() *tw.Credential {
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.creds) == 0 {
		return nil
	}
	last := len(o.creds) - 1
	c := o.creds[last]
	o.creds = o.creds[:last]
	return c
}

func (o *Outbound) putCredential(c *tw.Credential) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.creds = append(o.creds, c)
	if len(o.creds) > maxCredPool {
		o.creds = o.creds[len(o.creds)-maxCredPool:]
	}
}

func writeDestination(conn net.Conn, dest string) error {
	if len(dest) == 0 || len(dest) > 4096 {
		return fmt.Errorf("twiddle: destination length %d out of range", len(dest))
	}
	buf := make([]byte, 2+len(dest))
	buf[0] = byte(len(dest) >> 8)
	buf[1] = byte(len(dest))
	copy(buf[2:], dest)
	if _, err := conn.Write(buf); err != nil {
		return fmt.Errorf("twiddle: failed to send destination: %w", err)
	}
	return nil
}

func (o *Outbound) ListenPacket(ctx context.Context, destination M.Socksaddr) (net.PacketConn, error) {
	if o.useTmux() {
		if err := checkDgramDest(destination); err != nil {
			return nil, err
		}
		conn, err := o.dialTmux(ctx, openDgramConn(destination, false))
		if !errors.Is(err, errTmuxFallback) {
			if err != nil {
				return nil, err
			}
			return conn.(*tmDgram), nil
		}
	}
	return o.uotClient.ListenPacket(ctx, destination)
}

func (o *Outbound) Network() []string { return []string{N.NetworkTCP, N.NetworkUDP} }

func (o *Outbound) Close() error {
	o.sessMu.Lock()
	defer o.sessMu.Unlock()
	o.closed = true
	var err error
	if o.sess != nil {
		err = o.sess.Close()
		o.sess = nil
	}
	// Sessions left to drain are still ours to tear down: shutdown is the point
	// at which "let the peer finish" stops being the right trade.
	for sess := range o.draining {
		sess.Close()
		delete(o.draining, sess)
	}
	if o.tm != nil {
		_ = o.tm.Close()
		o.tm = nil
	}
	for s := range o.tmDraining {
		_ = s.Close()
		delete(o.tmDraining, s)
	}
	return err
}

// openStreamConn and openDgramConn open with dialTmux, returning a nil
// net.Conn, not a nil *tmStream or *tmDgram in one, when the open fails.
func openStreamConn(dest string) func(context.Context, *tmSession) (net.Conn, error) {
	return func(ctx context.Context, s *tmSession) (net.Conn, error) {
		st, err := s.openStream(ctx, dest)
		if err != nil {
			return nil, err
		}
		return st, nil
	}
}

func openDgramConn(dest M.Socksaddr, connect bool) func(context.Context, *tmSession) (net.Conn, error) {
	return func(ctx context.Context, s *tmSession) (net.Conn, error) {
		d, err := s.openDgram(ctx, dest, connect)
		if err != nil {
			return nil, err
		}
		return d, nil
	}
}
