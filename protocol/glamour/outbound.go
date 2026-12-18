// Package glamour provides the glamour outbound: a TCP dialer that shapes,
// with a glamour spec's tls.client_hello rules, the ClientHello that the
// outbound dialing through it writes first. It is a detour: vless, trojan,
// anytls or any other outbound that honours `detour` dials its server
// through it, and its TLS stack's ClientHello goes out cut into the records
// and TCP writes the spec says, with every later byte untouched. A server
// that reads the ClientHello from its first record alone, as samizdat's
// before getlantern/samizdat#52 and twiddle's before getlantern/twiddle#14
// did, takes `segment` but not `split`.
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

// NewOutbound creates a glamour outbound. Options validate refuses, such
// as a spec that doesn't compile, build an outbound whose every dial fails
// with the reason, which is logged once here. Dial fields sing-box itself
// rejects fail the box, as they do for any outbound.
func NewOutbound(ctx context.Context, router adapter.Router, logger log.ContextLogger, tag string, options option.GlamourOutboundOptions) (adapter.Outbound, error) {
	o := &Outbound{
		// No dependencies: validate refuses a detour, the only one dial
		// fields would add, so a bad one can't stop the box either.
		Adapter: outbound.NewAdapter(constant.TypeGlamour, tag, []string{N.NetworkTCP}, nil),
		logger:  logger,
	}
	if o.prog, o.err = validate(options); o.err != nil {
		logger.Error("glamour outbound ", tag, " is disabled: ", o.err)
		return o, nil
	}
	// The outbound dialing through this one passes its server's domain on
	// unresolved, so this dialer resolves it.
	d, err := dialer.New(ctx, options.DialerOptions, true)
	if err != nil {
		return nil, err
	}
	o.dialer = d
	return o, nil
}

// validate compiles options' spec and refuses what the outbound can't do.
func validate(options option.GlamourOutboundOptions) (*glamour.Program, error) {
	// A TCP Fast Open conn sends the first write in the SYN and hides its
	// socket until then, so the outbound couldn't set TCP_NODELAY on it or
	// tell whether it can half-close.
	if options.TCPFastOpen {
		return nil, errors.New("tcp_fast_open is unsupported: its conn hides the socket the outbound shapes on")
	}
	// The outbound shapes what the network sees, so it dials the network
	// itself; through a detour, its writes would be another outbound's
	// payload, perhaps on a TCP Fast Open conn.
	if options.Detour != "" {
		return nil, errors.New("detour is unsupported: the glamour outbound dials the network itself")
	}
	spec := options.Spec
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

// CheckOptions validates every glamour outbound in options and returns the
// first that fails. A box still starts with a bad one, with that outbound
// disabled; a config check uses this to refuse it instead.
func CheckOptions(options sbOption.Options) error {
	for _, ob := range options.Outbounds {
		if ob.Type != constant.TypeGlamour {
			continue
		}
		o, ok := ob.Options.(*option.GlamourOutboundOptions)
		if !ok {
			continue
		}
		if _, err := validate(*o); err != nil {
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
	ctx, metadata := adapter.ExtendContext(ctx)
	metadata.Outbound = o.Tag()
	metadata.Destination = destination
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

// halfCloseable gives WrapStream a conn with CloseWrite exactly when sing's
// relay would find one beneath conn, unwrapping a write counter first as
// the relay does. The shaped conn offers CloseWrite on the same terms:
// sing-box's relay closes only the destination when the method is missing,
// but both ends when it fails. (A TCP Fast Open conn would reveal its
// socket only after its first write; validate refuses tcp_fast_open, and a
// detour, through which one could arrive.)
func halfCloseable(conn net.Conn) net.Conn {
	if _, ok := writeCloser(conn); ok {
		return &halfCloseConn{conn}
	}
	return conn
}

func writeCloser(conn net.Conn) (N.WriteCloser, bool) {
	w, _ := N.UnwrapCountWriter(conn, nil)
	wc, ok := N.UnwrapWriter(w).(N.WriteCloser)
	return wc, ok
}

// halfCloseConn half-closes the write side sing's relay would find beneath
// it. Its Upstream lets glamour find the socket for TCP_NODELAY; nothing
// above the shaped conn can see it.
type halfCloseConn struct{ net.Conn }

func (c *halfCloseConn) CloseWrite() error {
	if wc, ok := writeCloser(c.Conn); ok {
		return wc.CloseWrite()
	}
	return errors.ErrUnsupported
}

func (c *halfCloseConn) Upstream() any { return c.Conn }

// ListenPacket is not supported: the outbound shapes TLS over TCP.
func (o *Outbound) ListenPacket(context.Context, M.Socksaddr) (net.PacketConn, error) {
	return nil, os.ErrInvalid
}
