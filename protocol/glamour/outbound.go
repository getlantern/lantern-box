// Package glamour provides the glamour outbound: a TCP dialer that shapes,
// with a glamour spec's tls.client_hello rules, the ClientHello that the
// outbound dialing through it writes first. It is a detour: vless, trojan,
// anytls or any other outbound that honours `detour` dials its server
// through it, and its TLS stack's ClientHello goes out cut into the records
// and TCP writes the spec says, with every later byte untouched. A server
// that reads the ClientHello from its first record alone, as samizdat's
// does, takes `segment` but not `split`.
package glamour

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"

	"github.com/getlantern/glamour"
	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/adapter/outbound"
	"github.com/sagernet/sing-box/common/dialer"
	"github.com/sagernet/sing-box/log"
	sbOption "github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common/logger"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"

	"github.com/getlantern/lantern-box/constant"
	"github.com/getlantern/lantern-box/option"
)

// RegisterOutbound registers the glamour outbound with the given registry.
func RegisterOutbound(registry *outbound.Registry) {
	outbound.Register[option.GlamourOutboundOptions](registry, constant.TypeGlamour, NewOutbound)
}

// Outbound dials TCP and shapes the first flight with a glamour program.
type Outbound struct {
	outbound.Adapter
	logger logger.ContextLogger
	dialer N.Dialer
	prog   *glamour.Program
	// err is why the outbound can't shape: every dial returns it, so a bad
	// spec takes down only the outbounds that use this one, not the box.
	err error
}

// NewOutbound creates a glamour outbound. A spec that doesn't compile, or
// has no tls.client_hello rules, builds an outbound whose every dial fails
// with the reason, which is logged once here.
func NewOutbound(ctx context.Context, router adapter.Router, logger log.ContextLogger, tag string, options option.GlamourOutboundOptions) (adapter.Outbound, error) {
	// The outbound dialing through this one passes its server's domain on
	// unresolved, so this dialer resolves it.
	outboundDialer, err := dialer.New(ctx, options.DialerOptions, true)
	if err != nil {
		return nil, err
	}
	o := &Outbound{
		Adapter: outbound.NewAdapterWithDialerOptions(constant.TypeGlamour, tag, []string{N.NetworkTCP}, options.DialerOptions),
		logger:  logger,
		dialer:  outboundDialer,
	}
	o.prog, o.err = compile(options.Spec)
	if o.err != nil {
		logger.Error("glamour outbound ", tag, " is disabled: ", o.err)
	}
	return o, nil
}

func compile(spec string) (*glamour.Program, error) {
	if spec == "" {
		return nil, errors.New("missing spec")
	}
	prog, err := glamour.CompileJSON([]byte(spec), glamour.CompileOptions{})
	if err != nil {
		return nil, fmt.Errorf("compiling spec: %w", err)
	}
	if !prog.HasTLSRules() {
		return nil, errors.New("spec has no tls.client_hello rules")
	}
	return prog, nil
}

// CheckOptions compiles the spec of every glamour outbound in options and
// returns the first that fails. A box still starts with a bad spec, with
// that outbound disabled; a config check uses this to refuse it instead.
func CheckOptions(options sbOption.Options) error {
	for _, ob := range options.Outbounds {
		if ob.Type != constant.TypeGlamour {
			continue
		}
		o, ok := ob.Options.(*option.GlamourOutboundOptions)
		if !ok {
			continue
		}
		if _, err := compile(o.Spec); err != nil {
			return fmt.Errorf("outbound %s: %w", ob.Tag, err)
		}
	}
	return nil
}

// DialContext dials destination over TCP and returns the connection with
// the spec's tls.client_hello rules applied to what is written first.
func (o *Outbound) DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	if o.err != nil {
		return nil, fmt.Errorf("glamour outbound %s: %w", o.Tag(), o.err)
	}
	if N.NetworkName(network) != N.NetworkTCP {
		return nil, fmt.Errorf("glamour outbound %s: %s is unsupported", o.Tag(), network)
	}
	conn, err := o.dialer.DialContext(ctx, network, destination)
	if err != nil {
		return nil, err
	}
	shaped, err := o.prog.WrapStream(halfCloseable(conn), glamour.Env{})
	if err != nil {
		conn.Close()
		return nil, err
	}
	return shaped, nil
}

// halfCloseable gives WrapStream a conn with CloseWrite, which it then
// offers on the shaped conn. Whether conn can half-close is decided when
// CloseWrite is called, not here: a TCP Fast Open conn only reveals its
// socket after its first write.
func halfCloseable(conn net.Conn) net.Conn {
	return &halfCloseConn{conn}
}

// halfCloseConn half-closes the write side sing's relay would find beneath
// it, or returns errors.ErrUnsupported when there is none, so the relay
// falls back to closing. Its Upstream lets glamour find the socket for
// TCP_NODELAY; nothing above the shaped conn can see it.
type halfCloseConn struct{ net.Conn }

func (c *halfCloseConn) CloseWrite() error {
	w, _ := N.UnwrapCountWriter(c.Conn, nil)
	if wc, ok := N.UnwrapWriter(w).(N.WriteCloser); ok {
		return wc.CloseWrite()
	}
	return errors.ErrUnsupported
}

func (c *halfCloseConn) Upstream() any { return c.Conn }

// ListenPacket is not supported: the outbound shapes TLS over TCP.
func (o *Outbound) ListenPacket(context.Context, M.Socksaddr) (net.PacketConn, error) {
	return nil, os.ErrInvalid
}
