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

// Inbound is the server side of a spec's stream section (glamour DESIGN
// §18.6). It owns one glamour StreamServer, shared by all of its listeners,
// made in Start and closed in Close.
type Inbound struct {
	inbound.Adapter
	ctx      context.Context
	logger   log.ContextLogger
	router   adapter.ConnectionRouterEx
	listener *listener.Listener
	prog     *glamour.Program
	masq     glamour.StreamMasquerade
	cfg      glamour.StreamServerConfig

	mu     sync.Mutex
	srv    *glamour.StreamServer // nil until NewStreamServer succeeds
	closed bool
	stop   chan struct{}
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
		stop:    make(chan struct{}),
	}
	i.cfg = glamour.StreamServerConfig{
		Env:        glamour.Env{Key: key},
		Masquerade: masq,
		StateDir:   options.StateDir,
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

// Start makes the stream server, then starts the listener. A stream server
// that fails to start leaves the listener up, splicing every connection to
// the masquerade, and is retried every serverRetry.
func (i *Inbound) Start(stage adapter.StartStage) error {
	if stage != adapter.StartStateStart {
		return nil
	}
	if !i.startServer() {
		go i.retryServer()
	}
	return i.listener.Start()
}

// startServer tries to make the stream server and reports whether one is
// running.
func (i *Inbound) startServer() bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.closed {
		return true
	}
	if i.srv != nil {
		return true
	}
	srv, err := i.prog.NewStreamServer(i.cfg)
	if err != nil {
		i.logger.Error("glamour inbound ", i.Tag(), ": the stream server failed to start, so every connection goes to the masquerade: ", err)
		return false
	}
	i.srv = srv
	return true
}

func (i *Inbound) retryServer() {
	t := time.NewTicker(serverRetry)
	defer t.Stop()
	for {
		select {
		case <-i.stop:
			return
		case <-t.C:
			if i.startServer() {
				return
			}
		}
	}
}

func (i *Inbound) server() *glamour.StreamServer {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.srv
}

// Close stops the listener, then closes the stream server, releasing its
// state directory for the next.
func (i *Inbound) Close() error {
	err := i.listener.Close()
	i.mu.Lock()
	if !i.closed {
		i.closed = true
		close(i.stop)
		if i.srv != nil {
			err = errors.Join(err, i.srv.Close())
		}
	}
	i.mu.Unlock()
	return err
}

// NewConnection classifies conn and splices or serves it. A served stream
// goes to the router once its handshake is done, as a connection of this
// inbound with the listener's detour, which hands it to that inbound.
func (i *Inbound) NewConnection(ctx context.Context, conn net.Conn, metadata adapter.InboundContext, onClose N.CloseHandlerFunc) {
	srv := i.server()
	if srv == nil {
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
