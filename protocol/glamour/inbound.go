package glamour

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"sync"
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

// Inbound is the server side of a spec's stream section (glamour DESIGN
// §18.6). Its glamour StreamServer, shared by all of its listeners and by
// every other glamour inbound on its state directory, is taken in Start
// and let go in Close.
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

	mu     sync.Mutex
	shared *sharedServer // nil until Start, and after Close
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
	}
	if i.id, err = newServerID(prog, key, options); err != nil {
		return nil, fmt.Errorf("glamour inbound %s: %w", tag, err)
	}
	i.cfg = glamour.StreamServerConfig{
		Env:        glamour.Env{Key: key},
		Masquerade: masq,
		// The registry and the lock must name the directory alike.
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

// Start takes the stream server for the inbound's state directory, made
// by the first inbound on it, then starts the listener. It fails when
// another inbound on the directory differs in spec, key or masquerade, or
// another directory serves the same key. A stream server that fails to
// start leaves the listener up, splicing every connection to the
// masquerade, and is retried every serverRetry.
func (i *Inbound) Start(stage adapter.StartStage) error {
	if stage != adapter.StartStateStart {
		return nil
	}
	if m := service.FromContext[adapter.InboundManager](i.ctx); m != nil {
		if err := i.checkDetour(m); err != nil {
			return err
		}
	}
	shared, err := acquireServer(i.id, i.Tag(), i.prog, i.cfg, i.logger)
	if err != nil {
		return err
	}
	i.mu.Lock()
	i.shared = shared
	i.mu.Unlock()
	if err := i.listener.Start(); err != nil {
		// sing-box may drop an inbound whose Start fails without closing it.
		i.mu.Lock()
		i.shared = nil
		i.mu.Unlock()
		return errors.Join(err, shared.release())
	}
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

// CheckDetours checks every glamour inbound's detour in m, as Start does,
// for a config check, which builds a box but doesn't start it.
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

// state returns the stream server, nil until it starts, and where to
// splice: the shared server's masquerade, so every inbound on its
// directory sends a peer to the same upstream, with the server or without.
func (i *Inbound) state() (*glamour.StreamServer, glamour.StreamMasquerade) {
	i.mu.Lock()
	shared := i.shared
	i.mu.Unlock()
	if shared == nil {
		return nil, i.masq
	}
	return shared.server(), shared.masquerade()
}

// Close stops the listener, then lets go of the stream server, which the
// last inbound on its state directory closes, releasing the directory for
// the next.
func (i *Inbound) Close() error {
	err := i.listener.Close()
	i.mu.Lock()
	shared := i.shared
	i.shared = nil
	i.mu.Unlock()
	if shared != nil {
		err = errors.Join(err, shared.release())
	}
	return err
}

// NewConnection classifies conn and splices or serves it. A served stream
// goes to the router once its handshake is done, as a connection of this
// inbound with the listener's detour, which hands it to that inbound.
func (i *Inbound) NewConnection(ctx context.Context, conn net.Conn, metadata adapter.InboundContext, onClose N.CloseHandlerFunc) {
	srv, masq := i.state()
	if srv == nil {
		err := masq.Splice(conn, nil)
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
