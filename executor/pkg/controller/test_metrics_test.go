package controller

import (
	"sync"

	"github.com/flyteorg/flyte/v2/flytestdlib/contextutils"
	flytemetrics "github.com/flyteorg/flyte/v2/flytestdlib/metrics"
)

var metricsKeysOnce sync.Once

func ensureTestMetricKeys() {
	metricsKeysOnce.Do(func() {
		flytemetrics.SetMetricKeys(
			contextutils.ProjectKey,
			contextutils.DomainKey,
			contextutils.WorkflowIDKey,
			contextutils.TaskIDKey,
		)
	})
}
