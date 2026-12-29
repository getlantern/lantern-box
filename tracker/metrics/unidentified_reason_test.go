package metrics

import (
	"context"
	"io"
	"net"
	"testing"

	"github.com/getlantern/geo"
	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing/common/buf"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkotel "go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/getlantern/lantern-box/tracker/clientcontext"
)

type taggedOutbound struct{ adapter.Outbound }

func (taggedOutbound) Tag() string { return "direct" }

type datagrams struct {
	N.PacketConn
	queue []string
}

func (c *datagrams) ReadPacket(b *buf.Buffer) (M.Socksaddr, error) {
	if len(c.queue) == 0 {
		return M.Socksaddr{}, io.EOF
	}
	_, err := b.WriteString(c.queue[0])
	c.queue = c.queue[1:]
	return M.Socksaddr{}, err
}

func TestUnidentifiedMetricsCarryReasonAndTransport(t *testing.T) {
	setup := func(t *testing.T) (*sdkmetric.ManualReader, *clientcontext.Manager, *MetricsTracker) {
		reader := sdkmetric.NewManualReader()
		sdkotel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
		SetupMetricsManager(geo.NoLookup{}, "test-track")
		tracker := NewTracker(context.Background())
		t.Cleanup(func() { tracker.Close() })
		any := clientcontext.MatchBounds{Inbound: []string{"any"}, Outbound: []string{"any"}}
		return reader, clientcontext.NewManager(any, log.StdLogger()), tracker
	}
	md := adapter.InboundContext{Inbound: "in"}

	t.Run("tcp", func(t *testing.T) {
		reader, manager, tracker := setup(t)
		client, server := net.Pipe()
		defer client.Close()
		defer server.Close()
		go client.Write([]byte("CLIENTINFO2 {}request"))

		conn := manager.RoutedConnection(context.Background(), server, md, nil, taggedOutbound{})
		conn = tracker.RoutedConnection(context.Background(), conn, md, nil, nil)
		_, err := io.ReadFull(conn, make([]byte, len("request")))
		require.NoError(t, err)

		var rm metricdata.ResourceMetrics
		require.NoError(t, reader.Collect(context.Background(), &rm))
		for _, name := range []string{"proxy.unidentified.connections", "proxy.unidentified.io"} {
			attrs := pointAttrs(t, rm, name)
			assert.Equal(t, "empty", attrs["proxy.unidentified.reason"], name)
			assert.Equal(t, "tcp", attrs["network.transport"], name)
		}
		assert.False(t, hasMetric(rm, "proxy.unidentified.late_frames"))
	})

	t.Run("udp with a late frame", func(t *testing.T) {
		reader, manager, tracker := setup(t)
		flow := &datagrams{queue: []string{"first", `CLIENTINFO2 {"DeviceID":"d"}`, "second"}}

		conn := manager.RoutedPacketConnection(context.Background(), flow, md, nil, taggedOutbound{})
		conn = tracker.RoutedPacketConnection(context.Background(), conn, md, nil, nil)
		for range 2 {
			b := buf.NewPacket()
			_, err := conn.ReadPacket(b)
			b.Release()
			require.NoError(t, err)
		}

		var rm metricdata.ResourceMetrics
		require.NoError(t, reader.Collect(context.Background(), &rm))
		for _, name := range []string{"proxy.unidentified.connections", "proxy.unidentified.io", "proxy.unidentified.late_frames"} {
			attrs := pointAttrs(t, rm, name)
			assert.Equal(t, "no_frame", attrs["proxy.unidentified.reason"], name)
			assert.Equal(t, "udp", attrs["network.transport"], name)
			assert.Equal(t, "test-track", attrs["track"], name)
		}
	})
}
