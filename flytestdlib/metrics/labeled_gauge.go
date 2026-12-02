package metrics

import (
	"context"

	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/flyteorg/flyte/v2/flytestdlib/contextutils"
)

// LabeledGauge represents a gauge labeled with values from the context. See SetMetricKeys for more information
type LabeledGauge struct {
	*GaugeVec

	Gauge
	labels []contextutils.Key
}

// Inc increments the gauge by 1. Use Add to increment by arbitrary values. The data point will be
// labeled with values from context. See SetMetricKeys for information about how to configure that.
func (g LabeledGauge) Inc(ctx context.Context) {
	gauge, err := g.GetMetricWith(contextutils.Values(ctx, g.labels...))
	if err != nil {
		panic(err.Error())
	}
	gauge.Inc()

	if g.Gauge != nil {
		g.Gauge.Inc()
	}
}

// Add adds the given value to the LabeledGauge. (The value can be negative, resulting in a decrease of the LabeledGauge.)
// The data point will be labeled with values from context. See SetMetricKeys for information about how to configure that.
func (g LabeledGauge) Add(ctx context.Context, v float64) {
	gauge, err := g.GetMetricWith(contextutils.Values(ctx, g.labels...))
	if err != nil {
		panic(err.Error())
	}
	gauge.Add(v)

	if g.Gauge != nil {
		g.Gauge.Add(v)
	}
}

// Set sets the LabeledGauge to an arbitrary value.
// The data point will be labeled with values from context. See SetMetricKeys for information about how to configure that.
func (g LabeledGauge) Set(ctx context.Context, v float64) {
	gauge, err := g.GetMetricWith(contextutils.Values(ctx, g.labels...))
	if err != nil {
		panic(err.Error())
	}
	gauge.Set(v)

	if g.Gauge != nil {
		g.Gauge.Set(v)
	}
}

// Dec decrements the level by 1. Use Sub to decrement by arbitrary values. The data point will be
// labeled with values from context. See SetMetricKeys for information about how to configure that.
func (g LabeledGauge) Dec(ctx context.Context) {
	gauge, err := g.GetMetricWith(contextutils.Values(ctx, g.labels...))
	if err != nil {
		panic(err.Error())
	}
	gauge.Dec()

	if g.Gauge != nil {
		g.Gauge.Dec()
	}
}

// Sub adds the given value to the LabeledGauge. The value can be negative, resulting in an increase of the LabeledGauge.
// The data point will be labeled with values from context. See SetMetricKeys for information about how to configure that.
func (g LabeledGauge) Sub(ctx context.Context, v float64) {
	gauge, err := g.GetMetricWith(contextutils.Values(ctx, g.labels...))
	if err != nil {
		panic(err.Error())
	}
	gauge.Sub(v)

	if g.Gauge != nil {
		g.Gauge.Sub(v)
	}
}

// SetToCurrentTime sets the LabeledGauge to the current Unix time in seconds.
func (g LabeledGauge) SetToCurrentTime(ctx context.Context) {
	gauge, err := g.GetMetricWith(contextutils.Values(ctx, g.labels...))
	if err != nil {
		panic(err.Error())
	}
	gauge.SetToCurrentTime()

	if g.Gauge != nil {
		g.Gauge.SetToCurrentTime()
	}
}

// NewLabeledGauge creates a new labeled gauge. Label keys must be set before instantiating. If the unlabeled option is given,
// this object will also instantiate and emit another gauge with the given name with an _unlabeled suffix.
// See SetMetricKeys for information about how to configure that.
func NewLabeledGauge(name, description string, scope Scope, opts ...MetricOption) LabeledGauge {
	if len(metricKeys) == 0 {
		panic(ErrNeverSet)
	}

	g := LabeledGauge{}
	name = SanitizeMetricName(name)
	for _, opt := range opts {
		if _, emitUnlabeledMetric := opt.(EmitUnlabeledMetricOption); emitUnlabeledMetric {
			g.Gauge = scope.MustNewGauge(GetUnlabeledMetricName(name), description)
		} else if additionalLabels, casted := opt.(AdditionalLabelsOption); casted {
			// compute unique labels
			labelSet := sets.NewString(metricStringKeys...)
			labelSet.Insert(additionalLabels.Labels...)
			labels := labelSet.List()

			g.GaugeVec = scope.MustNewGaugeVec(name, description, labels...)
			g.labels = contextutils.MetricKeysFromStrings(labels)
		}
	}

	if g.GaugeVec == nil {
		g.GaugeVec = scope.MustNewGaugeVec(name, description, metricStringKeys...)
		g.labels = metricKeys
	}

	return g
}
