package twiddle

import (
	"context"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing/common/bufio"
	N "github.com/sagernet/sing/common/network"
	"github.com/stretchr/testify/require"
	sdkotel "go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/getlantern/geo"

	"github.com/getlantern/lantern-box/tracker/metrics"
)

func ioByDirection(t *testing.T, reader *sdkmetric.ManualReader, name string) map[string]int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	out := map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != name {
				continue
			}
			for _, dp := range m.Data.(metricdata.Sum[int64]).DataPoints {
				d, _ := dp.Attributes.Value("network.io.direction")
				out[d.AsString()] += dp.Value
			}
		}
	}
	return out
}

// TestTrackersCountTmuxAsYamux: the metrics tracker counts the same bytes for
// the same payload whichever mux carried it, and a tmux datagram flow keeps
// its batch reads through the tracker's wrapper.
func TestTrackersCountTmuxAsYamux(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	prev := sdkotel.GetMeterProvider()
	sdkotel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	t.Cleanup(func() { sdkotel.SetMeterProvider(prev) })
	metrics.SetupMetricsManager(geo.NoLookup{}, "")
	tracker := metrics.NewTracker(context.Background())
	t.Cleanup(func() { _ = tracker.Close() })

	var batchable atomic.Int64
	router := &tmRouter{
		wrap: func(ctx context.Context, conn net.Conn, md adapter.InboundContext) net.Conn {
			return tracker.RoutedConnection(ctx, conn, md, nil, nil)
		},
		wrapPacket: func(ctx context.Context, conn N.PacketConn, md adapter.InboundContext) N.PacketConn {
			wrapped := tracker.RoutedPacketConnection(ctx, conn, md, nil, nil)
			if _, ok := conn.(*tmDgram); ok {
				if _, ok := bufio.CreatePacketBatchReadWaiter(wrapped); ok {
					batchable.Add(1)
				}
			}
			return wrapped
		},
	}
	e := startTmEgress(t, NewInbound2, router, false)
	const tcpBytes = 300 << 10
	// echoUDP moves 1+1200+4000 bytes connected and 2*5 unconnected.
	const udpBytes = 1 + 1200 + 4000 + 2*5
	var counted []map[string]int64
	for _, mux := range []string{"yamux", "tmux"} {
		before := ioByDirection(t, reader, "proxy.unidentified.io")
		ob := e.client(t, NewOutbound2, mux)
		echoTCP(t, ob, tcpBytes)
		echoUDP(t, ob)
		want := int64(tcpBytes + udpBytes)
		var got map[string]int64
		require.Eventually(t, func() bool {
			after := ioByDirection(t, reader, "proxy.unidentified.io")
			got = map[string]int64{"receive": after["receive"] - before["receive"], "transmit": after["transmit"] - before["transmit"]}
			return got["receive"] == want && got["transmit"] == want
		}, 5*time.Second, 10*time.Millisecond, "%s: counted %v, want %d each way", mux, got, want)
		counted = append(counted, got)
		require.NoError(t, ob.Close())
	}
	require.Equal(t, counted[0], counted[1])
	require.Equal(t, int64(2), batchable.Load(), "a tmux flow lost its batch reads behind the tracker")
}
