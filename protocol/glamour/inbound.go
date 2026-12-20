package glamour

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/getlantern/glamour"
	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/adapter/inbound"
	"github.com/sagernet/sing-box/common/listener"
	"github.com/sagernet/sing-box/log"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/service"

	"github.com/getlantern/lantern-box/constant"
	"github.com/getlantern/lantern-box/option"
)

// RegisterInbound registers the glamour inbound with the given registry.
func RegisterInbound(registry *inbound.Registry) {
	inbound.Register[option.GlamourInboundOptions](registry, constant.TypeGlamour, NewInbound)
}

// serverRetry is how often an inbound whose stream server failed to start
// tries again, splicing every connection meanwhile.
var serverRetry = 30 * time.Second

// detourWait bounds how long post-start waits on the inbound manager to
// check the detour. It answers at once during a box's start; an inbound
// created into a running box starts under the manager's lock, so there the
// check finishes once creation does.
var detourWait = 500 * time.Millisecond

// newStreamServer makes a stream server; tests replace it.
var newStreamServer = func(p *glamour.Program, cfg glamour.StreamServerConfig) (*glamour.StreamServer, error) {
	return p.NewStreamServer(cfg)
}

// testDial, set by tests, dials a dial masquerade's upstreams.
var testDial func(ctx context.Context, network, addr string) (net.Conn, error)

// testDetourChecked, if set, gets the inbound's tag and the result of a
// detour check that ends after post-start.
var testDetourChecked func(tag string, err error)

// testBeforeDetourCheck, if set, runs before an inbound's detour check.
var testBeforeDetourCheck func(tag string)

// testBeforeHandoff, if set, runs between a served stream's handshake and
// its handoff to the router.
var testBeforeHandoff func()

// Inbound is the server side of a spec's stream section (glamour DESIGN
// §18.6). It owns one glamour StreamServer, serving all of its listeners,
// and claims its key and state directory for as long as it runs: no other
// glamour inbound in the process may hold either.
type Inbound struct {
	inbound.Adapter
	ctx      context.Context
	logger   log.ContextLogger
	router   adapter.ConnectionRouterEx
	listener *listener.Listener
	prog     *glamour.Program
	masq     glamour.StreamMasquerade
	cfg      glamour.StreamServerConfig
	id       serverID
	// detour is the detour check's state: detourPending until post-start's
	// check ends, then detourOK or detourBad. Only with detourOK is a
	// connection served; otherwise it is spliced. The listener opens in
	// Start, before post-start, so this covers a box's start too.
	detour atomic.Int32

	// srv is the stream server, nil until NewStreamServer succeeds and
	// after Close. Handlers read it without waiting on mu, which
	// construction holds.
	srv atomic.Pointer[glamour.StreamServer]

	// mu serializes Start, the retry's construction and Close, so Close
	// waits for a Start in flight, and whichever holds the claim releases
	// it exactly once.
	mu      sync.Mutex
	claimed bool
	closed  bool
	stop    chan struct{} // stops the retry; set with the claim

	// conns are the connections the inbound holds, splicing or classifying
	// them, which Close closes. A served stream leaves it for the router.
	connsMu     sync.Mutex
	conns       map[net.Conn]struct{}
	connsClosed bool
}

// NewInbound creates a glamour inbound. It checks the options and builds
// the masquerade, but leaves the state directory alone until Start, so a
// config check doesn't take its lock.
func NewInbound(ctx context.Context, router adapter.Router, logger log.ContextLogger, tag string, options option.GlamourInboundOptions) (adapter.Inbound, error) {
	prog, key, masq, err := validateInbound(options)
	if err != nil {
		return nil, fmt.Errorf("glamour inbound %s: %w", tag, err)
	}
	i := &Inbound{
		Adapter: inbound.NewAdapter(constant.TypeGlamour, tag),
		ctx:     ctx,
		logger:  logger,
		router:  router,
		prog:    prog,
	}
	if i.id, err = newServerID(prog, key, options.StateDir); err != nil {
		return nil, fmt.Errorf("glamour inbound %s: %w", tag, err)
	}
	// The masquerade hands each upstream it dials to the inbound, which
	// tracks it, so Close ends every splice, even one left reading the
	// upstream after the peer half-closed, in either mode.
	if masq, err = newMasquerade(options.Masquerade, i.wrapUpstream); err != nil {
		return nil, fmt.Errorf("glamour inbound %s: masquerade: %w", tag, err)
	}
	i.masq = masq
	i.cfg = glamour.StreamServerConfig{
		Env:        glamour.Env{Key: key},
		Masquerade: masq,
		// The claim and the lock name the directory alike: set once it
		// resolves.
		StateDir: i.id.dir,
		Logf: func(format string, args ...any) {
			logger.Warn("glamour inbound ", tag, ": ", fmt.Sprintf(format, args...))
		},
	}
	if options.Masquerade.Mode != "transparent" && options.Masquerade.Seed == "" {
		logger.Warn("glamour inbound ", tag, ": masquerade has no seed, so a peer may meet another upstream after a restart")
	}
	i.listener = listener.New(listener.Options{
		Context:           ctx,
		Logger:            logger,
		Network:           []string{N.NetworkTCP},
		Listen:            options.ListenOptions,
		ConnectionHandler: i,
	})
	return i, nil
}

