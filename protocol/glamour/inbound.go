package glamour

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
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
	// detourBad is set when the detour check, run after creation, fails:
	// every connection is then spliced.
	detourBad atomic.Bool

	// mu is held across Start and Close, so Close waits for a Start in
	// flight, and whichever holds the claim releases it exactly once.
	mu      sync.Mutex
	claimed bool
	closed  bool
	srv     *glamour.StreamServer // nil until NewStreamServer succeeds
	stop    chan struct{}         // stops the retry; set with the claim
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
		masq:    masq,
		id:      newServerID(key, options.StateDir),
	}
	i.cfg = glamour.StreamServerConfig{
		Env:        glamour.Env{Key: key},
		Masquerade: masq,
		// The claim and the lock name the directory alike.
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
	prog, err := compileSpec(options.Spec)
	if err != nil {
		return nil, nil, nil, err
	}
	if !prog.HasStream() {
		return nil, nil, nil, errors.New("spec has no stream section")
	}
	key, err := decodeKey(options.Key)
	if err != nil {
		return nil, nil, nil, err
	}
	if len(key) == 0 {
		return nil, nil, nil, errors.New("missing key: the spec's stream section needs one")
	}
	masq, err := newMasquerade(options.Masquerade)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("masquerade: %w", err)
	}
	return prog, key, masq, nil
}

func newMasquerade(o option.GlamourMasqueradeOptions) (glamour.StreamMasquerade, error) {
	switch o.Mode {
	case "", "dial":
		if o.Upstream != "" || o.Mark != 0 {
			return nil, errors.New(`upstream and mark are for mode "transparent"; "dial" takes upstreams`)
		}
		var seed []byte
		if o.Seed != "" {
			var err error
			if seed, err = base64.StdEncoding.DecodeString(o.Seed); err != nil {
				return nil, errors.New("seed is not valid base64")
			}
		}
		return glamour.NewDialMasquerade(glamour.DialMasqueradeConfig{Upstreams: o.Upstreams, Seed: seed})
	case "transparent":
		if len(o.Upstreams) > 0 || o.Seed != "" {
			return nil, errors.New(`upstreams and seed are for mode "dial"; "transparent" takes upstream and mark`)
		}
		return glamour.NewTransparentMasquerade(glamour.TransparentMasqueradeConfig{Upstream: o.Upstream, Mark: o.Mark})
	default:
		return nil, fmt.Errorf("unknown mode %q: want dial or transparent", o.Mode)
	}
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
		go i.retryServer(i.stop)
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
	srv, err := i.prog.NewStreamServer(i.cfg)
	if err != nil {
		i.logger.Error("glamour inbound ", i.Tag(), ": the stream server failed to start, so every connection goes to the masquerade: ", err)
		return false
	}
	i.srv = srv
	return true
}

func (i *Inbound) retryServer(stop chan struct{}) {
	t := time.NewTicker(serverRetry)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
		}
		i.mu.Lock()
		done := !i.claimed || i.srv != nil || i.startServerLocked()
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
	if i.srv != nil {
		err = i.srv.Close()
		i.srv = nil
	}
	unclaim(i.id, i)
	return err
}

// postStart checks the detour. During a box's start, the inbound manager
// answers at once, and a bad detour fails the start. An inbound created
// into a running box starts under the manager's lock, so the check can
// only finish after: then a bad detour is logged, and every connection
// spliced.
func (i *Inbound) postStart() error {
	m := service.FromContext[adapter.InboundManager](i.ctx)
	if m == nil {
		return nil
	}
	done := make(chan error, 1)
	go func() { done <- i.checkDetour(m) }()
	select {
	case err := <-done:
		return err
	case <-time.After(detourWait):
	}
	go func() {
		if err := <-done; err != nil {
			i.detourBad.Store(true)
			i.logger.Error(err, "; every connection goes to the masquerade")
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
// gives up the claim, waiting for a Start in flight.
func (i *Inbound) Close() error {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.closed = true
	return errors.Join(i.listener.Close(), i.releaseLocked())
}

// NewConnection classifies conn and splices or serves it. A served stream
// goes to the router once its handshake is done, as a connection of this
// inbound with the listener's detour, which hands it to that inbound.
func (i *Inbound) NewConnection(ctx context.Context, conn net.Conn, metadata adapter.InboundContext, onClose N.CloseHandlerFunc) {
	i.mu.Lock()
	srv := i.srv
	i.mu.Unlock()
	if srv == nil || i.detourBad.Load() {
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
	i.router.RouteConnectionEx(ctx, inner, metadata, onClose)
}

func closeWith(onClose N.CloseHandlerFunc, err error) {
	if onClose != nil {
		onClose(err)
	}
}
