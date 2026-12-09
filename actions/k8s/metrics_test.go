package k8s

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/metric/noop"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// collectWatchMetrics reads every int64 gauge the client exports, keyed by name.
func collectWatchMetrics(t *testing.T, reader *sdkmetric.ManualReader) map[string]int64 {
	t.Helper()

	var resourceMetrics metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &resourceMetrics))

	got := make(map[string]int64)
	for _, scopeMetrics := range resourceMetrics.ScopeMetrics {
		for _, collected := range scopeMetrics.Metrics {
			gauge, ok := collected.Data.(metricdata.Gauge[int64])
			if !ok {
				continue
			}
			for _, point := range gauge.DataPoints {
				got[collected.Name] += point.Value
			}
		}
	}
	return got
}

// The subscription gauges follow Subscribe and Unsubscribe, which is also how a
// stream that ends with an error leaves the count: WatchForUpdates defers
// Unsubscribe, so every exit path decrements.
func TestWatchMetricsTrackSubscriptions(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

	c := newSubscribeTestClient()
	require.NoError(t, c.RegisterWatchMetrics(provider))

	runA := runID("p", "runA")
	runB := runID("p", "runB")

	// Two streams on runA's parent, one on runB's: three streams over two keys.
	first := c.Subscribe(runA, "a0")
	second := c.Subscribe(runA, "a0")
	third := c.Subscribe(runB, "a0")

	assert.Equal(t, map[string]int64{
		watchSubscriptionsMetricName: 3,
		watchParentsMetricName:       2,
		watchMaxPerParentMetricName:  2,
	}, collectWatchMetrics(t, reader))

	// Unsubscribing one of two streams on a key keeps the key and lowers the peak.
	c.Unsubscribe(runA, "a0", first)

	assert.Equal(t, map[string]int64{
		watchSubscriptionsMetricName: 2,
		watchParentsMetricName:       2,
		watchMaxPerParentMetricName:  1,
	}, collectWatchMetrics(t, reader))

	// The last stream on each key leaves nothing behind: both keys are dropped.
	c.Unsubscribe(runA, "a0", second)
	c.Unsubscribe(runB, "a0", third)

	assert.Equal(t, map[string]int64{
		watchSubscriptionsMetricName: 0,
		watchParentsMetricName:       0,
		watchMaxPerParentMetricName:  0,
	}, collectWatchMetrics(t, reader))
}

func TestRegisterWatchMetricsNoop(t *testing.T) {
	c := newSubscribeTestClient()

	require.NoError(t, c.RegisterWatchMetrics(nil))
	require.NoError(t, c.RegisterWatchMetrics(noop.NewMeterProvider()))
}

func TestSubscriptionCountsOnEmptyClient(t *testing.T) {
	c := newSubscribeTestClient()

	streams, parents, maxPerParent := c.SubscriptionCounts()
	assert.Zero(t, streams)
	assert.Zero(t, parents)
	assert.Zero(t, maxPerParent)
}