// validateInbound compiles options' spec, decodes its key and builds the
// masquerade.
func validateInbound(options option.GlamourInboundOptions) (*glamour.Program, []byte, glamour.StreamMasquerade, error) {
	//nolint:staticcheck
	if options.Detour == "" {
		return nil, nil, nil, errors.New("missing detour: the inbound to hand served streams to")
	}
	if options.StateDir == "" {
		return nil, nil, nil, errors.New("missing state_dir: the replay cache must survive a restart, on a durable volume")
	}
	prog, err := CompileSpec(options.Spec)
	if err != nil {
		return nil, nil, nil, err
	}
	if !prog.HasStream() {
		return nil, nil, nil, errors.New("spec has no stream section")
	}
	key, err := DecodeKey(options.Key)
	if err != nil {
		return nil, nil, nil, err
	}
	if len(key) == 0 {
		return nil, nil, nil, errors.New("missing key: the spec's stream section needs one")
	}
	masq, err := newMasquerade(options.Masquerade, nil)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("masquerade: %w", err)
	}
	return prog, key, masq, nil
}

// newMasquerade builds the masquerade o describes, wrapping each upstream
// it dials with wrap, if set.
func newMasquerade(o option.GlamourMasqueradeOptions, wrap func(net.Conn) net.Conn) (glamour.StreamMasquerade, error) {
	switch o.Mode {
	case "", "dial":
		if o.Upstream != "" || o.Mark != 0 {
			return nil, errors.New(`upstream and mark are for mode "transparent"; "dial" takes upstreams`)
		}
		for _, u := range o.Upstreams {
			if err := checkHostPort(u); err != nil {
				return nil, fmt.Errorf("upstream %q: %w", u, err)
			}
		}
		var seed []byte
		if o.Seed != "" {
			var err error
			if seed, err = base64.StdEncoding.DecodeString(o.Seed); err != nil {
				return nil, errors.New("seed is not valid base64")
			}
		}
		return glamour.NewDialMasquerade(glamour.DialMasqueradeConfig{Upstreams: o.Upstreams, Seed: seed, Dial: testDial, WrapUpstream: wrap})
	case "transparent":
		if len(o.Upstreams) > 0 || o.Seed != "" {
			return nil, errors.New(`upstreams and seed are for mode "dial"; "transparent" takes upstream and mark`)
		}
		if err := checkHostPort(o.Upstream); err != nil {
			return nil, fmt.Errorf("upstream %q: %w", o.Upstream, err)
		}
		return glamour.NewTransparentMasquerade(transparentConfig(o, wrap))
	default:
		return nil, fmt.Errorf("unknown mode %q: want dial or transparent", o.Mode)
	}
}

// transparentConfig is a transparent masquerade's configuration, with its
// upstreams wrapped by wrap as a dial masquerade's are.
func transparentConfig(o option.GlamourMasqueradeOptions, wrap func(net.Conn) net.Conn) glamour.TransparentMasqueradeConfig {
	return glamour.TransparentMasqueradeConfig{Upstream: o.Upstream, Mark: o.Mark, WrapUpstream: wrap}
}

// checkHostPort checks that hp is host:port with a port in 1–65535, which
// SplitHostPort alone doesn't.
func checkHostPort(hp string) error {
	_, port, err := net.SplitHostPort(hp)
	if err != nil {
		return err
	}
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil || n == 0 {
		return fmt.Errorf("port %q is not a number in 1-65535", port)
	}
	return nil
}

// Start claims the inbound's key and state directory, makes its stream
// server, and starts the listener. It fails when another glamour inbound
// holds the key or the directory. A stream server that fails to start
// leaves the listener up, splicing every connection to the masquerade, and
// is retried every serverRetry. Post-start checks the detour.
func (i *Inbound) Start(stage adapter.StartStage) error {
	switch stage {
	case adapter.StartStateStart:
		return i.start()
	case adapter.StartStatePostStart:
		return i.postStart()
	}
	return nil
}

