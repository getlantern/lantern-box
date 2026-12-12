// Package uotrouter wraps sing-box's UDP-over-TCP router so that route rules
// see the real destination of a UoT session rather than its magic address.
package uotrouter

import (
	"context"
	"net"

	"github.com/sagernet/sing-box/adapter"
	boxuot "github.com/sagernet/sing-box/common/uot"
	E "github.com/sagernet/sing/common/exceptions"
	"github.com/sagernet/sing/common/logger"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/common/uot"
)

// New returns a router that unwraps UoT connections before handing them to
// router. sing-box's uot.Router records the magic address in metadata.Domain
// after unwrapping, and domain rules prefer Domain over Destination.Fqdn, so
// without this every domain/domain_suffix rule would match the magic address
// instead of the host the client actually asked for.
//
// A UoT v2 stream becomes a serverConn rather than sing's uot.Conn: the same
// framing, read and written in batches.
func New(router adapter.ConnectionRouterEx, logger logger.ContextLogger) adapter.ConnectionRouterEx {
	next := realDomainRouter{router}
	return &batchRouter{ConnectionRouterEx: boxuot.NewRouter(next, logger), next: next, logger: logger}
}

// batchRouter unwraps UoT v2 streams itself, leaving the rest, legacy UoT
// included, to sing-box's UoT router.
type batchRouter struct {
	adapter.ConnectionRouterEx
	next   adapter.ConnectionRouterEx
	logger logger.ContextLogger
}

func (r *batchRouter) RouteConnection(ctx context.Context, conn net.Conn, metadata adapter.InboundContext) error {
	if metadata.Destination.Fqdn != uot.MagicAddress {
		return r.ConnectionRouterEx.RouteConnection(ctx, conn, metadata)
	}
	pc, err := r.accept(ctx, conn, &metadata)
	if err != nil {
		return E.Cause(err, "read UoT request")
	}
	return r.next.RoutePacketConnection(ctx, pc, metadata)
}

func (r *batchRouter) RouteConnectionEx(ctx context.Context, conn net.Conn, metadata adapter.InboundContext, onClose N.CloseHandlerFunc) {
	if metadata.Destination.Fqdn != uot.MagicAddress {
		r.ConnectionRouterEx.RouteConnectionEx(ctx, conn, metadata, onClose)
		return
	}
	pc, err := r.accept(ctx, conn, &metadata)
	if err != nil {
		err = E.Cause(err, "UoT read request")
		r.logger.ErrorContext(ctx, "process connection from ", metadata.Source, ": ", err)
		_ = N.CloseOnHandshakeFailure(conn, onClose, err)
		return
	}
	r.next.RoutePacketConnectionEx(ctx, pc, metadata, onClose)
}

// accept reads a UoT request from conn and points metadata at its
// destination, as sing-box's UoT router does, with Domain left empty as
// realDomainRouter leaves it.
func (r *batchRouter) accept(ctx context.Context, conn net.Conn, metadata *adapter.InboundContext) (N.PacketConn, error) {
	request, err := uot.ReadRequest(conn)
	if err != nil {
		return nil, err
	}
	if request.IsConnect {
		r.logger.InfoContext(ctx, "inbound UoT connect connection to ", request.Destination)
	} else {
		r.logger.InfoContext(ctx, "inbound UoT connection to ", request.Destination)
	}
	metadata.Domain = ""
	metadata.Destination = request.Destination
	return newServerConn(conn, *request), nil
}

type realDomainRouter struct {
	adapter.ConnectionRouterEx
}

func (r realDomainRouter) RoutePacketConnection(ctx context.Context, conn N.PacketConn, metadata adapter.InboundContext) error {
	clearMagicDomain(&metadata)
	return r.ConnectionRouterEx.RoutePacketConnection(ctx, conn, metadata)
}

func (r realDomainRouter) RoutePacketConnectionEx(ctx context.Context, conn N.PacketConn, metadata adapter.InboundContext, onClose N.CloseHandlerFunc) {
	clearMagicDomain(&metadata)
	r.ConnectionRouterEx.RoutePacketConnectionEx(ctx, conn, metadata, onClose)
}

// clearMagicDomain leaves Domain empty so that rules fall back to
// Destination.Fqdn and sniffing or reverse DNS mapping can fill it in, exactly
// as for a UDP flow that arrived without UoT.
func clearMagicDomain(metadata *adapter.InboundContext) {
	if metadata.Domain == uot.MagicAddress || metadata.Domain == uot.LegacyMagicAddress {
		metadata.Domain = ""
	}
}
