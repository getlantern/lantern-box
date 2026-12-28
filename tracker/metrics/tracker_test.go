package metrics

import (
	"bytes"
	"context"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	sdkotel "go.opentelemetry.io/otel"

	"github.com/getlantern/geo"
	semconv "github.com/getlantern/semconv"
	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing/common/bufio"
	N "github.com/sagernet/sing/common/network"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/getlantern/lantern-box/tracker/clientcontext"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// infoConn stages a ClientInfo on a connection so clientcontext.InfoFromConn
// resolves it, standing in for a Manager-wrapped conn.
type infoConn struct {
	net.Conn
	info clientcontext.ClientInfo
}

func (c infoConn) ClientInfo() (clientcontext.ClientInfo, bool) { return c.info, true }

// infoPacketConn is the packet-conn counterpart of infoConn.
type infoPacketConn struct {
	N.PacketConn
	info clientcontext.ClientInfo
}

func (c infoPacketConn) ClientInfo() (clientcontext.ClientInfo, bool) { return c.info, true }

// testInfo is the client info staged on connections that tests expect tracked.
var testInfo = clientcontext.ClientInfo{DeviceID: "test-device", Platform: "linux"}

func TestTracker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reader := metric.NewManualReader()
		provider := metric.NewMeterProvider(metric.WithReader(reader))
		sdkotel.SetMeterProvider(provider)

		SetupMetricsManager(geo.NoLookup{}, "")

		ctx := context.Background()
		metricsTracker := NewTracker(ctx)
		defer metricsTracker.Close()

		client, server := net.Pipe()
		defer client.Close()
		defer server.Close()

		serverTracked := metricsTracker.RoutedConnection(ctx, infoConn{Conn: server, info: testInfo}, adapter.InboundContext{}, nil, nil)

		clientSentMessage := []byte("A client sent a short request...")
		serverReceive := 0
		go func() {
			buf := make([]byte, len(clientSentMessage))
			var err error
			serverReceive, err = serverTracked.Read(buf)
			assert.NoError(t, err)
		}()

		_, err := client.Write(clientSentMessage)
		assert.NoError(t, err)

		serverSentMessage := []byte("...and the server sent a short response.")
		go func() {
			buf := make([]byte, len(serverSentMessage))
			_, err := client.Read(buf)
			assert.NoError(t, err)
		}()

		serverTransmit, err := serverTracked.Write(serverSentMessage)
		assert.NoError(t, err)

		time.Sleep(2 * flushInterval) // let the flush loop add the counts
		synctest.Wait()

		var rm metricdata.ResourceMetrics
		reader.Collect(ctx, &rm)

		ioCounter := extractCountersByAttribute(rm, "proxy.io")
		results := map[string]int64{}
		for k, v := range ioCounter {
			if strings.Contains(k, "direction=transmit") {
				results["transmit"] += v
			} else if strings.Contains(k, "direction=receive") {
				results["receive"] += v
			}
		}
		assert.Equal(t, int64(serverTransmit), results["transmit"], "transmit bytes did not match")
		assert.Equal(t, int64(serverReceive), results["receive"], "receive bytes did not match")
	})
}

func TestTrackerWithClientInfo(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reader := metric.NewManualReader()
		provider := metric.NewMeterProvider(metric.WithReader(reader))
		sdkotel.SetMeterProvider(provider)

		SetupMetricsManager(geo.NoLookup{}, "")

		info := clientcontext.ClientInfo{
			DeviceID: "dev-42",
			Platform: "android",
			IsPro:    true,
			Version:  "7.0",
		}
		tracker := NewTracker(context.Background())
		defer tracker.Close()

		client, server := net.Pipe()
		defer client.Close()
		defer server.Close()

		tracked := tracker.RoutedConnection(
			context.Background(), infoConn{Conn: server, info: info}, adapter.InboundContext{}, nil, nil,
		)

		// Exchange some bytes so proxy.io fires.
		go func() {
			buf := make([]byte, 16)
			_, _ = tracked.Read(buf)
		}()
		_, _ = client.Write([]byte("hello"))
		synctest.Wait()

		// Close triggers Leave → duration + conns-1.
		tracked.Close()
		synctest.Wait()

		var rm metricdata.ResourceMetrics
		reader.Collect(context.Background(), &rm)

		// All metrics carry low-cardinality client attrs.
		for _, name := range []string{
			"proxy.io",
			"sing.connections",
			"sing.connection_duration",
		} {
			attrs := extractAttrs(rm, name)
			assert.Equal(t, "android",
				attrs["client.platform"],
				"%s: platform", name)
			assert.Equal(t, true,
				attrs["client.is_pro"],
				"%s: is_pro", name)
			assert.Equal(t, "7.0",
				attrs["client.version"],
				"%s: version", name)
		}

		// device_id only on proxy.io (high-cardinality).
		ioAttrs := extractAttrs(rm, "proxy.io")
		assert.Equal(t, "dev-42", ioAttrs["client.device_id"])

		connAttrs := extractAttrs(rm, "sing.connections")
		assert.Nil(t, connAttrs["client.device_id"],
			"sing.connections should not have device_id")

		durAttrs := extractAttrs(rm, "sing.connection_duration")
		assert.Nil(t, durAttrs["client.device_id"],
			"sing.connection_duration should not have device_id")
	})
}

