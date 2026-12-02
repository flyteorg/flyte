package metrics

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/flyteorg/flyte/v2/flytestdlib/contextutils"
)

func TestLabeledStopWatch(t *testing.T) {
	ctx, scope, reader := newMetricTest(t)
	m := NewLabeledStopWatch("value", "test measurement", time.Millisecond, scope, EmitUnlabeledMetric, AdditionalLabelsOption{Labels: []string{contextutils.DomainKey.String()}})
	now := time.Now()
	m.Observe(ctx, now, now.Add(3*time.Millisecond))
	for _, m := range collectMetricPair(t, reader) {
		points := m.Data.(metricdata.Histogram[float64]).DataPoints
		require.Len(t, points, 1)
		point := points[0]
		require.Equal(t, uint64(1), point.Count)
		require.Equal(t, 3., point.Sum)
		checkAttributes(t, m.Name, point.Attributes, "_ms")
	}
}
