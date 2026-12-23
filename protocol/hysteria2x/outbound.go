//go:build with_quic

// Package hysteria2x is the stock sing-box hysteria2 outbound with Lantern's
// client-side QUIC-censorship evasions layered on top. It talks to an unmodified
// hysteria2 inbound. Evasions hook in through the dialer handed to sing-quic.
// With shaping, each UDP socket it dials is wrapped in the spec's
// glamour.Conn, under sing-quic's own obfs, so the stack on the wire is QUIC,
// then sing-quic's obfs if any, then glamour, then UDP (glamour DESIGN §2,
// §8.1).
package hysteria2x

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"time"

	"github.com/getlantern/glamour"
	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/adapter/outbound"
	"github.com/sagernet/sing-box/common/dialer"
	"github.com/sagernet/sing-box/common/tls"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/log"
	qtls "github.com/sagernet/sing-quic"
	"github.com/sagernet/sing-quic/hysteria"
	"github.com/sagernet/sing-quic/hysteria2"
	"github.com/sagernet/sing/common"
	"github.com/sagernet/sing/common/bufio"
	E "github.com/sagernet/sing/common/exceptions"
	"github.com/sagernet/sing/common/logger"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"

	"github.com/getlantern/lantern-box/constant"
	"github.com/getlantern/lantern-box/option"
	"github.com/getlantern/lantern-box/protocol/internal/quicjunk"
)

func RegisterOutbound(registry *outbound.Registry) {
	outbound.Register(registry, constant.TypeHysteria2X, NewOutbound)
}

type Outbound struct {
	outbound.Adapter
	logger logger.ContextLogger
	client *hysteria2.Client
	// err is why the outbound can't shape as its options ask: every dial
	// returns it, so a bad spec takes down only this outbound, not the box,
	// and the outbound never dials unshaped.
	err error
}

func NewOutbound(ctx context.Context, router adapter.Router, logger log.ContextLogger, tag string, options option.Hysteria2XOutboundOptions) (adapter.Outbound, error) {
	options.UDPFragmentDefault = true
	if options.TLS == nil || !options.TLS.Enabled {
		return nil, C.ErrTLSRequired
	}
	tlsConfig, err := tls.NewClient(ctx, logger, options.Server, common.PtrValueOrDefault(options.TLS))
	if err != nil {
		return nil, err
	}
	var salamanderPassword string
	if options.Obfs != nil {
		if options.Obfs.Password == "" {
			return nil, E.New("missing obfs password")
		}
		switch options.Obfs.Type {
		case hysteria2.ObfsTypeSalamander:
			salamanderPassword = options.Obfs.Password
		default:
			return nil, E.New("unknown obfs type: ", options.Obfs.Type)
		}
	}
	networkList := options.Network.Build()
	shape, err := compileShaping(options)
	if err != nil {
		logger.Error("hysteria2x outbound ", tag, " is disabled: ", err)
		return &Outbound{
			Adapter: outbound.NewAdapterWithDialerOptions(constant.TypeHysteria2X, tag, networkList, options.DialerOptions),
			logger:  logger,
			err:     err,
		}, nil
	}
	var outboundDialer N.Dialer
	outboundDialer, err = dialer.New(ctx, options.DialerOptions, options.ServerIsDomain())
	if err != nil {
		return nil, err
	}
	outboundDialer = socketDialer(ctx, outboundDialer)
	if options.PreInitialJunk {
		outboundDialer = &junkDialer{Dialer: outboundDialer}
	}
	var quicOptions qtls.QUICOptions
	if shape.prog != nil {
		outboundDialer = &shapingDialer{Dialer: outboundDialer, shaping: shape}
		quicOptions = shape.quicOptions()
	}
	client, err := hysteria2.NewClient(hysteria2.ClientOptions{
		Context:            ctx,
		Dialer:             outboundDialer,
		Logger:             logger,
		BrutalDebug:        options.BrutalDebug,
		ServerAddress:      options.ServerOptions.Build(),
		ServerPorts:        options.ServerPorts,
		HopInterval:        time.Duration(options.HopInterval),
		SendBPS:            uint64(options.UpMbps * hysteria.MbpsToBps),
		ReceiveBPS:         uint64(options.DownMbps * hysteria.MbpsToBps),
		SalamanderPassword: salamanderPassword,
		Password:           options.Password,
		TLSConfig:          tlsConfig,
		QUICOptions:        quicOptions,
		UDPDisabled:        !common.Contains(networkList, N.NetworkUDP),
	})
	if err != nil {
		return nil, err
	}
	return &Outbound{
		Adapter: outbound.NewAdapterWithDialerOptions(constant.TypeHysteria2X, tag, networkList, options.DialerOptions),
		logger:  logger,
		client:  client,
	}, nil
}