func TestDeviceConnectedSpan(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithSyncer(exporter),
	)
	prevTP := sdkotel.GetTracerProvider()
	sdkotel.SetTracerProvider(tp)
	t.Cleanup(func() {
		_ = tp.Shutdown(context.Background())
		sdkotel.SetTracerProvider(prevTP)
	})

	info := clientcontext.ClientInfo{
		DeviceID:    "test-device-123",
		Platform:    "android",
		IsPro:       true,
		CountryCode: "CA",
		Version:     "10.0",
	}
	emitDeviceConnectedSpan(context.Background(), info)

	spans := exporter.GetSpans()
	var deviceSpan *tracetest.SpanStub
	for i := range spans {
		if spans[i].Name == "device_id.connected" {
			deviceSpan = &spans[i]
			break
		}
	}
	require.NotNil(t, deviceSpan,
		"device_id.connected span should be emitted")

	attrs := make(map[string]any)
	for _, attr := range deviceSpan.Attributes {
		attrs[string(attr.Key)] = attr.Value.AsInterface()
	}
	assert.Equal(t, "test-device-123", attrs["client.device_id"])
	assert.Equal(t, "android", attrs["client.platform"])
	assert.Equal(t, true, attrs["client.is_pro"])
	assert.Equal(t, "CA", attrs["geo.country.iso_code"])
	assert.Equal(t, "10.0", attrs["client.version"])
}

// The expirable LRU runs a cleanup goroutine that never exits, which synctest
// reports as a deadlock, so this test uses a short real TTL.
func TestDeviceSpanGate(t *testing.T) {
	g := newDeviceSpanGate(2, 50*time.Millisecond)
	assert.True(t, g.first("a"), "a device's first connection emits")
	assert.False(t, g.first("a"), "its later connections don't")
	assert.True(t, g.first("b"), "each device is tracked separately")

	time.Sleep(100 * time.Millisecond)
	assert.True(t, g.first("a"), "a device emits again once its entry expires")

	g = newDeviceSpanGate(2, time.Hour)
	assert.True(t, g.first("a"))
	assert.True(t, g.first("b"))
	assert.False(t, g.first("a"), "a returning device is suppressed and becomes recently used")
	assert.True(t, g.first("c"), "past the size bound the least recently used (b) is forgotten")
	assert.False(t, g.first("a"), "a device seen since b is still remembered")
	assert.True(t, g.first("b"), "the forgotten device emits again")
}

