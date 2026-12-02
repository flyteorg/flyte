package metrics

import (
	"testing"
)

func TestMetricOption(t *testing.T) {
	var _ MetricOption = &EmitUnlabeledMetric
}
