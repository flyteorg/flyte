package metrics

import (
	"context"

	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/flyteorg/flyte/v2/flytestdlib/contextutils"
)

// LabeledSummary represents a summary labeled with values from the context. See SetMetricKeys for information about
// how to configure that.
type LabeledSummary struct {
	*SummaryVec

	Summary
	labels []contextutils.Key
}

// Observe adds a single observation to the summary.
func (s LabeledSummary) Observe(ctx context.Context, v float64) {
	summary, err := s.GetMetricWith(contextutils.Values(ctx, s.labels...))
	if err != nil {
		panic(err.Error())
	}
	summary.Observe(v)

	if s.Summary != nil {
		s.Summary.Observe(v)
	}
}

// NewLabeledSummary creates a new labeled summary. Label keys must be set before instantiating. If the unlabeled option is
// given, this object will also instantiate and emit another summary with the given name with an _unlabeled suffix.
// See SetMetricKeys for information about how to configure that.
func NewLabeledSummary(name, description string, scope Scope, opts ...MetricOption) LabeledSummary {
	if len(metricKeys) == 0 {
		panic(ErrNeverSet)
	}

	s := LabeledSummary{}
	for _, opt := range opts {
		if _, emitUnlabeledMetric := opt.(EmitUnlabeledMetricOption); emitUnlabeledMetric {
			s.Summary = scope.MustNewSummary(GetUnlabeledMetricName(name), description)
		} else if additionalLabels, casted := opt.(AdditionalLabelsOption); casted {
			// compute unique labels
			labelSet := sets.NewString(metricStringKeys...)
			labelSet.Insert(additionalLabels.Labels...)
			labels := labelSet.List()

			s.SummaryVec = scope.MustNewSummaryVec(name, description, labels...)
			s.labels = contextutils.MetricKeysFromStrings(labels)
		}
	}

	if s.SummaryVec == nil {
		s.SummaryVec = scope.MustNewSummaryVec(name, description, metricStringKeys...)
		s.labels = metricKeys
	}

	return s
}