// Repeated connections from one device emit device_id.connected once.
func TestDeviceConnectedSpanOncePerDevice(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	prevTP := sdkotel.GetTracerProvider()
	sdkotel.SetTracerProvider(tp)
	prevGate := deviceSpans
	deviceSpans = newDeviceSpanGate(deviceSpanMaxDevices, deviceSpanTTL)
	t.Cleanup(func() {
		_ = tp.Shutdown(context.Background())
		sdkotel.SetTracerProvider(prevTP)
		deviceSpans = prevGate
	})

	tracker := NewTracker(context.Background())
	defer tracker.Close()
	route := func(deviceID string) {
		t.Helper()
		client, server := net.Pipe()
		t.Cleanup(func() { client.Close(); server.Close() })
		info := clientcontext.ClientInfo{DeviceID: deviceID, Platform: "android"}
		tracker.RoutedConnection(context.Background(), infoConn{Conn: server, info: info}, adapter.InboundContext{}, nil, nil)
	}
	route("dev-1")
	route("dev-1")
	route("dev-1")
	route("dev-2")

	var devices []string
	for _, s := range exporter.GetSpans() {
		if s.Name != "device_id.connected" {
			continue
		}
		for _, a := range s.Attributes {
			if a.Key == semconv.ClientDeviceIDKey {
				devices = append(devices, a.Value.AsString())
			}
		}
	}
	assert.Equal(t, []string{"dev-1", "dev-2"}, devices)
}

// Connections without client info are not tracked, so neither metrics nor the
// device span are recorded for them.
func TestUntracked(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithSyncer(exporter),
	)
	prevTP := sdkotel.GetTracerProvider()
	sdkotel.SetTracerProvider(tp)
	t.Cleanup(func() {
		_ = tp.Shutdown(context.Background())
		sdkotel.SetTracerProvider(prevTP)
	})

	tracker := NewTracker(context.Background())
	defer tracker.Close()

	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	// A connection without client info is only wrapped to count its bytes in
	// the unidentified metrics: it still carries no client info and wraps the
	// original connection.
	routed := tracker.RoutedConnection(context.Background(), server, adapter.InboundContext{}, nil, nil)
	assert.IsType(t, &unidentifiedConn{}, routed)
	assert.Equal(t, server, routed.(interface{ Upstream() any }).Upstream())
	_, ok := clientcontext.InfoFromConn(routed)
	assert.False(t, ok)
	packetConn := fakePacketConn{}
	routedPacket := tracker.RoutedPacketConnection(context.Background(), packetConn, adapter.InboundContext{}, nil, nil)
	assert.IsType(t, &unidentifiedPacketConn{}, routedPacket)
	assert.Equal(t, packetConn, routedPacket.(interface{ Upstream() any }).Upstream())
	assert.Empty(t, exporter.GetSpans(), "no span should be emitted without client info")
}

// TestSessionGoodput verifies the per-session download goodput histogram is
// emitted once at close, with the value ~= received bytes / connection seconds
// and — crucially for the bandit evaluator — the three queryable POINT
// attributes it filters/groups by: network.io.direction='receive', the bare
// "track" key (NOT the "proxy.track" resource attr), and geo.country.iso_code.
func TestSessionGoodput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reader := metric.NewManualReader()
		provider := metric.NewMeterProvider(metric.WithReader(reader))
		sdkotel.SetMeterProvider(provider)

		SetupMetricsManager(geo.NoLookup{}, "challenger-01")

		ctx := context.Background()
		mt := NewTracker(ctx)
		defer mt.Close()

		client, server := net.Pipe()
		defer client.Close()
		defer server.Close()
		serverTracked := mt.RoutedConnection(ctx, infoConn{Conn: server, info: testInfo}, adapter.InboundContext{}, nil, nil)

		const n = 1_100_000
		done := make(chan int, 1)
		go func() {
			buf := make([]byte, n)
			got := 0
			for got < n {
				r, err := serverTracked.Read(buf[got:])
				if err != nil {
					break
				}
				got += r
			}
			done <- got
		}()
		_, err := client.Write(make([]byte, n))
		require.NoError(t, err)
		require.Equal(t, n, <-done)

		// Advance virtual time so the connection has a ~1s open duration.
		time.Sleep(time.Second)
		synctest.Wait()

		require.NoError(t, serverTracked.Close())
		synctest.Wait()

		var rm metricdata.ResourceMetrics
		reader.Collect(ctx, &rm)

		count, sum, found := histogramCountSum(rm, "proxy.session.goodput")
		require.True(t, found, "goodput histogram should be emitted")
		assert.Equal(t, uint64(1), count, "exactly one goodput sample")
		// ~1s open duration → goodput ~= received bytes per second.
		assert.InDelta(t, float64(n), sum, float64(n)*0.05)

		// The evaluator filters `network.io.direction = 'receive'` and
		// `track IN [...]`, and groups by `track, geo.country.iso_code`. All
		// three must be present as POINT attributes on the sample, and track
		// must use the bare "track" key (the "proxy.track" resource attr is not
		// a queryable label). Keys/values verified against lantern-cloud
		// GoodputByStratum (cmd/api/experiment/signoz.go).
		attrs := extractAttrs(rm, "proxy.session.goodput")
		assert.Equal(t, "receive", attrs["network.io.direction"], "direction point attr")
		assert.Equal(t, "challenger-01", attrs["track"], "track point attr (bare 'track' key)")
		assert.Nil(t, attrs["proxy.track"], "goodput must not rely on the proxy.track resource key")
		assert.Equal(t, ccNa, attrs["geo.country.iso_code"], "country point attr")
	})
}

