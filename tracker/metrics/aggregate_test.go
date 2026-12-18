package metrics

import (
	"context"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkotel "go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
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

// blockingCounter is a proxy.io counter whose first Add blocks until
// released, holding a flush mid-publish.
type blockingCounter struct {
	metric.Int64Counter
	entered, release chan struct{}
	once             sync.Once
	total            atomic.Int64
}

func (c *blockingCounter) Add(ctx context.Context, n int64, opts ...metric.AddOption) {
	c.once.Do(func() {
		close(c.entered)
		<-c.release
	})
	c.total.Add(n)
}

// Close waits for a release that is publishing a connection's last bytes, so
// a meter provider shut down after it misses none.
func TestTrackerCloseWaitsForInFlightRelease(t *testing.T) {
	newAggregateReader(t)
	counter := &blockingCounter{entered: make(chan struct{}), release: make(chan struct{})}
	prev := metrics.ProxyIO
	metrics.ProxyIO = counter
	defer func() { metrics.ProxyIO = prev }()

	var tracker *MetricsTracker
	withInterval(time.Hour, func() { tracker = NewTracker(context.Background()) })
	attrs := testAttributes()
	attrs.client = &testInfo
	tracker.register(attrs)
	tracker.TrackIO(rx, 321, attrs)

	go tracker.release(attrs)
	<-counter.entered
	closed := make(chan struct{})
	go func() {
		_ = tracker.Close()
		close(closed)
	}()
	select {
	case <-closed:
		t.Fatal("Close returned while a release was still publishing")
	case <-time.After(100 * time.Millisecond):
	}
	close(counter.release)
	<-closed
	assert.Equal(t, int64(321), counter.total.Load())
}

// A tracker whose context is cancelled, as the box's is at shutdown, adds
// what its open connections counted before its loop ends.
func TestTrackerCancelDrains(t *testing.T) {
	reader := newAggregateReader(t)
	ctx, cancel := context.WithCancel(context.Background())
	var tracker *MetricsTracker
	withInterval(time.Hour, func() { tracker = NewTracker(ctx) })
	attrs := testAttributes()
	attrs.client = &testInfo
	tracker.register(attrs)
	tracker.TrackIO(tx, 77, attrs)
	cancel()
	<-tracker.loopDone
	assert.Equal(t, int64(77), sumByDirection(collectAgg(t, reader), "proxy.io")["transmit"])
}

// A connection's session duration ends when it closes, before its final
// flush.
func TestConnCloseDurationExcludesFlush(t *testing.T) {
	reader := newAggregateReader(t)
	counter := &blockingCounter{entered: make(chan struct{}), release: make(chan struct{})}
	prev := metrics.ProxyIO
	metrics.ProxyIO = counter
	defer func() { metrics.ProxyIO = prev }()
	var tracker *MetricsTracker
	withInterval(time.Hour, func() { tracker = NewTracker(context.Background()) })
	defer func() { _ = tracker.Close() }()

	attrs := testAttributes()
	attrs.client = &testInfo
	a, b := net.Pipe()
	defer func() { _ = b.Close() }()
	c := NewConn(a, attrs, tracker).(*Conn)
	tracker.TrackIO(rx, 1, attrs)
	go func() {
		<-counter.entered
		time.Sleep(300 * time.Millisecond)
		close(counter.release)
	}()
	start := time.Now()
	require.NoError(t, c.Close())
	require.GreaterOrEqual(t, time.Since(start), 300*time.Millisecond, "the final flush didn't block")
	var durations []int64
	for _, sm := range collectAgg(t, reader).ScopeMetrics {
		for _, m := range sm.Metrics {
			if h, ok := m.Data.(metricdata.Histogram[int64]); ok && m.Name == "sing.connection_duration" {
				for _, dp := range h.DataPoints {
					durations = append(durations, dp.Sum)
				}
			}
		}
	}
	require.Len(t, durations, 1)
	assert.Less(t, durations[0], int64(250), "the session's duration (ms) included its final flush")
}

// gatedCounter is a proxy.io counter whose Adds of particular sizes block
// until released, holding the flushes publishing them.
type gatedCounter struct {
	metric.Int64Counter
	entered, release map[int64]chan struct{}
	total            atomic.Int64
}

func newGatedCounter(sizes ...int64) *gatedCounter {
	c := &gatedCounter{entered: map[int64]chan struct{}{}, release: map[int64]chan struct{}{}}
	for _, n := range sizes {
		c.entered[n], c.release[n] = make(chan struct{}), make(chan struct{})
	}
	return c
}

func (c *gatedCounter) Add(ctx context.Context, n int64, opts ...metric.AddOption) {
	if e, ok := c.entered[n]; ok {
		close(e)
		<-c.release[n]
	}
	c.total.Add(n)
}

// A release that starts after Close has stopped taking in-flight releases
// still publishes before Close returns: Close's final sweep and the release
// can't both miss its bytes.
func TestTrackerCloseCoversLateRelease(t *testing.T) {
	newAggregateReader(t)
	counter := newGatedCounter(111, 222)
	prev := metrics.ProxyIO
	metrics.ProxyIO = counter
	defer func() { metrics.ProxyIO = prev }()

	var tracker *MetricsTracker
	withInterval(time.Hour, func() { tracker = NewTracker(context.Background()) })
	early, late := testAttributes(), testAttributes()
	early.client, late.client = &testInfo, &testInfo
	tracker.register(early)
	tracker.register(late)
	tracker.TrackIO(rx, 111, early)

	// An early release, held mid-publish, keeps Close waiting after it has
	// closed its gate.
	go tracker.release(early)
	<-counter.entered[111]
	closed := make(chan struct{})
	go func() {
		_ = tracker.Close()
		close(closed)
	}()
	require.Eventually(t, func() bool {
		tracker.liveMu.Lock()
		defer tracker.liveMu.Unlock()
		return tracker.closed
	}, time.Second, time.Millisecond)

	// Bytes counted, then a release, after the gate; the release is held
	// before it publishes.
	tracker.TrackIO(rx, 222, late)
	go tracker.release(late)
	select {
	case <-counter.entered[222]:
	case <-time.After(200 * time.Millisecond):
		// It waits on the lock while Close's sweep has it, or is to come.
	}
	close(counter.release[111])
	select {
	case <-closed:
		assert.Equal(t, int64(333), counter.total.Load(), "Close returned before the late release's bytes were published")
	case <-time.After(200 * time.Millisecond):
	}
	close(counter.release[222])
	<-closed
	assert.Equal(t, int64(333), counter.total.Load())
}
