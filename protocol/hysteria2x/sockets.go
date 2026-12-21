package hysteria2x

import (
	"context"

	N "github.com/sagernet/sing/common/network"
)

type socketDialerKey struct{}

// ContextWithSocketDialer returns ctx carrying wrap. A hysteria2x outbound
// created with that context dials its UDP sockets through wrap's dialer,
// beneath its shaping, its pre_initial_junk and sing-quic's obfs, so the
// dialer sees each datagram as it goes on the wire. It is for glamour-eval,
// the evaluation harness, which counts and traces a run's datagrams and
// keeps the run to one flow; a client never sets it.
func ContextWithSocketDialer(ctx context.Context, wrap func(N.Dialer) N.Dialer) context.Context {
	return context.WithValue(ctx, socketDialerKey{}, wrap)
}

func socketDialer(ctx context.Context, d N.Dialer) N.Dialer {
	if wrap, ok := ctx.Value(socketDialerKey{}).(func(N.Dialer) N.Dialer); ok && wrap != nil {
		return wrap(d)
	}
	return d
}