// TestSessionGoodputSmallSession is the core regression test for the byte-floor
// removal: a ~20 KB session (near the real per-session average, ~45× under the
// old 1 MB floor) must now record a goodput sample. Before the fix this emitted
// nothing, which is what blinded the evaluator's goodput axis for the sing-box
// protocol fleet.
func TestSessionGoodputSmallSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reader := metric.NewManualReader()
		provider := metric.NewMeterProvider(metric.WithReader(reader))
		sdkotel.SetMeterProvider(provider)

		SetupMetricsManager(geo.NoLookup{}, "")

		ctx := context.Background()
		mt := NewTracker(ctx)
		defer mt.Close()

		client, server := net.Pipe()
		defer client.Close()
		defer server.Close()
		serverTracked := mt.RoutedConnection(ctx, infoConn{Conn: server, info: testInfo}, adapter.InboundContext{}, nil, nil)

		const n = 20_000 // well under the removed 1 MB floor
		done := make(chan int, 1)
		go func() {
			buf := make([]byte, n)
			got := 0
			for got < n {
				r, err := serverTracked.Read(buf[got:])
				if err != nil {
					break
				}
				got += r
			}
			done <- got
		}()
		_, err := client.Write(make([]byte, n))
		require.NoError(t, err)
		require.Equal(t, n, <-done)

		// ~2s open duration → goodput ~= n/2 bytes/s.
		time.Sleep(2 * time.Second)
		synctest.Wait()

		require.NoError(t, serverTracked.Close())
		synctest.Wait()

		var rm metricdata.ResourceMetrics
		reader.Collect(ctx, &rm)

		count, sum, found := histogramCountSum(rm, "proxy.session.goodput")
		require.True(t, found, "a 20 KB session must record a goodput sample after floor removal")
		assert.Equal(t, uint64(1), count, "exactly one goodput sample")
		assert.InDelta(t, float64(n)/2.0, sum, float64(n)/2.0*0.05)
	})
}

// TestSessionGoodputZeroBytes verifies the rxBytes > 0 guard: a session that
// received no bytes records nothing even though it was open for a while.
func TestSessionGoodputZeroBytes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reader := metric.NewManualReader()
		provider := metric.NewMeterProvider(metric.WithReader(reader))
		sdkotel.SetMeterProvider(provider)

		SetupMetricsManager(geo.NoLookup{}, "")

		ctx := context.Background()
		mt := NewTracker(ctx)
		defer mt.Close()

		client, server := net.Pipe()
		defer client.Close()
		defer server.Close()
		serverTracked := mt.RoutedConnection(ctx, infoConn{Conn: server, info: testInfo}, adapter.InboundContext{}, nil, nil)

		// No bytes received; only elapse time so the duration is non-zero.
		time.Sleep(time.Second)
		synctest.Wait()

		require.NoError(t, serverTracked.Close())
		synctest.Wait()

		var rm metricdata.ResourceMetrics
		reader.Collect(ctx, &rm)
		_, _, found := histogramCountSum(rm, "proxy.session.goodput")
		assert.False(t, found, "no goodput sample when zero bytes were received")
	})
}

