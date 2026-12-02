package storage

import (
	"github.com/flyteorg/flyte/v2/flytestdlib/contextutils"
	flytemetrics "github.com/flyteorg/flyte/v2/flytestdlib/metrics"
)

var metrics *dataStoreMetrics

func init() {
	flytemetrics.SetMetricKeys(contextutils.ProjectKey, contextutils.DomainKey, contextutils.WorkflowIDKey, contextutils.TaskIDKey)
	scope := flytemetrics.NewTestScope()
	metrics = newDataStoreMetrics(scope)
}
