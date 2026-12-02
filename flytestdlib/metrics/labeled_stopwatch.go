package metrics

import (
	"context"
	"time"

	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/flyteorg/flyte/v2/flytestdlib/contextutils"
)

type LabeledStopWatch struct {
	*StopWatchVec

	// Optional aggregate across all attribute values.
	StopWatch

	labels []contextutils.Key
}

// Start creates a new Instance of the LabeledStopWatch called a StoppableTimer that is closeable/stoppable.
func (c LabeledStopWatch) Start(ctx context.Context) StoppableTimer {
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
			c.StopWatch.Start(),
		},
	}
}

// Observe observes specified duration between the start and end time. The data point will be labeled with values from context.
// See SetMetricKeys for information about how to configure that.
func (c LabeledStopWatch) Observe(ctx context.Context, start, end time.Time) {
	w, err := c.GetMetricWith(contextutils.Values(ctx, c.labels...))
	if err != nil {
		panic(err.Error())
	}
	w.Observe(start, end)

	if c.Observer != nil {
		c.StopWatch.Observe(start, end)
	}
}

// Time observes the elapsed duration since the creation of the timer. The timer is created using a LabeledStopWatch.
// The data point will be labeled with values from context. See SetMetricKeys for information about to
// configure that.
func (c LabeledStopWatch) Time(ctx context.Context, f func()) {
	t := c.Start(ctx)
	f()
	t.Stop()
}

// NewLabeledStopWatch creates a new labeled stopwatch. Label keys must be set before instantiating a counter. See SetMetricKeys
// for information about how to configure that.
func NewLabeledStopWatch(name, description string, scale time.Duration, scope Scope, opts ...MetricOption) LabeledStopWatch {
	if len(metricKeys) == 0 {
		panic(ErrNeverSet)
	}

	sw := LabeledStopWatch{}

	name = SanitizeMetricName(name)
	for _, opt := range opts {
		if _, emitUnableMetric := opt.(EmitUnlabeledMetricOption); emitUnableMetric {
			sw.StopWatch = scope.MustNewStopWatch(GetUnlabeledMetricName(name), description, scale)
		} else if additionalLabels, casted := opt.(AdditionalLabelsOption); casted {
			// compute unique labels
			labelSet := sets.NewString(metricStringKeys...)
			labelSet.Insert(additionalLabels.Labels...)
			labels := labelSet.List()

			sw.StopWatchVec = scope.MustNewStopWatchVec(name, description, scale, labels...)
			sw.labels = contextutils.MetricKeysFromStrings(labels)
		}
	}

	if sw.StopWatchVec == nil {
		sw.StopWatchVec = scope.MustNewStopWatchVec(name, description, scale, metricStringKeys...)
		sw.labels = metricKeys
	}

	return sw
}
