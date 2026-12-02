package metrics

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/flyteorg/flyte/v2/flytestdlib/contextutils"
)

func TestLabeledGauge(t *testing.T) {
	ctx, scope, reader := newMetricTest(t)
	m := NewLabeledGauge("value", "test measurement", scope, EmitUnlabeledMetric, AdditionalLabelsOption{Labels: []string{contextutils.DomainKey.String()}})
	m.Set(ctx, 4)
	m.Inc(ctx)
	m.Sub(ctx, 2)
	m.Dec(ctx)
	m.Add(ctx, 1)
	for _, m := range collectMetricPair(t, reader) {
		points := m.Data.(metricdata.Gauge[float64]).DataPoints
		require.Len(t, points, 1)
		point := points[0]
		require.Equal(t, 3., point.Value)
		checkAttributes(t, m.Name, point.Attributes, "")
	}
}
