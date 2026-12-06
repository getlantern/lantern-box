//go:build with_quic

// Package hysteria2x is the stock sing-box hysteria2 outbound with Lantern's
// client-side QUIC-censorship evasions layered on top. It talks to an unmodified
// hysteria2 inbound. Evasions hook in through the dialer handed to sing-quic.
package hysteria2x

import (
	"context"
	"net"
	"os"
	"time"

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
	"github.com/getlantern/lantern-box/protocol/quicinitial"
)

func RegisterOutbound(registry *outbound.Registry) {
	outbound.Register(registry, constant.TypeHysteria2X, NewOutbound)
}

type Outbound struct {
	outbound.Adapter
	logger logger.ContextLogger
	client *hysteria2.Client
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
	if options.Realm != nil {
		return nil, E.New("hysteria2x does not support realm")
	}
	var salamanderPassword string
	var geckoPassword string
	var geckoMinPacketSize, geckoMaxPacketSize int
	if options.Obfs != nil {
		if options.Obfs.Password == "" {
			return nil, E.New("missing obfs password")
		}
		switch options.Obfs.Type {
		case hysteria2.ObfsTypeSalamander:
			salamanderPassword = options.Obfs.Password
		case hysteria2.ObfsTypeGecko:
			geckoPassword = options.Obfs.Password
			geckoMinPacketSize = options.Obfs.GeckoOptions.MinPacketSize
			geckoMaxPacketSize = options.Obfs.GeckoOptions.MaxPacketSize
		default:
			return nil, E.New("unknown obfs type: ", options.Obfs.Type)
		}
	}
	var outboundDialer N.Dialer
	outboundDialer, err = dialer.New(ctx, options.DialerOptions, options.ServerIsDomain())
	if err != nil {
		return nil, err
	}
	if junk := options.PreInitialJunk; junk != nil && junk.Count > 0 {
		spec := quicinitial.JunkSpec(*junk)
		if err := spec.Validate(); err != nil {
			return nil, E.Cause(err, "pre_initial_junk")
		}
		outboundDialer = &junkDialer{Dialer: outboundDialer, junk: spec}
	}
	// reframed is set once a layout is in place. The wrapper that applies it
	// keeps the socket's file descriptor from the QUIC stack, which then can't
	// set Don't Fragment on it, and without that a path MTU probe is fragmented
	// in transit and acknowledged, and the stack settles on packets too big
	// for the path. So path MTU discovery goes off with a layout, and packets
	// stay at initial_packet_size.
	reframed := false
	if layout := options.InitialLayout; layout != nil {
		if options.Obfs != nil {
			// sing-quic applies obfs above the dialer's socket, so the Initial
			// would reach the re-framer already scrambled and pass through as is.
			return nil, E.New("initial_layout has no effect with obfs")
		}
		// Layouts arrive in configuration that may be newer than this build. One
		// it can't apply must not cost the user the connection.
		if strategy, err := layout.Strategy(); err != nil {
			logger.Warn("ignoring initial_layout: ", err)
		} else {
			outboundDialer = &layoutDialer{Dialer: outboundDialer, rewriter: quicinitial.NewRewriter(strategy)}
			reframed = true
		}
	}
	networkList := options.Network.Build()
	client, err := hysteria2.NewClient(hysteria2.ClientOptions{
		Context:            ctx,
		Dialer:             outboundDialer,
		Logger:             logger,
		BrutalDebug:        options.BrutalDebug,
		ServerAddress:      options.ServerOptions.Build(),
		ServerPorts:        options.ServerPorts,
		HopInterval:        time.Duration(options.HopInterval),
		HopIntervalMax:     time.Duration(options.HopIntervalMax),
		SendBPS:            uint64(options.UpMbps * hysteria.MbpsToBps),
		ReceiveBPS:         uint64(options.DownMbps * hysteria.MbpsToBps),
		SalamanderPassword: salamanderPassword,
		GeckoPassword:      geckoPassword,
		GeckoMinPacketSize: geckoMinPacketSize,
		GeckoMaxPacketSize: geckoMaxPacketSize,
		Password:           options.Password,
		TLSConfig:          tlsConfig,
		QUICOptions: qtls.QUICOptions{
			IdleTimeout:             options.IdleTimeout.Build(),
			KeepAlivePeriod:         options.KeepAlivePeriod.Build(),
			StreamReceiveWindow:     options.StreamReceiveWindow.Value(),
			ConnectionReceiveWindow: options.ConnectionReceiveWindow.Value(),
			MaxConcurrentStreams:    options.MaxConcurrentStreams,
			InitialPacketSize:       options.InitialPacketSize,
			DisablePathMTUDiscovery: options.DisablePathMTUDiscovery || reframed,
		},
		UDPDisabled:  !common.Contains(networkList, N.NetworkUDP),
		BBRProfile:   options.BBRProfile,
		ChromeParrot: options.ChromeParrot,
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
	ctx, metadata := adapter.ExtendContext(ctx)
	metadata.Outbound = h.Tag()
	metadata.Destination = destination
	h.logger.InfoContext(ctx, "outbound packet connection to ", destination)
	return h.client.ListenPacket(ctx)
}

func (h *Outbound) InterfaceUpdated(ctx context.Context) {
	h.client.CloseWithError(E.New("network changed"))
}

func (h *Outbound) Close() error {
	return h.client.CloseWithError(os.ErrClosed)
}

// junkDialer writes random datagrams on every new UDP flow before handing the
// socket to QUIC, so the Initial is never the flow's first datagram. sing-quic
// dials a fresh socket per port hop, so each hop gets its own junk.
type junkDialer struct {
	N.Dialer
	junk quicinitial.JunkSpec
}

func (d *junkDialer) DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	conn, err := d.Dialer.DialContext(ctx, network, destination)
	if err != nil || N.NetworkName(network) != N.NetworkUDP {
		return conn, err
	}
	if err := d.junk.Write(conn); err != nil {
		conn.Close()
		return nil, E.Cause(err, "write pre-initial junk")
	}
	return conn, nil
}

// layoutDialer re-frames the QUIC Initial packets written to every UDP socket
// it dials. sing-quic dials a fresh socket per port hop and carries the same
// QUIC connection onto it, so the sockets share one re-framer: a handshake
// still under way at a hop keeps its keys and its packet numbering. The
// re-framer follows each connection separately, by its Initial keys.
type layoutDialer struct {
	N.Dialer
	rewriter *quicinitial.Rewriter
}

func (d *layoutDialer) DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	conn, err := d.Dialer.DialContext(ctx, network, destination)
	if err != nil || N.NetworkName(network) != N.NetworkUDP {
		return conn, err
	}
	// The wrapper hides the socket from the QUIC stack, which would otherwise
	// write to it directly and skip the re-framing, so the stack can't size the
	// socket's buffers. Do it here. It also can't use ECN, GSO or batched
	// reads on the socket, for the life of the connection.
	qtls.SetDesiredBufferSizes(conn)
	return quicinitial.Wrap(conn, d.rewriter), nil
}
