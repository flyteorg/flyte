package metrics

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/flyteorg/flyte/v2/flytestdlib/contextutils"
)

func TestLabeledCounter(t *testing.T) {
	ctx, scope, reader := newMetricTest(t)
	m := NewLabeledCounter("value", "test measurement", scope, EmitUnlabeledMetric, AdditionalLabelsOption{Labels: []string{contextutils.DomainKey.String()}})
	m.Inc(ctx)
	m.Add(ctx, 2)
	for _, m := range collectMetricPair(t, reader) {
		points := m.Data.(metricdata.Sum[float64]).DataPoints
		require.Len(t, points, 1)
		point := points[0]
		require.Equal(t, 3., point.Value)
		checkAttributes(t, m.Name, point.Attributes, "")
	}
}
