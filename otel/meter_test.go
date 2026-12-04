package otel

import (
	"context"
	"fmt"
	"testing"

	"github.com/getlantern/semconv"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// Every attribute set an instrument records reaches the exporter on its own,
// however many there are: none is folded into an otel.metric.overflow series,
// as the SDK's default limit of 2000 would.
func TestMeterProviderKeepsEveryAttributeSet(t *testing.T) {
	ctx := context.Background()
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(append(meterProviderOptions(), sdkmetric.WithReader(reader))...)
	t.Cleanup(func() { _ = mp.Shutdown(ctx) })

	counter, err := mp.Meter("test").Int64Counter("proxy.io")
	require.NoError(t, err)
	const devices = 2500
	for i := range devices {
		counter.Add(ctx, 1, metric.WithAttributes(semconv.ClientDeviceIDKey.String(fmt.Sprint(i))))
	}

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(ctx, &rm))
	require.Len(t, rm.ScopeMetrics, 1)
	sum, ok := rm.ScopeMetrics[0].Metrics[0].Data.(metricdata.Sum[int64])
	require.True(t, ok)
	require.Len(t, sum.DataPoints, devices)
	for _, dp := range sum.DataPoints {
		_, overflow := dp.Attributes.Value("otel.metric.overflow")
		require.False(t, overflow)
	}
}
