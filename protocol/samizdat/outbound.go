package samizdat

import (
	"context"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net"
	"os"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/adapter/outbound"
	"github.com/sagernet/sing-box/common/dialer"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing/common"
	"github.com/sagernet/sing/common/logger"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/common/uot"

	"github.com/getlantern/lantern-box/constant"
	L "github.com/getlantern/lantern-box/log"
	"github.com/getlantern/lantern-box/option"

	samizdat "github.com/getlantern/samizdat"
)

// RegisterOutbound registers the Samizdat outbound adapter with the given registry.
func RegisterOutbound(registry *outbound.Registry) {
	outbound.Register[option.SamizdatOutboundOptions](registry, constant.TypeSamizdat, NewOutbound)
}

// Outbound represents a Samizdat outbound adapter.
type Outbound struct {
	outbound.Adapter
	logger    logger.ContextLogger
	client    *samizdat.Client
	uotClient *uot.Client
}

// samizdatDialer adapts a samizdat.Client to the N.Dialer interface for uot.Client.
type samizdatDialer struct {
	client *samizdat.Client
}

func (d *samizdatDialer) DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	conn, err := d.client.DialContext(ctx, network, destination.String())
	if err != nil {
		return nil, err
	}
	return &wrapConn{Conn: conn}, nil
}

func (d *samizdatDialer) ListenPacket(ctx context.Context, destination M.Socksaddr) (net.PacketConn, error) {
	return nil, os.ErrInvalid
}

// lowMemoryReceiveBufferPerConn is the receive window of each samizdat
// connection in low-memory builds. A burst of new tunnels can fill a
// connection's window before anything reads them, and the iOS network
// extension is killed at its memory cap. It limits one connection's downloads
// to 4 MiB per round trip, about 110 Mbit/s at 300 ms. It must hold several
// per-tunnel windows: a tunnel whose reader stops keeps its window full, and
// with samizdat's default 512 KiB per tunnel, 8 of them leave every other
// tunnel on the connection only HTTP/2's initial 64 KiB. Per-tunnel windows
// keep that default, which sets a single download's speed on long paths.
const lowMemoryReceiveBufferPerConn = 4 << 20

// maxReceiveBufferPerConn returns the connection receive window for
// samizdat.ClientConfig, where 0 selects samizdat's default.
func maxReceiveBufferPerConn() int {
	if common.LowMemory {
		return lowMemoryReceiveBufferPerConn
	}
	return 0
}

// NewOutbound creates a new Samizdat outbound adapter.
func NewOutbound(
	ctx context.Context,
	router adapter.Router,
	logger log.ContextLogger,
	tag string,
	options option.SamizdatOutboundOptions,
) (adapter.Outbound, error) {
	// Decode hex public key
	pubKey, err := hex.DecodeString(options.PublicKey)
	if err != nil || len(pubKey) != 32 {
		return nil, fmt.Errorf("public_key must be 64 hex characters (32 bytes), got len=%d hex_err=%v decoded_len=%d",
			len(options.PublicKey), err, len(pubKey))
	}

	// Decode hex short ID
	shortIDBytes, err := hex.DecodeString(options.ShortID)
	if err != nil || len(shortIDBytes) != 8 {
		return nil, fmt.Errorf("short_id must be 16 hex characters (8 bytes)")
	}
	var shortID [8]byte
	copy(shortID[:], shortIDBytes)

	var certPin []byte
	if options.CertSPKISHA256 != "" {
		certPin, err = hex.DecodeString(options.CertSPKISHA256)
		if err != nil || len(certPin) != 32 {
			return nil, fmt.Errorf("cert_spki_sha256 must be 64 hex characters (32 bytes)")
		}
	}

	// Build server address
	serverAddr := options.ServerOptions.Build().String()

	// Build sing-box dialer to honor DialerOptions (bind_interface, routing, detour, etc.)
	outboundDialer, err := dialer.New(ctx, options.DialerOptions, options.ServerIsDomain())
	if err != nil {
		return nil, fmt.Errorf("creating dialer: %w", err)
	}

	// Parse timeouts
	var idleTimeout time.Duration
	if options.IdleTimeout != "" {
		idleTimeout, err = time.ParseDuration(options.IdleTimeout)
		if err != nil {
			return nil, fmt.Errorf("parsing idle_timeout: %w", err)
		}
	}

	var connectTimeout time.Duration
	if options.ConnectTimeout != "" {
		connectTimeout, err = time.ParseDuration(options.ConnectTimeout)
		if err != nil {
			return nil, fmt.Errorf("parsing connect_timeout: %w", err)
		}
	}

	config := samizdat.ClientConfig{
		ServerAddr:              serverAddr,
		ServerName:              options.ServerName,
		PublicKey:               pubKey,
		ShortID:                 shortID,
		Fingerprint:             options.Fingerprint,
		TCPFragmentation:        !options.DisableTCPFragmentation,
		RecordFragmentation:     !options.DisableRecordFragmentation,
		DisableShaping:          options.DisableShaping,
		LegacyAuth:              options.LegacyAuth,
		ServerCertSPKISHA256:    certPin,
		MaxStreamsPerConn:       options.MaxStreamsPerConn,
		MaxReceiveBufferPerConn: maxReceiveBufferPerConn(),
		IdleTimeout:             idleTimeout,
		ConnectTimeout:          connectTimeout,
		Logger:                  slog.New(L.NewLogHandler(logger)),
		Dialer: func(ctx context.Context, network, address string) (net.Conn, error) {
			return outboundDialer.DialContext(ctx, network, M.ParseSocksaddr(address))
		},
	}

	client, err := samizdat.NewClient(config)
	if err != nil {
		return nil, fmt.Errorf("creating samizdat client: %w", err)
	}

	o := &Outbound{
		Adapter: outbound.NewAdapterWithDialerOptions(
			constant.TypeSamizdat,
			tag,
			[]string{N.NetworkTCP, N.NetworkUDP},
			options.DialerOptions,
		),
		logger: logger,
		client: client,
	}

	o.uotClient = &uot.Client{
		Dialer:  &samizdatDialer{client: client},
		Version: uot.Version,
	}

	return o, nil
}

// DialContext dials a connection to the destination through the Samizdat proxy.
func (o *Outbound) DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	ctx, metadata := adapter.ExtendContext(ctx)
	metadata.Outbound = o.Tag()
	metadata.Destination = destination

	switch N.NetworkName(network) {
	case N.NetworkTCP:
		o.logger.InfoContext(ctx, "outbound connection to ", destination)
		conn, err := o.client.DialContext(ctx, network, destination.String())
		if err != nil {
			return nil, err
		}
		return &wrapConn{Conn: conn}, nil
	case N.NetworkUDP:
		o.logger.InfoContext(ctx, "outbound UoT packet connection to ", destination)
		return o.uotClient.DialContext(ctx, network, destination)
	}
	return nil, fmt.Errorf("unsupported network: %s", network)
}

// ListenPacket creates a UoT packet connection through the Samizdat proxy.
func (o *Outbound) ListenPacket(ctx context.Context, destination M.Socksaddr) (net.PacketConn, error) {
	ctx, metadata := adapter.ExtendContext(ctx)
	metadata.Outbound = o.Tag()
	metadata.Destination = destination
	o.logger.InfoContext(ctx, "outbound UoT packet connection to ", destination)
	return o.uotClient.ListenPacket(ctx, destination)
}

// Close shuts down the Samizdat client.
func (o *Outbound) Close() error {
	if o.client != nil {
		return o.client.Close()
	}
	return nil
}
