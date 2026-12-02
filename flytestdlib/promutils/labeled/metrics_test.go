package labeled

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/flyteorg/flyte/v2/flytestdlib/contextutils"
	"github.com/flyteorg/flyte/v2/flytestdlib/promutils"
)

func newMetricTest(t *testing.T) (context.Context, promutils.Scope, *sdkmetric.ManualReader) {
	t.Helper()
	UnsetMetricKeys()
	SetMetricKeys(contextutils.ProjectKey)
	t.Cleanup(UnsetMetricKeys)
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { require.NoError(t, provider.Shutdown(context.Background())) })
	return contextutils.WithProjectDomain(t.Context(), "project", "domain"), promutils.NewScopeWithProvider("test", provider), reader
}

func collectMetricPair(t *testing.T, reader *sdkmetric.ManualReader) []metricdata.Metrics {
	t.Helper()
	var data metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &data))
	require.Len(t, data.ScopeMetrics, 1)
	metrics := data.ScopeMetrics[0].Metrics
	require.Len(t, metrics, 2)
	return metrics
}

func checkAttributes(t *testing.T, name string, attrs attribute.Set, suffix string) {
	t.Helper()
	switch name {
	case "test.value" + suffix:
		require.Equal(t, attribute.NewSet(attribute.String("project", "project"), attribute.String("domain", "domain")), attrs)
	case "test.value_unlabeled" + suffix:
		require.Zero(t, attrs.Len())
	default:
		t.Fatalf("unexpected instrument %s", name)
	}
}
