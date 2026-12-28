//go:build with_quic

package hysteria2x_test

import (
	"context"
	"fmt"
	"net"
	"testing"
	"time"

	sbox "github.com/sagernet/sing-box"
	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/adapter/outbound"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common"
	"github.com/sagernet/sing/common/json"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/service"
	"github.com/stretchr/testify/require"

	box "github.com/getlantern/lantern-box"
	"github.com/getlantern/lantern-box/protocol/hysteria2x"
)

func hysteria2InboundConfig(port int, limits string) string {
	if limits != "" {
		limits = ", " + limits
	}
	return fmt.Sprintf(`{"type": "hysteria2", "tag": "in", "listen": "127.0.0.1", "listen_port": %d,
		"users": [{"password": "pw"}], "tls": {"enabled": true, "insecure": true}%s}`, port, limits)
}

// A config check takes the limits a track's server options carry, as they
// decode from JSON, and refuses the ones hysteria's own server refuses.
func TestCheckOptionsInboundLimits(t *testing.T) {
	for limits, want := range map[string]string{
		``: "",
		`"stream_receive_window": "256kb", "connection_receive_window": "640kb", "max_concurrent_streams": 1024, "idle_timeout": "30s"`: "",
		`"stream_receive_window": 16384, "connection_receive_window": 16384, "max_concurrent_streams": 8`:                               "",
		`"stream_receive_window": 0, "max_concurrent_streams": 0`:                                                                       "",
		`"stream_receive_window": 16383`:                                         "inbound in: stream_receive_window 16383: must be at least 16384",
		`"connection_receive_window": "8kb"`:                                     "inbound in: connection_receive_window 8192: must be at least 16384",
		`"stream_receive_window": "640kb", "connection_receive_window": "256kb"`: "inbound in: connection_receive_window 262144 is below stream_receive_window 655360",
		`"max_concurrent_streams": 7`:                                            "inbound in: max_concurrent_streams 7: must be at least 8",
		`"max_concurrent_streams": -1`:                                           "inbound in: max_concurrent_streams -1: must be at least 8",
		`"idle_timeout": "3s"`:                                                   "inbound in: idle_timeout 3s: must be between 4s and 2m0s",
		`"idle_timeout": "5m"`:                                                   "inbound in: idle_timeout 5m0s: must be between 4s and 2m0s",
	} {
		t.Run(limits, func(t *testing.T) {
			opts, err := json.UnmarshalExtendedContext[option.Options](box.BaseContext(),
				[]byte(`{"inbounds": [`+hysteria2InboundConfig(443, limits)+`]}`))
			require.NoError(t, err)
			err = hysteria2x.CheckOptions(opts)
			if want == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, want)
			}
		})
	}
}

// stallOutbound is a destination that never connects, so a flow routed to
// it is never read by the server and everything its client uploads stays
// in the server's QUIC receive buffers.
type stallOutbound struct {
	outbound.Adapter
	done <-chan struct{}
}

func (o *stallOutbound) DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	<-o.done
	return nil, net.ErrClosed
}

func (o *stallOutbound) ListenPacket(ctx context.Context, destination M.Socksaddr) (net.PacketConn, error) {
	return nil, net.ErrClosed
}

// upload writes to conn until the server's flow control stops it and
// returns the bytes that went out.
func upload(t *testing.T, conn net.Conn) int {
	t.Helper()
	chunk := make([]byte, 16<<10)
	var sent int
	for {
		require.NoError(t, conn.SetWriteDeadline(time.Now().Add(500*time.Millisecond)))
		n, err := conn.Write(chunk)
		sent += n
		if n == 0 {
			var ne net.Error
			require.ErrorAs(t, err, &ne)
			require.True(t, ne.Timeout(), "upload stopped with %v", err)
			return sent
		}
	}
}

// The limits in a hysteria2 inbound's options are what its clients get:
// one connection opens no more flows than max_concurrent_streams, and what
// it uploads to destinations that don't read stops at
// stream_receive_window for a flow and at connection_receive_window for
// all of them, which is what the server buffers for that connection.
func TestInboundLimitsBoundAConnection(t *testing.T) {
	const (
		streamWindow = 64 << 10
		connWindow   = 160 << 10
		maxStreams   = 8
	)
	probe, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	port := probe.LocalAddr().(*net.UDPAddr).Port
	probe.Close()

	ctx := box.BaseContext()
	done := make(chan struct{})
	registry, ok := common.Cast[*outbound.Registry](service.FromContext[adapter.OutboundRegistry](ctx))
	require.True(t, ok)
	outbound.Register[struct{}](registry, "stall",
		func(_ context.Context, _ adapter.Router, _ log.ContextLogger, tag string, _ struct{}) (adapter.Outbound, error) {
			return &stallOutbound{Adapter: outbound.NewAdapter("stall", tag, []string{N.NetworkTCP}, nil), done: done}, nil
		})
	opts, err := json.UnmarshalExtendedContext[option.Options](ctx, []byte(fmt.Sprintf(`{
		"log": {"level": "panic"},
		"inbounds": [%s],
		"outbounds": [{"type": "stall", "tag": "stall"},
			{"type": "hysteria2x", "tag": "hy", "server": "127.0.0.1", "server_port": %d, "password": "pw",
			"tls": {"enabled": true, "insecure": true}}],
		"route": {"final": "stall"}
	}`, hysteria2InboundConfig(port, fmt.Sprintf(
		`"stream_receive_window": %d, "connection_receive_window": %d, "max_concurrent_streams": %d`,
		streamWindow, connWindow, maxStreams)), port)))
	require.NoError(t, err)
	require.NoError(t, hysteria2x.CheckOptions(opts))
	b, err := sbox.New(sbox.Options{Context: ctx, Options: opts})
	require.NoError(t, err)
	require.NoError(t, b.Start())
	t.Cleanup(func() {
		close(done)
		b.Close()
	})
	client, ok := b.Outbound().Outbound("hy")
	require.True(t, ok)

	// The stream the client authenticated on counts until the server has
	// closed it, so the first attempts may find one stream fewer.
	var flows []net.Conn
	var dialErr error
	for range maxStreams + 2 {
		conn, err := client.DialContext(context.Background(), N.NetworkTCP, M.ParseSocksaddrHostPort("192.0.2.1", 80))
		if err != nil {
			dialErr = err
			continue
		}
		t.Cleanup(func() { conn.Close() })
		flows = append(flows, conn)
	}
	require.ErrorContains(t, dialErr, "too many open streams")
	require.LessOrEqual(t, len(flows), maxStreams)
	require.GreaterOrEqual(t, len(flows), maxStreams-1)

	// A flow's first write carries its request, with up to 512 bytes of
	// padding, and the client keeps one packet of data that the window has
	// no room for.
	const slack = 4 << 10
	first := upload(t, flows[0])
	require.InDelta(t, streamWindow, first, slack, "one flow uploads its stream window")
	total := first
	for _, conn := range flows[1:] {
		total += upload(t, conn)
	}
	// The connection's window also covers the authentication request, with
	// up to 2 KiB of padding, and each flow holds a packet back.
	require.InDelta(t, connWindow, total, slack+float64(len(flows))*1500, "all flows upload the connection window")
}
