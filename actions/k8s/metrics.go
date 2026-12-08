package k8s

import (
	"context"

	"go.opentelemetry.io/otel/metric"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
)

const (
	watchMeterName = "actions-service"

	watchSubscriptionsMetricName = "actions.watch.subscriptions"
	watchParentsMetricName       = "actions.watch.parents"
	watchMaxPerParentMetricName  = "actions.watch.max_subscriptions_per_parent"
)

// SubscriptionCounts reports the WatchForUpdates subscriptions this client holds:
// the number of open streams, the number of watched (run, parent action) keys, and
// the largest number of streams on a single key. Every read takes the same lock as
// Subscribe and Unsubscribe, so a collection never races a stream starting or ending.
func (c *ActionsClient) SubscriptionCounts() (streams, parents, maxPerParent int64) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	parents = int64(len(c.subscribers))
	for _, channels := range c.subscribers {
		n := int64(len(channels))
		streams += n
		if n > maxPerParent {
			maxPerParent = n
		}
	}
	return streams, parents, maxPerParent
}

// RegisterWatchMetrics exports the WatchForUpdates subscription gauges on provider.
// A stream ends with an error as often as it ends cleanly, so the gauges follow
// Unsubscribe rather than successful completion: every path that leaves
// WatchForUpdates decrements them.
//
// The gauges carry no attributes. Their cardinality is fixed by the number of
// metrics, not by the number of runs being watched.
func (c *ActionsClient) RegisterWatchMetrics(provider metric.MeterProvider) error {
	if provider == nil {
		return nil
	}
	if _, ok := provider.(metricnoop.MeterProvider); ok {
		return nil
	}

	meter := provider.Meter(watchMeterName)

	streams, err := meter.Int64ObservableGauge(
		watchSubscriptionsMetricName,
		metric.WithDescription("Open WatchForUpdates streams on this actions replica"),
	)
	if err != nil {
		return err
	}

	parents, err := meter.Int64ObservableGauge(
		watchParentsMetricName,
		metric.WithDescription("Watched (run, parent action) keys with at least one open WatchForUpdates stream"),
	)
	if err != nil {
		return err
	}

	maxPerParent, err := meter.Int64ObservableGauge(
		watchMaxPerParentMetricName,
		metric.WithDescription("Largest number of open WatchForUpdates streams on a single (run, parent action) key"),
	)
	if err != nil {
		return err
	}

	_, err = meter.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		s, p, m := c.SubscriptionCounts()
		o.ObserveInt64(streams, s)
		o.ObserveInt64(parents, p)
		o.ObserveInt64(maxPerParent, m)
		return nil
	}, streams, parents, maxPerParent)
	return err
}