func (i *Inbound) start() error {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.closed {
		return fmt.Errorf("glamour inbound %s: closed", i.Tag())
	}
	if err := claim(i.id, i); err != nil {
		return err
	}
	i.claimed = true
	i.stop = make(chan struct{})
	if !i.startServerLocked() {
		go i.retryServer(i.stop, serverRetry)
	}
	if err := i.listener.Start(); err != nil {
		// sing-box may drop an inbound whose Start fails without closing it.
		return errors.Join(err, i.releaseLocked())
	}
	return nil
}

// startServerLocked tries to make the stream server and reports whether
// one is running.
func (i *Inbound) startServerLocked() bool {
	if !i.id.resolved() {
		// A path that didn't resolve names no directory to build on: its
		// links may lead anywhere. Resolve it again, then move the claim.
		id := i.id
		if !id.resolve() {
			i.logger.Error("glamour inbound ", i.Tag(), ": state_dir ", i.id.raw, " can't be resolved yet, so every connection goes to the masquerade")
			return false
		}
		if err := reclaimDir(i.id.dir, id.dir, i); err != nil {
			i.logger.Error(err, "; every connection goes to the masquerade")
			return false
		}
		i.id = id
		i.cfg.StateDir = id.dir
	}
	srv, err := newStreamServer(i.prog, i.cfg)
	if err != nil {
		i.logger.Error("glamour inbound ", i.Tag(), ": the stream server failed to start, so every connection goes to the masquerade: ", err)
		return false
	}
	i.srv.Store(srv)
	return true
}

// retryServer retries every, read by its caller, as the package-level
// interval may change once it runs.
func (i *Inbound) retryServer(stop chan struct{}, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
		}
		i.mu.Lock()
		done := !i.claimed || i.srv.Load() != nil || i.startServerLocked()
		i.mu.Unlock()
		if done {
			return
		}
	}
}

// releaseLocked stops the retry and closes the stream server, releasing
// the directory's lock, then gives up the claim, so the next inbound on
// the directory, as after a reload, can take both at once.
func (i *Inbound) releaseLocked() error {
	if !i.claimed {
		return nil
	}
	i.claimed = false
	close(i.stop)
	var err error
	if srv := i.srv.Swap(nil); srv != nil {
		err = srv.Close()
	}
	unclaim(i.id, i)
	return err
}

const (
	detourPending int32 = iota
	detourOK
	detourBad
)

// settleDetour records the detour check's result.
func (i *Inbound) settleDetour(err error) {
	if err != nil {
		i.detour.Store(detourBad)
		return
	}
	i.detour.Store(detourOK)
}

// postStart checks the detour. During a box's start, the inbound manager
// answers at once, and a bad detour fails the start. An inbound created
// into a running box starts under the manager's lock, so the check can
// only finish after: then a bad detour is logged, and every connection
// spliced. Until the check ends, every connection is spliced.
func (i *Inbound) postStart() error {
	m := service.FromContext[adapter.InboundManager](i.ctx)
	if m == nil {
		// A box always has one. Without it the detour can't be checked, so
		// it stays pending, and every connection is spliced.
		i.logger.Warn("glamour inbound ", i.Tag(), ": no inbound manager to check the detour with, so every connection goes to the masquerade")
		return nil
	}
	done := make(chan error, 1)
	go func() {
		if testBeforeDetourCheck != nil {
			testBeforeDetourCheck(i.Tag())
		}
		done <- i.checkDetour(m)
	}()
	select {
	case err := <-done:
		i.settleDetour(err)
		return err
	case <-time.After(detourWait):
	}
	go func() {
		err := <-done
		i.settleDetour(err)
		if err != nil {
			i.logger.Error(err, "; every connection goes to the masquerade")
		}
		if testDetourChecked != nil {
			testDetourChecked(i.Tag(), err)
		}
	}()
	return nil
}

// checkDetour checks that the inbound's detour names an inbound in m that
// takes injected TCP connections. sing-box's router checks only as it
// routes a connection, which here is after the handshake.
func (i *Inbound) checkDetour(m adapter.InboundManager) error {
	detour := i.listener.ListenOptions().Detour //nolint:staticcheck
	target, ok := m.Get(detour)
	switch {
	case !ok:
		return fmt.Errorf("glamour inbound %s: detour %q: no such inbound", i.Tag(), detour)
	case detour == i.Tag():
		return fmt.Errorf("glamour inbound %s: detour names itself", i.Tag())
	}
	if _, ok := target.(adapter.TCPInjectableInbound); !ok {
		return fmt.Errorf("glamour inbound %s: detour %q: a %s inbound takes no injected TCP connections", i.Tag(), detour, target.Type())
	}
	return nil
}

// CheckDetours checks every glamour inbound's detour in m, as post-start
// does, for a config check, which builds a box but doesn't start it.
func CheckDetours(m adapter.InboundManager) error {
	for _, ib := range m.Inbounds() {
		if g, ok := ib.(*Inbound); ok {
			if err := g.checkDetour(m); err != nil {
				return err
			}
		}
	}
	return nil
}

