package interfaces

import (
	"context"
	"errors"
	"time"

	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/common"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/core"
	"github.com/flyteorg/flyte/v2/runs/repository/models"
)

var ErrActionNotFound = errors.New("action not found")

// ErrActionFinished is returned by AbortRun and AbortAction when the run or action
// already ended in SUCCEEDED, FAILED, TIMED_OUT or RECOVERED. The abort is a no-op: the
// action keeps its phase, outputs and error.
var ErrActionFinished = errors.New("action already finished")

// ErrActionAborted is returned by AbortRun and AbortAction when the run or action is
// already ABORTED. Its phase, abort reason and end time are left as they were, but its
// abort request is re-armed so the abort reconciler can retry terminating its pods,
// for example after an earlier abort ran out of attempts.
var ErrActionAborted = errors.New("action already aborted")

// ActionRepo defines the interface for actions/runs data access
type ActionRepo interface {
	// Run operations
	GetRun(ctx context.Context, runID *common.RunIdentifier) (*models.Run, error)
	// AbortRun marks only the root action as ABORTED and sets abort_requested_at on it.
	// K8s cascades CRD deletion to child actions via OwnerReferences; the action service
	// informer handles marking them ABORTED in DB when their CRDs are deleted.
	AbortRun(ctx context.Context, runID *common.RunIdentifier, reason string, abortedBy *common.EnrichedIdentity) error

	// Action operations
	CreateAction(ctx context.Context, action *models.Action, updateTriggeredAt bool) (*models.Action, error)
	InsertEvents(ctx context.Context, events []*models.ActionEvent) error
	ListEvents(ctx context.Context, actionID *common.ActionIdentifier, limit int) ([]*models.ActionEvent, error)
	ListEventsSince(ctx context.Context, actionID *common.ActionIdentifier, attempt uint32, since time.Time, offset, limit int) ([]*models.ActionEvent, error)
	GetLatestEventByAttempt(ctx context.Context, actionID *common.ActionIdentifier, attempt uint32) (*models.ActionEvent, error)
	GetAction(ctx context.Context, actionID *common.ActionIdentifier) (*models.Action, error)
	ListActions(ctx context.Context, input ListResourceInput) ([]*models.Action, error)
	UpdateActionPhase(ctx context.Context, actionID *common.ActionIdentifier, phase common.ActionPhase, attempts uint32, cacheStatus core.CatalogCacheStatus, endTime *time.Time, startTime *time.Time) error
	// UpdateActionDetailedInfo replaces the serialized RunInfo (detailed_info column).
	UpdateActionDetailedInfo(ctx context.Context, actionID *common.ActionIdentifier, detailedInfo []byte) error
	// AbortAction marks only the targeted action as ABORTED and sets abort_requested_at.
	// K8s cascades CRD deletion to descendants via OwnerReferences.
	AbortAction(ctx context.Context, actionID *common.ActionIdentifier, reason string, abortedBy *common.EnrichedIdentity) error

	// Abort reconciliation — used by the background AbortReconciler.
	ListPendingAborts(ctx context.Context) ([]*models.Action, error)
	// MarkAbortAttempt also returns when the abort was last requested, to pass to ClearAbortRequest.
	MarkAbortAttempt(ctx context.Context, actionID *common.ActionIdentifier) (attemptCount int, requestedAt *time.Time, err error)
	// ClearAbortRequest does nothing and returns false if the abort was requested again after requestedAt.
	ClearAbortRequest(ctx context.Context, actionID *common.ActionIdentifier, requestedAt *time.Time) (cleared bool, err error)

	// Watch operations (for streaming)
	WatchRunUpdates(ctx context.Context, runID *common.RunIdentifier, updates chan<- *models.Run, errs chan<- error)
	// The WatchAll* watchers send nil when updates may have been lost; the caller should re-list.
	WatchAllRunUpdates(ctx context.Context, updates chan<- *models.Run, errs chan<- error)
	WatchAllActionUpdates(ctx context.Context, runID *common.RunIdentifier, updates chan<- *models.Action, errs chan<- error)
	WatchActionUpdates(ctx context.Context, actionID *common.ActionIdentifier, updates chan<- *models.Action, errs chan<- error)

	// State operations
	UpdateActionState(ctx context.Context, actionID *common.ActionIdentifier, state string) error
	GetActionState(ctx context.Context, actionID *common.ActionIdentifier) (string, error)

	// Event notification (for state updates)
	NotifyStateUpdate(ctx context.Context, actionID *common.ActionIdentifier) error
	WatchStateUpdates(ctx context.Context, updates chan<- *common.ActionIdentifier, errs chan<- error)

	// Aggregation operations
	ListRootActions(ctx context.Context, project, domain string, startDate, endDate *time.Time, limit int) ([]*models.Action, error)

	// CountActiveActionsByPhase counts the actions in an active phase, split by
	// phase and by whether the action is a root (a run).
	CountActiveActionsByPhase(ctx context.Context) (counts map[PhaseKey]int64, err error)
}

// PhaseKey groups the counts returned by ActionRepo.CountActiveActionsByPhase.
type PhaseKey struct {
	Phase  int32
	IsRoot bool
}