// TestSessionGoodputZeroDuration verifies the durationMs > 0 guard directly.
// recordGoodput doesn't touch its receiver, so a zero-value tracker is fine;
// this keeps the divide-by-zero guard deterministic (a net.Pipe close can race
// to a sub-millisecond, but never exactly-zero, virtual duration).
func TestSessionGoodputZeroDuration(t *testing.T) {
	reader := metric.NewManualReader()
	provider := metric.NewMeterProvider(metric.WithReader(reader))
	sdkotel.SetMeterProvider(provider)

	SetupMetricsManager(geo.NoLookup{}, "")

	mt := &MetricsTracker{}
	attrs := metadataToAttributes(adapter.InboundContext{})
	mt.recordGoodput(1_000_000, 0, attrs)

	var rm metricdata.ResourceMetrics
	reader.Collect(context.Background(), &rm)
	_, _, found := histogramCountSum(rm, "proxy.session.goodput")
	assert.False(t, found, "no goodput sample for zero duration")
}

// TestSessionGoodputBucketLayout verifies the emitted histogram carries the
// explicit log-scale bucket boundaries instead of the SDK defaults, whose
// 10,000 B/s top boundary censored everything faster than 10 kB/s into the
// final bucket. A ~101 kB/s sample must resolve into the (100_000, 300_000]
// bucket, which only exists in the explicit layout.
func TestSessionGoodputBucketLayout(t *testing.T) {
	// Restore the global meter provider so the manual-reader provider doesn't
	// leak into tests that run after this one.
	prev := sdkotel.GetMeterProvider()
	t.Cleanup(func() { sdkotel.SetMeterProvider(prev) })

	reader := metric.NewManualReader()
	provider := metric.NewMeterProvider(metric.WithReader(reader))
	sdkotel.SetMeterProvider(provider)

	SetupMetricsManager(geo.NoLookup{}, "challenger-01")

	mt := &MetricsTracker{}
	attrs := metadataToAttributes(adapter.InboundContext{})
	// 202 KB over 2s → ~101 kB/s, ten times the SDK default's top boundary.
	mt.recordGoodput(202_000, 2_000, attrs)

	var rm metricdata.ResourceMetrics
	reader.Collect(context.Background(), &rm)

	dp, found := histogramDataPoint(rm, "proxy.session.goodput")
	require.True(t, found, "goodput histogram should be emitted")
	// Spelled out rather than referencing the package variable so an
	// accidental edit to the layout fails here. Must stay identical to
	// http-proxy's instrument/otelinstrument boundaries.
	wantBounds := []float64{
		1, 3, 10, 30, 100, 300,
		1_000, 3_000, 10_000, 30_000, 100_000, 300_000,
		1_000_000, 3_000_000, 10_000_000,
	}
	assert.Equal(t, wantBounds, dp.Bounds,
		"histogram must carry the explicit log-scale boundaries")
	require.Len(t, dp.BucketCounts, len(wantBounds)+1)
	// Boundaries are upper-inclusive: 101_000 lands in (100_000, 300_000],
	// i.e. bucket index 11 — not the overflow bucket.
	assert.Equal(t, uint64(1), dp.BucketCounts[11], "~101 kB/s sample should land in the (100k, 300k] bucket")
}

func histogramDataPoint(rm metricdata.ResourceMetrics, name string) (metricdata.HistogramDataPoint[float64], bool) {
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != name {
				continue
			}
			if d, ok := m.Data.(metricdata.Histogram[float64]); ok && len(d.DataPoints) > 0 {
				return d.DataPoints[0], true
			}
		}
	}
	return metricdata.HistogramDataPoint[float64]{}, false
}

func histogramCountSum(rm metricdata.ResourceMetrics, name string) (uint64, float64, bool) {
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != name {
				continue
			}
			if d, ok := m.Data.(metricdata.Histogram[float64]); ok && len(d.DataPoints) > 0 {
				return d.DataPoints[0].Count, d.DataPoints[0].Sum, true
			}
		}
	}
	return 0, 0, false
}

func extractCountersByAttribute(rm metricdata.ResourceMetrics, name string) map[string]int64 {
	result := make(map[string]int64)
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != name {
				continue
			}
			for _, dp := range m.Data.(metricdata.Sum[int64]).DataPoints {
				result[string(dp.Attributes.Encoded(attribute.DefaultEncoder()))] = dp.Value
			}
		}
	}
	return result
}

