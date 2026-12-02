package metrics

import (
	"context"
	"time"

	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/flyteorg/flyte/v2/flytestdlib/contextutils"
)

type LabeledHistogramStopWatch struct {
	*HistogramStopWatchVec
	HistogramStopWatch

	labels []contextutils.Key
}

// Start creates a new Instance of the LabeledHistogramStopWatch called a StoppableTimer that is closeable/stoppable.
func (c LabeledHistogramStopWatch) Start(ctx context.Context) StoppableTimer {
	w, err := c.GetMetricWith(contextutils.Values(ctx, c.labels...))
	if err != nil {
		panic(err.Error())
	}

	if c.Observer == nil {
		return w.Start()
	}

	return timer{
		Timers: []StoppableTimer{
			w.Start(),
			c.HistogramStopWatch.Start(),
		},
	}
}

// Observe observes specified duration between the start and end time. The data point will be labeled with values from context.
// See SetMetricKeys for information about how to configure that.
func (c LabeledHistogramStopWatch) Observe(ctx context.Context, start, end time.Time) {
	w, err := c.GetMetricWith(contextutils.Values(ctx, c.labels...))
	if err != nil {
		panic(err.Error())
	}
	w.Observe(start, end)

	if c.Observer != nil {
		c.HistogramStopWatch.Observe(start, end)
	}
}

// Time observes the elapsed duration since the creation of the timer. The timer is created using a LabeledStopWatch.
// The data point will be labeled with values from context. See SetMetricKeys for information about to
// configure that.
func (c LabeledHistogramStopWatch) Time(ctx context.Context, f func()) {
	t := c.Start(ctx)
	f()
	t.Stop()
}

// NewLabeledHistogramStopWatch creates a new labeled LabeledHistogramStopWatch. Label keys must be set before instantiating a counter. See SetMetricKeys
// for information about how to configure that.
func NewLabeledHistogramStopWatch(name, description string, scope Scope, opts ...MetricOption) LabeledHistogramStopWatch {
	if len(metricKeys) == 0 {
		panic(ErrNeverSet)
	}

	sw := LabeledHistogramStopWatch{}

	name = SanitizeMetricName(name)
	for _, opt := range opts {
		if _, emitUnableMetric := opt.(EmitUnlabeledMetricOption); emitUnableMetric {
			sw.HistogramStopWatch = scope.MustNewHistogramStopWatch(GetUnlabeledMetricName(name), description)
		} else if additionalLabels, casted := opt.(AdditionalLabelsOption); casted {
			// compute unique labels
			labelSet := sets.NewString(metricStringKeys...)
			labelSet.Insert(additionalLabels.Labels...)
			labels := labelSet.List()

			sw.HistogramStopWatchVec = scope.MustNewHistogramStopWatchVec(name, description, labels...)
			sw.labels = contextutils.MetricKeysFromStrings(labels)
		}
	}

	if sw.HistogramStopWatchVec == nil {
		sw.HistogramStopWatchVec = scope.MustNewHistogramStopWatchVec(name, description, metricStringKeys...)
		sw.labels = metricKeys
	}

	return sw
}