// Close stops the listener and the retry, closes the stream server, and
// gives up the claim, waiting for a Start in flight. It closes the
// connections the inbound still holds, ending their splices.
func (i *Inbound) Close() error {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.closed = true
	err := errors.Join(i.listener.Close(), i.releaseLocked())
	i.connsMu.Lock()
	i.connsClosed = true
	conns := i.conns
	i.conns = nil
	i.connsMu.Unlock()
	// Outside connsMu: a tracked conn's Close untracks itself.
	for c := range conns {
		c.Close()
	}
	return err
}

// wrapUpstream is the masquerade's WrapUpstream hook: it tracks each
// upstream the masquerade dials until it closes, so Close can close it.
// Once Close has run it returns nil, which fails the splice.
func (i *Inbound) wrapUpstream(c net.Conn) net.Conn {
	up := &trackedConn{Conn: c, i: i}
	if !i.track(up) {
		return nil
	}
	return up
}

// trackedConn leaves the inbound's tracking when it closes, and half-closes
// as the connection it wraps does.
type trackedConn struct {
	net.Conn
	i *Inbound
}

func (c *trackedConn) Close() error {
	c.i.untrack(c)
	return c.Conn.Close()
}

func (c *trackedConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return errors.ErrUnsupported
}

// track holds conn until untrack, so Close can close it, and reports
// false, having closed conn, once Close has run. It closes conn only after
// letting go of connsMu, since a tracked conn's Close untracks itself.
func (i *Inbound) track(conn net.Conn) bool {
	i.connsMu.Lock()
	closed := i.connsClosed
	if !closed {
		if i.conns == nil {
			i.conns = map[net.Conn]struct{}{}
		}
		i.conns[conn] = struct{}{}
	}
	i.connsMu.Unlock()
	if closed {
		conn.Close()
		return false
	}
	return true
}

func (i *Inbound) untrack(conn net.Conn) {
	i.connsMu.Lock()
	delete(i.conns, conn)
	i.connsMu.Unlock()
}

// handoff gives conn up to the router, and reports false if Close has
// already taken it: one decision, so Close and the router never both own
// it.
func (i *Inbound) handoff(conn net.Conn) bool {
	i.connsMu.Lock()
	defer i.connsMu.Unlock()
	if _, ok := i.conns[conn]; !ok {
		return false
	}
	delete(i.conns, conn)
	return true
}

// NewConnection classifies conn and splices or serves it. A served stream
// goes to the router once its handshake is done, as a connection of this
// inbound with the listener's detour, which hands it to that inbound.
func (i *Inbound) NewConnection(ctx context.Context, conn net.Conn, metadata adapter.InboundContext, onClose N.CloseHandlerFunc) {
	if !i.track(conn) {
		closeWith(onClose, net.ErrClosed)
		return
	}
	defer i.untrack(conn)
	srv := i.srv.Load()
	if srv == nil || i.detour.Load() != detourOK {
		err := i.masq.Splice(conn, nil)
		conn.Close()
		i.logger.DebugContext(ctx, "glamour inbound: spliced ", metadata.Source, " with no stream server: ", err)
		closeWith(onClose, err)
		return
	}
	inner, err := srv.Accept(conn)
	if err != nil {
		// Accept has spliced or closed conn either way.
		i.logger.DebugContext(ctx, "glamour inbound: ", metadata.Source, ": ", err)
		closeWith(onClose, err)
		return
	}
	// A handshake with no deadline could wait forever.
	err = inner.SetDeadline(time.Now().Add(glamour.StreamPeerTimeout))
	if err == nil {
		// A failed handshake closes conn.
		err = inner.(interface{ Handshake() error }).Handshake()
	}
	if err == nil {
		err = inner.SetDeadline(time.Time{})
	}
	if err != nil {
		inner.Close()
		i.logger.DebugContext(ctx, "glamour inbound: handshake with ", metadata.Source, ": ", err)
		closeWith(onClose, err)
		return
	}
	metadata.Inbound = i.Tag()
	metadata.InboundType = i.Type()
	// The router clears the detour of a connection another inbound
	// injected here, so set it again, as sing-box's shadowtls does.
	metadata.InboundDetour = i.listener.ListenOptions().Detour //nolint:staticcheck
	if testBeforeHandoff != nil {
		testBeforeHandoff()
	}
	if !i.handoff(conn) {
		inner.Close()
		closeWith(onClose, net.ErrClosed)
		return
	}
	i.router.RouteConnectionEx(ctx, inner, metadata, onClose)
}

func closeWith(onClose N.CloseHandlerFunc, err error) {
	if onClose != nil {
		onClose(err)
	}
}