// extractAttrs collects the attribute key→value pairs from the
// first data point of the named metric, across all aggregation types.
func extractAttrs(rm metricdata.ResourceMetrics, name string) map[string]any {
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != name {
				continue
			}
			var set attribute.Set
			switch d := m.Data.(type) {
			case metricdata.Sum[int64]:
				if len(d.DataPoints) > 0 {
					set = d.DataPoints[0].Attributes
				}
			case metricdata.Histogram[int64]:
				if len(d.DataPoints) > 0 {
					set = d.DataPoints[0].Attributes
				}
			case metricdata.Histogram[float64]:
				if len(d.DataPoints) > 0 {
					set = d.DataPoints[0].Attributes
				}
			default:
				continue
			}
			out := make(map[string]any)
			iter := set.Iter()
			for iter.Next() {
				kv := iter.Attribute()
				out[string(kv.Key)] = kv.Value.AsInterface()
			}
			return out
		}
	}
	return nil
}

// goodputByDirection returns the count and sum of goodput samples whose
// network.io.direction is dir.
func goodputByDirection(rm metricdata.ResourceMetrics, dir ioAttr) (uint64, float64) {
	var count uint64
	var sum float64
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "proxy.session.goodput" {
				continue
			}
			d, ok := m.Data.(metricdata.Histogram[float64])
			if !ok {
				continue
			}
			for _, dp := range d.DataPoints {
				if v, ok := dp.Attributes.Value(semconv.NetworkIODirectionKey); ok && v.AsString() == string(dir) {
					count += dp.Count
					sum += dp.Sum
				}
			}
		}
	}
	return count, sum
}

// sendToClient writes chunks to the client through a tracked server conn,
// sleeping pause of virtual time between them, with idle time before the first
// and after the last, and returns the reader once the client has drained them.
func sendToClient(t *testing.T, mt *MetricsTracker, chunks [][]byte, pause time.Duration) net.Conn {
	t.Helper()
	ctx := context.Background()
	client, server := net.Pipe()
	t.Cleanup(func() { client.Close(); server.Close() })
	tracked := mt.RoutedConnection(ctx, infoConn{Conn: server, info: testInfo}, adapter.InboundContext{}, nil, nil)

	total := 0
	for _, c := range chunks {
		total += len(c)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = io.CopyN(io.Discard, client, int64(total))
	}()

	time.Sleep(5 * time.Second) // idle before the first write
	for i, c := range chunks {
		if i > 0 {
			time.Sleep(pause)
		}
		_, err := tracked.Write(c)
		require.NoError(t, err)
	}
	<-done
	time.Sleep(5 * time.Second) // idle after the last write
	synctest.Wait()
	return tracked
}

func TestSessionDownloadGoodput_ActiveWindowOnly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reader := metric.NewManualReader()
		sdkotel.SetMeterProvider(metric.NewMeterProvider(metric.WithReader(reader)))
		SetupMetricsManager(geo.NoLookup{}, "challenger-01")
		mt := NewTracker(context.Background())
		defer mt.Close()

		const chunk = 4 << 20
		tracked := sendToClient(t, mt, [][]byte{make([]byte, chunk), make([]byte, chunk)}, 2*time.Second)
		require.NoError(t, tracked.Close())
		synctest.Wait()

		var rm metricdata.ResourceMetrics
		reader.Collect(context.Background(), &rm)
		count, sum := goodputByDirection(rm, tx)
		require.Equal(t, uint64(1), count, "one download sample")
		// 8 MiB over the 2s between first and last write; the 10s of idle
		// around them would otherwise cut it to a sixth.
		assert.InDelta(t, float64(2*chunk)/2, sum, float64(2*chunk)/2*0.05)
		rxCount, _ := goodputByDirection(rm, rx)
		assert.Zero(t, rxCount, "nothing was received from the client")
	})
}

func TestSessionDownloadGoodput_SmallSessionNotRecorded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reader := metric.NewManualReader()
		sdkotel.SetMeterProvider(metric.NewMeterProvider(metric.WithReader(reader)))
		SetupMetricsManager(geo.NoLookup{}, "")
		mt := NewTracker(context.Background())
		defer mt.Close()

		tracked := sendToClient(t, mt, [][]byte{make([]byte, 256<<10), make([]byte, 256<<10)}, time.Second)
		require.NoError(t, tracked.Close())
		synctest.Wait()

		var rm metricdata.ResourceMetrics
		reader.Collect(context.Background(), &rm)
		count, _ := goodputByDirection(rm, tx)
		assert.Zero(t, count, "a session under downloadGoodputMinBytes may end inside a shaper's burst")
	})
}