func (h *Outbound) DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	if h.err != nil {
		return nil, fmt.Errorf("hysteria2x outbound %s: %w", h.Tag(), h.err)
	}
	ctx, metadata := adapter.ExtendContext(ctx)
	metadata.Outbound = h.Tag()
	metadata.Destination = destination
	switch N.NetworkName(network) {
	case N.NetworkTCP:
		h.logger.InfoContext(ctx, "outbound connection to ", destination)
		return h.client.DialConn(ctx, destination)
	case N.NetworkUDP:
		conn, err := h.ListenPacket(ctx, destination)
		if err != nil {
			return nil, err
		}
		return bufio.NewBindPacketConn(conn, destination), nil
	default:
		return nil, E.New("unsupported network: ", network)
	}
}

func (h *Outbound) ListenPacket(ctx context.Context, destination M.Socksaddr) (net.PacketConn, error) {
	if h.err != nil {
		return nil, fmt.Errorf("hysteria2x outbound %s: %w", h.Tag(), h.err)
	}
	ctx, metadata := adapter.ExtendContext(ctx)
	metadata.Outbound = h.Tag()
	metadata.Destination = destination
	h.logger.InfoContext(ctx, "outbound packet connection to ", destination)
	return h.client.ListenPacket(ctx)
}

func (h *Outbound) InterfaceUpdated(ctx context.Context) {
	if h.client != nil {
		h.client.CloseWithError(E.New("network changed"))
	}
}

func (h *Outbound) Close() error {
	if h.client == nil {
		return nil
	}
	return h.client.CloseWithError(os.ErrClosed)
}

// quicOptions are the QUIC options the program needs (glamour DESIGN §6).
// The initial packet size leaves room for what the spec adds to an Initial,
// and, unless the spec sets the size itself, for the outbound's own obfs,
// which glamour doesn't see, so the datagram still fits 1232 bytes.
// Path MTU discovery stays off: a glamour.Conn hides its socket from
// quic-go on purpose, and quic-go then assumes Don't Fragment is set, which
// for a spec without framing it isn't, so probes would be fragmented,
// look successful and grow packets past what the path carries.
func (s shaping) quicOptions() qtls.QUICOptions {
	t := s.prog.Transport(false)
	size := t.InitialPacketSize
	if !s.explicitSize {
		size = max(size-s.obfsOverhead, 1200)
	}
	return qtls.QUICOptions{
		InitialPacketSize:       size,
		DisablePathMTUDiscovery: t.DisablePathMTUDiscovery,
	}
}

// shapingDialer wraps every UDP socket it dials in the program's
// glamour.Conn before handing it to sing-quic, so each QUIC datagram is
// shaped on its way out. sing-quic dials a fresh socket per port hop, so
// each hop is a new flow, with its own flow_start preludes.
type shapingDialer struct {
	N.Dialer
	shaping
}

func (d *shapingDialer) DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	if N.NetworkName(network) != N.NetworkUDP {
		return nil, fmt.Errorf("hysteria2x shaping: %s is unsupported", network)
	}
	conn, err := d.Dialer.DialContext(ctx, network, destination)
	if err != nil {
		return nil, err
	}
	// quic-go sizes the socket's buffers when it can see the socket, and
	// sing-quic does when it wraps it in its obfs; a glamour.Conn hides it
	// from both, so it is sized here, for the first socket and each hop.
	qtls.SetDesiredBufferSizes(conn)
	shaped, err := d.prog.WrapConn(conn, glamour.Env{Key: d.key, Role: glamour.RoleClient})
	if err != nil {
		conn.Close()
		return nil, E.Cause(err, "glamour")
	}
	return shaped, nil
}

// ListenPacket is refused: an unconnected socket would skip the shaping.
func (d *shapingDialer) ListenPacket(ctx context.Context, destination M.Socksaddr) (net.PacketConn, error) {
	return nil, errors.New("hysteria2x shaping: unconnected UDP is unsupported")
}

// junkDialer writes one random datagram on every new UDP flow before handing
// the socket to QUIC, so the Initial is never the flow's first datagram.
// sing-quic dials a fresh socket per port hop, so each hop gets its own junk.
type junkDialer struct {
	N.Dialer
}

func (d *junkDialer) DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	conn, err := d.Dialer.DialContext(ctx, network, destination)
	if err != nil || N.NetworkName(network) != N.NetworkUDP {
		return conn, err
	}
	if err := quicjunk.Write(conn); err != nil {
		conn.Close()
		return nil, E.Cause(err, "write pre-initial junk")
	}
	return conn, nil
}
