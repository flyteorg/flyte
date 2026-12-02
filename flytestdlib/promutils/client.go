package promutils

import (
	"context"
	"net/url"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"k8s.io/client-go/tools/metrics"
)

func init() {
	meter := otel.Meter("github.com/flyteorg/flyte/v2/flytestdlib/client-go")
	latency := func(name, description string) clientLatency {
		h, err := meter.Float64Histogram(name, metric.WithDescription(description), metric.WithUnit("s"), metric.WithExplicitBucketBoundaries(.0005, .001, .005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10))
		panicIfError(err)
		return clientLatency{h}
	}
	result, err := meter.Int64Counter("v2.k8s_client_request_total", metric.WithDescription("Kubernetes client request total"))
	panicIfError(err)
	metrics.Register(metrics.RegisterOpts{
		RequestLatency:     latency("v2.k8s_client_request_latency", "Kubernetes client request latency"),
		RateLimiterLatency: latency("v2.k8s_client_rate_limiter_latency", "Kubernetes client rate limiter latency"),
		RequestResult:      clientRequests{result},
	})
}

type clientLatency struct{ histogram metric.Float64Histogram }

func (m clientLatency) Observe(ctx context.Context, verb string, _ url.URL, latency time.Duration) {
	m.histogram.Record(ctx, latency.Seconds(), metric.WithAttributes(attribute.String("verb", verb)))
}

type clientRequests struct{ counter metric.Int64Counter }

func (m clientRequests) Increment(ctx context.Context, code, method, _ string) {
	m.counter.Add(ctx, 1, metric.WithAttributes(attribute.String("code", code), attribute.String("method", method)))
}