func TestSessionDownloadGoodput_SingleBlockingWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reader := metric.NewManualReader()
		sdkotel.SetMeterProvider(metric.NewMeterProvider(metric.WithReader(reader)))
		SetupMetricsManager(geo.NoLookup{}, "")
		mt := NewTracker(context.Background())
		defer mt.Close()

		ctx := context.Background()
		client, server := net.Pipe()
		defer client.Close()
		defer server.Close()
		tracked := mt.RoutedConnection(ctx, infoConn{Conn: server, info: testInfo}, adapter.InboundContext{}, nil, nil)

		// The client drains 8 MiB at 64 KiB per 100ms, so the one write that
		// carries it blocks for ~12.8s.
		const total = 8 << 20
		drained := make(chan struct{})
		go func() {
			defer close(drained)
			buf := make([]byte, 64<<10)
			for got := 0; got < total; {
				n, err := client.Read(buf)
				if err != nil {
					return
				}
				if got += n; got < total {
					time.Sleep(100 * time.Millisecond)
				}
			}
		}()
		_, err := tracked.Write(make([]byte, total))
		require.NoError(t, err)
		<-drained
		require.NoError(t, tracked.Close())
		synctest.Wait()

		var rm metricdata.ResourceMetrics
		reader.Collect(ctx, &rm)
		count, sum := goodputByDirection(rm, tx)
		require.Equal(t, uint64(1), count, "a single write past the floor is still sampled")
		// ~8 MiB over ~12.7s of blocking, not over zero.
		assert.InDelta(t, float64(total)/12.7, sum, float64(total)/12.7*0.05)
	})
}

func TestDownloadWindowSpansOutOfOrderWrites(t *testing.T) {
	var first, last atomic.Int64
	// Write A runs 1–5 and write B 3–4; B finishes first.
	storeMin(&first, 3)
	storeMax(&last, 4)
	storeMin(&first, 1)
	storeMax(&last, 5)
	assert.Equal(t, int64(1), first.Load(), "the window opens at the earliest start")
	assert.Equal(t, int64(5), last.Load(), "and closes at the latest return")
}

// readSizeConn notes the size of the buffer each Read is given.
type readSizeConn struct {
	net.Conn
	offered []int
}

func (c *readSizeConn) Read(b []byte) (int, error) {
	c.offered = append(c.offered, len(b))
	return c.Conn.Read(b)
}

// Relayed by sing's copy loop, which reads the connection through the waiter
// CreateReadWaiter returns, every byte is still counted as received. Once the
// stream is quiet the connection beneath is read into a smaller buffer than
// the loop's own.
func TestRelayCountsReceivedBytes(t *testing.T) {
	reader := newAggregateReader(t)
	tracker := NewTracker(context.Background())
	defer func() { _ = tracker.Close() }()

	opening, payload := []byte("ping"), bytes.Repeat([]byte("0123456789"), 10_000)
	client, server := net.Pipe()
	go func() {
		_, _ = client.Write(opening)
		_, _ = client.Write(payload)
		_ = client.Close()
	}()
	under := &readSizeConn{Conn: server}
	conn := tracker.RoutedConnection(context.Background(), infoConn{Conn: under, info: testInfo}, adapter.InboundContext{}, nil, nil)
	_, found := bufio.CreateReadWaiter(bufio.NewExtendedReader(conn))
	require.True(t, found, "the copy loop finds no read waiter on the connection")

	var relayed bytes.Buffer
	_, err := bufio.Copy(&relayed, conn)
	require.NoError(t, err)
	want := append(opening, payload...)
	require.Equal(t, want, relayed.Bytes())
	assert.Equal(t, int64(len(want)), conn.(*Conn).rxBytes.Load())
	require.GreaterOrEqual(t, len(under.offered), 2)
	assert.Less(t, under.offered[1], under.offered[0], "the read after a small opening was given a full-size buffer: %v", under.offered)

	require.NoError(t, conn.Close())
	assert.Equal(t, int64(len(want)), sumByDirection(collectAgg(t, reader), "proxy.io")["receive"])
}
