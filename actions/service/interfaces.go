package service

import (
	"context"

	"github.com/flyteorg/flyte/v2/actions/k8s"
	executorv1 "github.com/flyteorg/flyte/v2/executor/api/v1"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/actions"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/common"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/core"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/task"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/workflow"
)

// ActionsClientInterface defines the interface for actions operations.
// This combines the responsibilities of the queue and state clients.
type ActionsClientInterface interface {
	// Enqueue creates a TaskAction CR in Kubernetes.
	Enqueue(ctx context.Context, action *actions.Action, runSpec *task.RunSpec) error

	// PutStatus updates the status of a TaskAction.
	PutStatus(ctx context.Context, actionID *common.ActionIdentifier, attempt uint32, status *workflow.ActionStatus, address *common.ActionAddress) error

	// AbortAction aborts a queued or running action, cascading to descendants.
	AbortAction(ctx context.Context, actionID *common.ActionIdentifier, reason *string) error

	// Signal delivers the resolved value to a paused condition action.
	Signal(ctx context.Context, actionID *common.ActionIdentifier, value *core.Literal, signalledBy string) error

	// ListChildActions lists all TaskActions that are children of the given parent action.
	ListChildActions(ctx context.Context, parentActionID *common.ActionIdentifier) ([]*executorv1.TaskAction, error)

	// ListChildTraces lists the trace actions recorded under the given parent action.
	ListChildTraces(ctx context.Context, parentActionID *common.ActionIdentifier) ([]*workflow.ChildTrace, error)

	// Subscribe creates a new subscription channel for action updates scoped to the given (run, parent action).
	Subscribe(runID *common.RunIdentifier, parentActionName string) chan *k8s.ActionUpdate

	// Unsubscribe removes the given channel from the subscription list for the (run, parent action).
	Unsubscribe(runID *common.RunIdentifier, parentActionName string, ch chan *k8s.ActionUpdate)

	// StartWatching starts watching TaskAction resources.
	StartWatching(ctx context.Context) error

	// StopWatching stops the TaskAction watcher.
	StopWatching()
}
