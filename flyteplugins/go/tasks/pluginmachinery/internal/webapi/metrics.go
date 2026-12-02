package webapi

import (
	"time"

	"github.com/flyteorg/flyte/v2/flytestdlib/metrics"
)

type Metrics struct {
	Scope                   metrics.Scope
	ResourceReleased        metrics.LabeledCounter
	ResourceReleaseFailed   metrics.LabeledCounter
	AllocationGranted       metrics.LabeledCounter
	AllocationNotGranted    metrics.LabeledCounter
	ResourceWaitTime        metrics.Summary
	SucceededUnmarshalState metrics.LabeledStopWatch
	FailedUnmarshalState    metrics.LabeledCounter
}

func newMetrics(scope metrics.Scope) Metrics {
	return Metrics{
		Scope: scope,
		ResourceReleased: metrics.NewLabeledCounter("resource_release_success",
			"Resource allocation token released", scope, metrics.EmitUnlabeledMetric),
		ResourceReleaseFailed: metrics.NewLabeledCounter("resource_release_failed",
			"Error releasing allocation token", scope, metrics.EmitUnlabeledMetric),
		AllocationGranted: metrics.NewLabeledCounter("allocation_grant_success",
			"Allocation request granted", scope, metrics.EmitUnlabeledMetric),
		AllocationNotGranted: metrics.NewLabeledCounter("allocation_grant_failed",
			"Allocation request did not fail but not granted", scope, metrics.EmitUnlabeledMetric),
		ResourceWaitTime: scope.MustNewSummary("resource_wait_time", "Duration the execution has been waiting for a resource allocation token"),
		SucceededUnmarshalState: metrics.NewLabeledStopWatch("unmarshal_state_success", "Successfully unmarshaled state",
			time.Millisecond, scope),
		FailedUnmarshalState: metrics.NewLabeledCounter("unmarshal_state_failed",
			"Failed to unmarshal state", scope, metrics.EmitUnlabeledMetric),
	}
}
