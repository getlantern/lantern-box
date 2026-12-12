package metrics

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkotel "go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/getlantern/geo"
)

func newAggregateReader(t *testing.T) *sdkmetric.ManualReader {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	sdkotel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	SetupMetricsManager(geo.NoLookup{}, "")
	return reader
}

func collectAgg(t *testing.T, reader *sdkmetric.ManualReader) metricdata.ResourceMetrics {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	return rm
}

// pointsOf returns metric name's data points' values by attribute set.
func pointsOf(rm metricdata.ResourceMetrics, name string) map[attribute.Distinct]int64 {
	out := map[attribute.Distinct]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != name {
				continue
			}
			for _, dp := range m.Data.(metricdata.Sum[int64]).DataPoints {
				out[dp.Attributes.Equivalent()] += dp.Value
			}
		}
	}
	return out
}

// withInterval runs f with the flush loop's interval set to d.
func withInterval(d time.Duration, f func()) {
	prev := flushInterval
	flushInterval = d
	defer func() { flushInterval = prev }()
	f()
}

// Counting a read or write adds nothing to the metrics until a flush: the
// bytes go to the connection's counter, not through a channel and an Add per
// call. A connection's close adds its bytes, so nothing is lost.
func TestTrackIOAggregatesUntilFlush(t *testing.T) {
	reader := newAggregateReader(t)
	var tracker *MetricsTracker
	withInterval(time.Hour, func() { tracker = NewTracker(context.Background()) })
	defer func() { _ = tracker.Close() }()

	a, b := net.Pipe()
	defer func() { _ = b.Close() }()
	go func() {
		buf := make([]byte, 100)
		for {
			if _, err := b.Read(buf); err != nil {
				return
			}
		}
	}()
	conn := tracker.RoutedConnection(context.Background(), infoConn{Conn: a, info: testInfo}, adapter.InboundContext{}, nil, nil)
	for range 50 {
		_, err := conn.Write(make([]byte, 100))
		require.NoError(t, err)
	}
	assert.Zero(t, sumByDirection(collectAgg(t, reader), "proxy.io")["transmit"],
		"writes were added to proxy.io one by one, not aggregated")

	require.NoError(t, conn.Close())
	rm := collectAgg(t, reader)
	assert.Equal(t, int64(5000), sumByDirection(rm, "proxy.io")["transmit"], "the close lost bytes")
	attrs := conn.(*Conn).attrs
	ioSet, destSet := attrs.ioSet(tx), attrs.destinationIOSet(tx)
	assert.Equal(t, map[attribute.Distinct]int64{ioSet.Equivalent(): 5000}, pointsOf(rm, "proxy.io"),
		"bytes weren't added under the connection's proxy.io set")
	assert.Equal(t, map[attribute.Distinct]int64{destSet.Equivalent(): 5000}, pointsOf(rm, "proxy.destination.io"))
}

// The flush loop adds open connections' bytes as they go.
func TestTrackIOFlushedPeriodically(t *testing.T) {
	reader := newAggregateReader(t)
	tracker := NewTracker(context.Background())
	defer func() { _ = tracker.Close() }()
	attrs := testAttributes()
	attrs.client = &testInfo
	tracker.register(attrs)
	tracker.TrackIO(rx, 1200, attrs)
	tracker.TrackIO(rx, 1200, attrs)
	require.Eventually(t, func() bool {
		return sumByDirection(collectAgg(t, reader), "proxy.io")["receive"] == 2400
	}, 2*time.Second, 5*time.Millisecond, "an open connection's bytes weren't flushed")
}

// Under concurrent reads, writes, flushes and closes, every byte is added
// once: the totals are those an Add per call would give.
func TestTrackIOConcurrentTotals(t *testing.T) {
	reader := newAggregateReader(t)
	var tracker *MetricsTracker
	withInterval(time.Millisecond, func() { tracker = NewTracker(context.Background()) })

	const conns, writers, calls = 16, 4, 2000
	var wg sync.WaitGroup
	for range conns {
		attrs := testAttributes()
		attrs.client = &testInfo
		tracker.register(attrs)
		var cw sync.WaitGroup
		for w := range writers {
			cw.Add(1)
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer cw.Done()
				for i := range calls {
					d := rx
					if (w+i)%2 == 1 {
						d = tx
					}
					tracker.TrackIO(d, 7, attrs)
				}
			}()
		}
		// Close while the writers may still be going: counts after the
		// final flush must still be added.
		wg.Add(1)
		go func() {
			defer wg.Done()
			time.Sleep(time.Millisecond)
			tracker.release(attrs)
			cw.Wait()
		}()
	}
	wg.Wait()
	require.NoError(t, tracker.Close())
	got := sumByDirection(collectAgg(t, reader), "proxy.io")
	want := int64(conns * writers * calls / 2 * 7)
	assert.Equal(t, want, got["receive"])
	assert.Equal(t, want, got["transmit"])
}

// A tracker's close adds the bytes of connections still open.
func TestTrackerCloseFlushesOpenConnections(t *testing.T) {
	reader := newAggregateReader(t)
	var tracker *MetricsTracker
	withInterval(time.Hour, func() { tracker = NewTracker(context.Background()) })
	attrs := testAttributes()
	attrs.client = &testInfo
	tracker.register(attrs)
	tracker.TrackIO(rx, 123, attrs)
	require.NoError(t, tracker.Close())
	assert.Equal(t, int64(123), sumByDirection(collectAgg(t, reader), "proxy.io")["receive"])
}
