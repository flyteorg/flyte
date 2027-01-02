/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"reflect"
	"strings"
	"time"

	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/retry"

	"connectrpc.com/connect"
	"go.opentelemetry.io/otel/metric"
	"google.golang.org/protobuf/proto"

	"github.com/flyteorg/flyte/v2/flytestdlib/otelutils"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/clock"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	flyteorgv1 "github.com/flyteorg/flyte/v2/executor/api/v1"
	"github.com/flyteorg/flyte/v2/executor/pkg/plugin"
	pluginserrors "github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/errors"
	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/catalog"
	pluginsCore "github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/core"
	stdErrors "github.com/flyteorg/flyte/v2/flytestdlib/errors"
	"github.com/flyteorg/flyte/v2/flytestdlib/storage"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/common"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/core"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/task"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/workflow"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/workflow/workflowconnect"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	TaskActionDefaultRequeueDuration = 10 * time.Second
	taskActionFinalizer              = "flyte.org/plugin-finalizer"

	// DefaultMaxSystemFailures bounds the system errors one attempt may take
	// before the TaskAction is forced to PermanentFailure.
	DefaultMaxSystemFailures uint32 = 3

	// MaxSystemFailuresExceededCode is the ExecutionError.Code stamped on
	// TaskActions that hit the system-failure ceiling.
	MaxSystemFailuresExceededCode = "MaxSystemFailuresExceeded"

	// TaskExecutionTimedOutCode is the stable ExecutionError.Code for a task
	// attempt that exhausts its configured max runtime.
	TaskExecutionTimedOutCode = "TaskExecutionTimedOut"

	// TaskDeadlineExceededCode is the stable ExecutionError.Code for an action
	// that does not finish within its deadline across all attempts. The SDKs map
	// it to their deadline-exceeded error.
	TaskDeadlineExceededCode = "DEADLINE_EXCEEDED"

	// LabelTerminationStatus marks a TaskAction as terminated for GC discovery.
	LabelTerminationStatus = "flyte.org/termination-status"
	// LabelCompletedTime records the UTC time (minute precision) when the TaskAction became terminal.
	LabelCompletedTime = "flyte.org/completed-time"
	// LabelValueTerminated is the value for LabelTerminationStatus.
	LabelValueTerminated = "terminated"
	// labelTimeFormat is the time format used for the completed-time label (lexicographically ordered, minute precision).
	labelTimeFormat = "2006-01-02.15-04"
)

type K8sEventType string

const (
	FailedUnmarshal     K8sEventType = "FailedUnmarshal"
	FailedValidation    K8sEventType = "FailedValidation"
	FailedPluginResolve K8sEventType = "FailedPluginResolve"
	FailedPluginHandle  K8sEventType = "FailedPluginHandle"
)

// TaskActionReconciler reconciles a TaskAction object
type TaskActionReconciler struct {
	client.Client
	Scheme            *runtime.Scheme
	Recorder          events.EventRecorder
	PluginRegistry    *plugin.Registry
	DataStore         *storage.DataStore
	SecretManager     pluginsCore.SecretManager
	ResourceManager   pluginsCore.ResourceManager
	CatalogClient     catalog.AsyncClient
	Catalog           catalog.Client
	eventsClient      workflowconnect.EventsProxyServiceClient
	eventBatcher      *eventBatcher
	cluster           string
	MaxSystemFailures uint32
	// RequeueDuration overrides how long to wait before reconciling a running
	// TaskAction again. Any non-positive value means TaskActionDefaultRequeueDuration.
	RequeueDuration time.Duration
	Clock           clock.Clock
	metrics         *taskActionMetrics
	// K8sEventMode selects which recorded action events are also emitted as Kubernetes Events.
	K8sEventMode      K8sEventMode
	reportingInstance string
}

// recordEvent persists a single ActionEvent, blocking until it is durably
// written. It routes through the coalescing eventBatcher when configured
// so concurrent reconciles' events collapse into a few multi-row commits;
// callers still block until their batch commits, so at-least-once semantics are
// identical to a direct Record (on error the reconcile requeues and re-emits,
// deduped server-side by ON CONFLICT DO NOTHING). Falls back to a direct Record
// when no batcher is set (unit tests). Once persisted, the event is also emitted
// as a Kubernetes Event on taskAction, filtered by K8sEventMode. This happens before
// the reconcile writes the TaskAction status, so a failed status write does not lose
// the Kubernetes Event: the retried reconcile emits it again, and its fixed name
// (see k8sEventName) makes the second create a no-op. A Kubernetes Event failure that
// a retry can fix is returned too, so the status write waits for the retry.
func (r *TaskActionReconciler) recordEvent(
	ctx context.Context,
	taskAction *flyteorgv1.TaskAction,
	event *workflow.ActionEvent,
	prevPhase common.ActionPhase,
) error {
	if err := event.Validate(); err != nil {
		r.metrics.recordEventRecordFailure(ctx, connect.CodeInvalidArgument.String())
		return connect.NewError(connect.CodeInvalidArgument, err)
	}
	var err error
	if r.eventBatcher != nil {
		err = r.eventBatcher.Record(ctx, event)
	} else {
		_, err = r.eventsClient.Record(ctx, connect.NewRequest(&workflow.RecordRequest{
			Events: []*workflow.ActionEvent{event},
		}))
	}
	if err != nil {
		r.metrics.recordEventRecordFailure(ctx, eventRecordFailureReason(err))
		return err
	}
	return r.emitK8sEvent(ctx, taskAction, event, prevPhase)
}

// eventRecordFailureReason returns the "reason" attribute for an action event that
// was not recorded. It is the connect code of err: canceled or deadline_exceeded
// when the context ended first, and unknown for an error without a code.
func eventRecordFailureReason(err error) string {
	switch {
	case errors.Is(err, context.Canceled):
		return connect.CodeCanceled.String()
	case errors.Is(err, context.DeadlineExceeded):
		return connect.CodeDeadlineExceeded.String()
	default:
		return connect.CodeOf(err).String()
	}
}

// systemRetryReason is the reason on the Queued event published when an attempt is
// relaunched in place after a system failure.
const systemRetryReason = "restarting task after system failure"

// systemRetryEventVersionBase is where the versions of system-retry events start.
//
// Action events are stored under (action, attempt, phase, version) and a duplicate key is
// dropped on insert. A system retry keeps the attempt it is retrying and reports the same
// Queued phase the launch events of that attempt already used, so it needs versions that
// cannot collide with theirs. Plugins number their versions upwards from zero, one step at
// a time, so a billion versions away is somewhere they cannot reach. The ceiling is the
// store's, which keeps this column in a signed 32-bit integer: anything at or above 1<<31
// fails to encode.
const systemRetryEventVersionBase uint32 = 1 << 30

// systemRelaunchVersionStride is how far each system relaunch moves the versions of an
// attempt's plugin events. The relaunched resource goes through the same phases under the
// same attempt number while its plugin counts from zero again, so without the offset its
// events would be dropped as duplicates of the ones the previous launch published.
const systemRelaunchVersionStride uint32 = 1 << 16

// actionEventVersion returns the version a plugin phase is published under. It stays below
// systemRetryEventVersionBase, which identifies the system-retry events.
func actionEventVersion(taskAction *flyteorgv1.TaskAction, pluginVersion uint32) uint32 {
	version := uint64(taskAction.Status.SystemRetries)*uint64(systemRelaunchVersionStride) + uint64(pluginVersion)
	return uint32(min(version, uint64(systemRetryEventVersionBase-1)))
}

// isSystemRetryableFailure reports whether the plugin transition is a
// PhaseRetryableFailure with kind=SYSTEM (as produced by PhaseInfoSystemRetryableFailure).
func isSystemRetryableFailure(phaseInfo pluginsCore.PhaseInfo) bool {
	if phaseInfo.Phase() != pluginsCore.PhaseRetryableFailure {
		return false
	}
	execErr := phaseInfo.Err()
	return execErr != nil && execErr.GetKind() == core.ExecutionError_SYSTEM
}

func systemErrorFromPhaseInfo(phaseInfo pluginsCore.PhaseInfo) error {
	if execErr := phaseInfo.Err(); execErr != nil {
		return fmt.Errorf("[%s] %s", execErr.GetCode(), execErr.GetMessage())
	}
	return fmt.Errorf("system retryable failure")
}

func (r *TaskActionReconciler) maxSystemFailures() uint32 {
	if r.MaxSystemFailures == 0 {
		return DefaultMaxSystemFailures
	}
	return r.MaxSystemFailures
}

// requeueDuration is how long to wait before reconciling a running TaskAction
// again. Any non-positive value falls back to TaskActionDefaultRequeueDuration.
// It is also the cache reservation heartbeat requested from cache_service; see
// cacheReservationHeartbeat for what that does and does not guarantee.
func (r *TaskActionReconciler) requeueDuration() time.Duration {
	if r.RequeueDuration <= 0 {
		return TaskActionDefaultRequeueDuration
	}
	return r.RequeueDuration
}

func (r *TaskActionReconciler) now() time.Time {
	if r.Clock != nil {
		return r.Clock.Now()
	}
	return time.Now()
}

// mutateTaskActionState updates the CR state only when the Put/Reset is called by plugin in this reconcile round
func mutateTaskActionState(taskAction *flyteorgv1.TaskAction, stateMgr *plugin.PluginStateManager) {
	state, stateVersion, stateWritten := stateMgr.GetNewState()
	if stateWritten {
		taskAction.Status.PluginState = state
		taskAction.Status.PluginStateVersion = stateVersion
	}
}

// taskTimeouts are the time bounds a task template declares. Zero means unbounded.
type taskTimeouts struct {
	// queued bounds how long one attempt may wait to leave the queue, from the moment it
	// is queued (TaskMetadata.timeouts.queued_timeout).
	queued time.Duration
	// maxRuntime bounds one attempt, from the moment it is seen Running (TaskMetadata.timeout).
	maxRuntime time.Duration
	// deadline bounds the whole action, from when it was first queued to a terminal
	// phase, across every attempt (TaskMetadata.timeouts.deadline).
	deadline time.Duration
}

// timeoutsFromTaskTemplate reads the per-attempt queued timeout and max runtime, and the action deadline.
func timeoutsFromTaskTemplate(data []byte) (taskTimeouts, error) {
	if len(data) == 0 {
		return taskTimeouts{}, nil
	}

	taskTemplate := &core.TaskTemplate{}
	if err := proto.Unmarshal(data, taskTemplate); err != nil {
		return taskTimeouts{}, fmt.Errorf("unmarshal task template: %w", err)
	}

	queued, err := nonNegativeDuration(taskTemplate.GetMetadata().GetTimeouts().GetQueuedTimeout())
	if err != nil {
		return taskTimeouts{}, fmt.Errorf("invalid queued timeout: %w", err)
	}
	maxRuntime, err := nonNegativeDuration(taskTemplate.GetMetadata().GetTimeout())
	if err != nil {
		return taskTimeouts{}, fmt.Errorf("invalid task timeout: %w", err)
	}
	deadline, err := nonNegativeDuration(taskTemplate.GetMetadata().GetTimeouts().GetDeadline())
	if err != nil {
		return taskTimeouts{}, fmt.Errorf("invalid task deadline: %w", err)
	}
	return taskTimeouts{queued: queued, maxRuntime: maxRuntime, deadline: deadline}, nil
}

// nonNegativeDuration converts an optional proto duration, treating nil as zero.
func nonNegativeDuration(d *durationpb.Duration) (time.Duration, error) {
	if d == nil {
		return 0, nil
	}
	if err := d.CheckValid(); err != nil {
		return 0, err
	}
	if d.AsDuration() < 0 {
		return 0, fmt.Errorf("duration must not be negative")
	}
	return d.AsDuration(), nil
}

// retryBackoffFromTaskTemplate reads TaskMetadata.retries.backoff — the pacing between user retries.
func retryBackoffFromTaskTemplate(data []byte) (*core.Backoff, error) {
	if len(data) == 0 {
		return nil, nil
	}

	taskTemplate := &core.TaskTemplate{}
	if err := proto.Unmarshal(data, taskTemplate); err != nil {
		return nil, fmt.Errorf("unmarshal task template: %w", err)
	}
	return taskTemplate.GetMetadata().GetRetries().GetBackoff(), nil
}

// validateRetryBackoff enforces the Backoff contract from flyteidl2/core/literals.proto:
// non-negative durations, a finite factor >= 1, and a cap whenever factor > 1.
func validateRetryBackoff(backoff *core.Backoff) error {
	if backoff == nil {
		return nil
	}
	if base := backoff.GetBase(); base != nil && (base.CheckValid() != nil || base.AsDuration() < 0) {
		return fmt.Errorf("invalid retry backoff: base must be a non-negative duration, got %v", base)
	}
	if limit := backoff.GetCap(); limit != nil && (limit.CheckValid() != nil || limit.AsDuration() < 0) {
		return fmt.Errorf("invalid retry backoff: cap must be a non-negative duration, got %v", limit)
	}
	if backoff.Factor != nil {
		factor := backoff.GetFactor()
		if math.IsNaN(factor) || math.IsInf(factor, 0) || factor < 1 {
			return fmt.Errorf("invalid retry backoff: factor must be a finite number >= 1, got %v", factor)
		}
		if factor > 1 && backoff.GetCap() == nil {
			return fmt.Errorf("invalid retry backoff: cap is required when factor > 1")
		}
	}
	return nil
}

// retryBackoffDelay is how long the retry-th user retry (0-indexed) waits before it
// launches: min(base * factor**retry, cap), the formula the SDKs document for
// Backoff. A factor at or below 1 (or none) keeps the delay constant. The backoff has
// already passed validateRetryBackoff, so a growing delay always has a cap.
func retryBackoffDelay(backoff *core.Backoff, retry uint32) time.Duration {
	base := backoff.GetBase()
	if base == nil || base.CheckValid() != nil || base.AsDuration() <= 0 {
		return 0
	}
	seconds := base.AsDuration().Seconds()
	if factor := backoff.GetFactor(); factor > 1 {
		seconds *= math.Pow(factor, float64(retry))
	}
	if limit := backoff.GetCap(); limit != nil && limit.CheckValid() == nil {
		seconds = math.Min(seconds, limit.AsDuration().Seconds())
	}
	return time.Duration(seconds * float64(time.Second))
}

// scheduleNextAttempt stamps Status.NextAttemptAt for the retry replacing a failed
// attempt, per the task's retry backoff. failedAttempts is how many attempts have
// failed so far, so the retry being scheduled is the (failedAttempts-1)-th, 0-indexed.
// Without a backoff, or with one the proto contract rejects, the retry launches at
// once: an executor upgrade must not fail an in-flight action over its pacing.
func (r *TaskActionReconciler) scheduleNextAttempt(
	ctx context.Context,
	taskAction *flyteorgv1.TaskAction,
	failedAttempts uint32,
) {
	taskAction.Status.NextAttemptAt = nil
	taskAction.Status.AttemptInitializedAt = nil
	queuedAt := metav1.NewTime(r.now())
	taskAction.Status.AttemptQueuedAt = &queuedAt
	backoff, err := retryBackoffFromTaskTemplate(taskAction.Spec.TaskTemplate)
	if err == nil {
		err = validateRetryBackoff(backoff)
	}
	if err != nil {
		log.FromContext(ctx).Error(err, "ignoring the retry backoff, retrying without delay")
		return
	}
	if delay := retryBackoffDelay(backoff, failedAttempts-1); delay > 0 {
		nextAttemptAt := metav1.NewTime(queuedAt.Add(delay))
		taskAction.Status.NextAttemptAt = &nextAttemptAt
		// The queue budget starts when this retry may launch, after its backoff.
		taskAction.Status.AttemptQueuedAt = &nextAttemptAt
	}
}

// backoffRemaining is how long a retried attempt still has to wait before it may launch.
func (r *TaskActionReconciler) backoffRemaining(taskAction *flyteorgv1.TaskAction) time.Duration {
	if taskAction.Status.NextAttemptAt == nil {
		return 0
	}
	return taskAction.Status.NextAttemptAt.Sub(r.now())
}

// taskAttemptDeadline return the deadline of current attempt
func taskAttemptDeadline(taskAction *flyteorgv1.TaskAction, maxRuntime time.Duration) (time.Time, bool) {
	if maxRuntime <= 0 || taskAction.Status.AttemptStartedAt == nil {
		return time.Time{}, false
	}
	return taskAction.Status.AttemptStartedAt.Add(maxRuntime), true
}

func taskAttemptQueuedDeadline(taskAction *flyteorgv1.TaskAction, queuedTimeout time.Duration) (time.Time, bool) {
	if queuedTimeout <= 0 || taskAction.Status.AttemptQueuedAt == nil ||
		taskAction.Status.AttemptStartedAt != nil || taskAction.Status.AttemptInitializedAt != nil ||
		!isQueuedPluginPhase(taskAction.Status.PluginPhase) {
		return time.Time{}, false
	}
	return taskAction.Status.AttemptQueuedAt.Add(queuedTimeout), true
}

func isQueuedPluginPhase(phase string) bool {
	switch phase {
	case "",
		pluginsCore.PhaseNotReady.String(),
		pluginsCore.PhaseQueued.String(),
		pluginsCore.PhaseWaitingForResources.String(),
		pluginsCore.PhaseWaitingForCache.String():
		return true
	default:
		return false
	}
}

func isQueuedPhase(phase pluginsCore.Phase) bool {
	switch phase {
	case pluginsCore.PhaseNotReady,
		pluginsCore.PhaseQueued,
		pluginsCore.PhaseWaitingForResources,
		pluginsCore.PhaseWaitingForCache:
		return true
	default:
		return false
	}
}

func isLaunchedPluginPhase(phase string) bool {
	switch phase {
	case pluginsCore.PhaseQueued.String(),
		pluginsCore.PhaseInitializing.String(),
		pluginsCore.PhaseRunning.String():
		return true
	default:
		return false
	}
}

// initializingMissedQueuedDeadline reports whether the plugin shows that the attempt left the queue after its
// deadline. Only a time from before the poll can: a plugin that does not know when its resource changed phase
// (Dask, Ray, Spark and clustered) stamps the poll itself, which says nothing about when the resource initialized.
func initializingMissedQueuedDeadline(info pluginsCore.PhaseInfo, deadline, now, polledAt time.Time) bool {
	if info.Phase() != pluginsCore.PhaseInitializing || now.Before(deadline) {
		return false
	}
	taskInfo := info.Info()
	if taskInfo == nil || taskInfo.OccurredAt == nil || !taskInfo.OccurredAt.Before(polledAt) {
		return false
	}
	return taskInfo.OccurredAt.After(deadline)
}

// actionDeadline returns the absolute deadline of the whole action. It is anchored
// on the TaskAction's creation, the moment the action was first queued, because
// the TaskAction lives across every attempt of the action.
func actionDeadline(taskAction *flyteorgv1.TaskAction, deadline time.Duration) (time.Time, bool) {
	if deadline <= 0 || taskAction.CreationTimestamp.IsZero() {
		return time.Time{}, false
	}
	return taskAction.CreationTimestamp.Add(deadline), true
}

// effectiveDeadline returns whichever of the attempt's max runtime and the action
// deadline expires first.
func effectiveDeadline(taskAction *flyteorgv1.TaskAction, timeouts taskTimeouts) (time.Time, bool) {
	attemptEnd, hasAttemptEnd := taskAttemptDeadline(taskAction, timeouts.maxRuntime)
	actionEnd, hasActionEnd := actionDeadline(taskAction, timeouts.deadline)
	switch {
	case hasAttemptEnd && hasActionEnd:
		if actionEnd.Before(attemptEnd) {
			return actionEnd, true
		}
		return attemptEnd, true
	case hasActionEnd:
		return actionEnd, true
	default:
		return attemptEnd, hasAttemptEnd
	}
}

// isDeadlineTimeout reports whether the pending timeout in Status.TimeoutAt was the
// action deadline rather than the attempt's max runtime. TimeoutAt holds the earlier
// of the two, so it reached the action deadline only if the deadline fired.
func isDeadlineTimeout(taskAction *flyteorgv1.TaskAction, timeouts taskTimeouts) bool {
	actionEnd, ok := actionDeadline(taskAction, timeouts.deadline)
	return ok && taskAction.Status.TimeoutAt != nil && !taskAction.Status.TimeoutAt.Time.Before(actionEnd)
}

// backoffRequeue is the requeue for a retry still waiting out its backoff, cut short
// by the action deadline: a backoff must not carry the action past its deadline.
func (r *TaskActionReconciler) backoffRequeue(
	taskAction *flyteorgv1.TaskAction,
	timeouts taskTimeouts,
	remaining time.Duration,
) ctrl.Result {
	if actionEnd, ok := actionDeadline(taskAction, timeouts.deadline); ok {
		if untilDeadline := actionEnd.Sub(r.now()); untilDeadline < remaining {
			remaining = untilDeadline
		}
	}
	if remaining <= 0 {
		return ctrl.Result{Requeue: true}
	}
	return ctrl.Result{RequeueAfter: remaining}
}

// timeoutAwareRequeue is called whenever the controller is going to requeue a CR
func (r *TaskActionReconciler) timeoutAwareRequeue(
	taskAction *flyteorgv1.TaskAction,
	timeouts taskTimeouts,
) ctrl.Result {
	requeueAfter := r.requeueDuration()
	// Nothing happens while a retry waits out its backoff, so come back when it ends.
	if remaining := r.backoffRemaining(taskAction); remaining > 0 {
		requeueAfter = remaining
	}
	deadline, ok := effectiveDeadline(taskAction, timeouts)
	// A queued attempt is also due when its queue budget ends.
	queuedDeadline, queued := taskAttemptQueuedDeadline(taskAction, timeouts.queued)
	if queued && (!ok || queuedDeadline.Before(deadline)) {
		deadline, ok = queuedDeadline, true
	}
	// No timeout set for the action, we can requeue directly
	if !ok {
		return ctrl.Result{RequeueAfter: requeueAfter}
	}

	untilDeadline := deadline.Sub(r.now())
	if untilDeadline <= 0 {
		return ctrl.Result{Requeue: true}
	}
	// We must make sure the requeue interval not exceeding the timeout timestampt
	if untilDeadline < requeueAfter {
		requeueAfter = untilDeadline
	}
	return ctrl.Result{RequeueAfter: requeueAfter}
}

// attemptOverran reports whether the attempt's deadline has passed without a
// result that provably predates it.
func attemptOverran(info pluginsCore.PhaseInfo, deadline, now time.Time) bool {
	if now.Before(deadline) {
		return false
	}
	if !info.Phase().IsTerminal() {
		return true
	}
	taskInfo := info.Info()
	if taskInfo == nil || taskInfo.OccurredAt == nil || taskInfo.OccurredAt.IsZero() {
		return true
	}
	return taskInfo.OccurredAt.After(deadline)
}

// getPhaseLastTransitionTime return the last transition time of a phase
func getPhaseLastTransitionTime(
	taskAction *flyteorgv1.TaskAction,
	phase flyteorgv1.TaskActionConditionReason,
) (time.Time, bool) {
	for i := len(taskAction.Status.PhaseHistory) - 1; i >= 0; i-- {
		transition := taskAction.Status.PhaseHistory[i]
		if transition.Phase != string(phase) {
			continue
		}
		if transition.OccurredAt.IsZero() {
			return time.Time{}, false
		}
		return transition.OccurredAt.Time, true
	}
	return time.Time{}, false
}

// emitK8sEvent emits event as Kubernetes Event on taskAction when K8sEventMode
// selects it. The event carries the action context in annotations, so it is created
// directly and bypasses the recorder's aggregation. AlreadyExists means an earlier
// reconcile emitted the same action event, so it is skipped. A failure that a retry
// can fix is returned, so the reconcile requeues. A failure that a retry cannot fix
// is logged and the event is dropped.
func (r *TaskActionReconciler) emitK8sEvent(
	ctx context.Context,
	taskAction *flyteorgv1.TaskAction,
	event *workflow.ActionEvent,
	prevPhase common.ActionPhase,
) error {
	if !shouldEmitK8sEvent(r.K8sEventMode, event, prevPhase) {
		return nil
	}
	logger := log.FromContext(ctx).WithValues("action", event.GetId().GetName())
	ev, err := buildActionEventK8s(taskAction, event, r.reportingInstance)
	if err != nil {
		// A retry builds the same Event and fails the same way.
		logger.Error(err, "failed to build action k8s event")
		return nil
	}
	err = r.Create(ctx, ev)
	switch {
	case err == nil:
		r.metrics.recordK8sEventCreate(ctx, k8sEventCreated, "")
		return nil
	case apierrors.IsAlreadyExists(err):
		r.metrics.recordK8sEventCreate(ctx, k8sEventAlreadyExists, "")
		logger.V(1).Info("action k8s event already exists", "event", ev.Name)
		return nil
	case isPermanentK8sEventError(err):
		r.metrics.recordK8sEventCreate(ctx, k8sEventDropped, k8sEventFailureReason(err))
		logger.Error(err, "failed to create action k8s event, dropping it", "event", ev.Name)
		return nil
	default:
		r.metrics.recordK8sEventCreate(ctx, k8sEventFailed, k8sEventFailureReason(err))
		return fmt.Errorf("create k8s event %s: %w", ev.Name, err)
	}
}

// isPermanentK8sEventError reports whether a retry of the create fails the same way:
// an invalid Event, missing RBAC, or a namespace that is being deleted. Returning
// these would block the action, or its finalizer, until someone fixes the cause.
func isPermanentK8sEventError(err error) bool {
	return apierrors.IsInvalid(err) || apierrors.IsBadRequest(err) || apierrors.IsForbidden(err)
}

// recordAttemptStart anchors the attempt clock the first time this attempt is
// seen Running.
func (r *TaskActionReconciler) recordAttemptStart(
	ctx context.Context,
	taskAction *flyteorgv1.TaskAction,
	info pluginsCore.PhaseInfo,
	isCRPhaseRunning bool,
) error {
	// Skip if startedAt already marked in CR
	if taskAction.Status.AttemptStartedAt != nil {
		return nil
	}
	isPluginPhaseRunning := info.Phase() == pluginsCore.PhaseRunning
	// Skip if the plugin state and CR state is not in running phase yet
	if !isPluginPhaseRunning && !isCRPhaseRunning {
		return nil
	}

	var markedPhaseRunningTime time.Time
	var isMarkedRunning bool
	startedAt := r.now()
	if isPluginPhaseRunning {
		// Plugin phase turned into running but haven't marked CR started at, so we mark CR running here
		if taskInfo := info.Info(); taskInfo != nil && taskInfo.OccurredAt != nil && !taskInfo.OccurredAt.IsZero() {
			markedPhaseRunningTime, isMarkedRunning = *taskInfo.OccurredAt, true
		}
	} else {
		// This is for backward compatible. For the users upgrade the backend while CR's are still running,
		// we should make sure those CR's startedAt are marked too.
		markedPhaseRunningTime, isMarkedRunning = getPhaseLastTransitionTime(taskAction, flyteorgv1.ConditionReasonExecuting)
	}

	// Make sure the running phase time comes after queued time
	markedPhaseQueuedTime, isMarkedQueued := getPhaseLastTransitionTime(taskAction, flyteorgv1.ConditionReasonQueued)
	if isMarkedRunning && isMarkedQueued && !markedPhaseRunningTime.Before(markedPhaseQueuedTime) {
		startedAt = markedPhaseRunningTime
	}

	// Persisted startedAt into CRD
	return r.persistAttemptStartedAt(ctx, taskAction, startedAt)
}

// ensureAttemptQueuedAt stamps when the attempt was queued. The stamp lives on the TaskAction in memory and is saved
// by the status write that ends the reconcile. A reconcile that fails before that write, such as one whose event
// cannot be published, works out the time again from what is already saved: the action's creation, the retry's
// launch time or the phase history. An outage of the event service therefore does not move the clock.
func (r *TaskActionReconciler) ensureAttemptQueuedAt(
	taskAction *flyteorgv1.TaskAction,
	retryLaunchableAt *metav1.Time,
) {
	if taskAction.Status.AttemptQueuedAt != nil || !isQueuedPluginPhase(taskAction.Status.PluginPhase) {
		return
	}
	queuedAt, ok := getPhaseLastTransitionTime(taskAction, flyteorgv1.ConditionReasonQueued)
	if retryLaunchableAt != nil {
		// A retry scheduled before queue budgets were recorded: its backoff is not queue wait.
		queuedAt, ok = retryLaunchableAt.Time, true
	}
	if !ok {
		queuedAt = r.now()
		if observedAttempts(taskAction) == 1 && !taskAction.CreationTimestamp.IsZero() {
			queuedAt = taskAction.CreationTimestamp.Time
		}
	}
	stampedAt := metav1.NewTime(queuedAt)
	taskAction.Status.AttemptQueuedAt = &stampedAt
}

func (r *TaskActionReconciler) recordAttemptQueuedFromPhase(
	taskAction *flyteorgv1.TaskAction,
	info pluginsCore.PhaseInfo,
) {
	if taskAction.Status.AttemptQueuedAt != nil || !isQueuedPhase(info.Phase()) {
		return
	}
	queuedAt := metav1.NewTime(r.now())
	if taskInfo := info.Info(); taskInfo != nil && taskInfo.OccurredAt != nil && !taskInfo.OccurredAt.IsZero() {
		queuedAt = metav1.NewTime(*taskInfo.OccurredAt)
	}
	taskAction.Status.AttemptQueuedAt = &queuedAt
}

// attemptClocksUnsaved reports whether this reconcile set a queue clock that is not saved yet.
func attemptClocksUnsaved(original, taskAction *flyteorgv1.TaskAction) bool {
	return (original.Status.AttemptQueuedAt == nil && taskAction.Status.AttemptQueuedAt != nil) ||
		(original.Status.AttemptInitializedAt == nil && taskAction.Status.AttemptInitializedAt != nil)
}

func (r *TaskActionReconciler) persistAttemptClocks(ctx context.Context, taskAction *flyteorgv1.TaskAction) error {
	return r.persistStatusWithRetry(ctx, taskAction, func(latest *flyteorgv1.TaskAction) {
		if latest.Status.AttemptQueuedAt == nil {
			latest.Status.AttemptQueuedAt = taskAction.Status.AttemptQueuedAt
		}
		if latest.Status.AttemptInitializedAt == nil {
			latest.Status.AttemptInitializedAt = taskAction.Status.AttemptInitializedAt
		}
		taskAction.Status.AttemptQueuedAt = latest.Status.AttemptQueuedAt
		taskAction.Status.AttemptInitializedAt = latest.Status.AttemptInitializedAt
	})
}

// recordAttemptInitialized anchors the first time the plugin reports the attempt initializing,
// unless it shows that happened after the queue deadline. The anchor is saved with the reconcile's
// status write, or on its own when that write fails: the stored phase then stays Queued, and without
// the anchor a later poll that lands after the deadline reads the outage as time spent queued.
func (r *TaskActionReconciler) recordAttemptInitialized(
	taskAction *flyteorgv1.TaskAction,
	info pluginsCore.PhaseInfo,
	timeouts taskTimeouts,
	polledAt time.Time,
) {
	if info.Phase() != pluginsCore.PhaseInitializing {
		return
	}
	deadline, ok := taskAttemptQueuedDeadline(taskAction, timeouts.queued)
	if !ok || initializingMissedQueuedDeadline(info, deadline, r.now(), polledAt) {
		return
	}
	initializedAt := metav1.NewTime(r.now())
	taskAction.Status.AttemptInitializedAt = &initializedAt
}

// persistAttemptStartedAt writes Status.AttemptStartedAt, keeping any value a
// concurrent reconcile already committed so the attempt clock cannot be pushed
// forward, and mirrors the winner back onto taskAction.
func (r *TaskActionReconciler) persistAttemptStartedAt(
	ctx context.Context,
	taskAction *flyteorgv1.TaskAction,
	startedAt time.Time,
) error {
	finalStartedAt := metav1.NewTime(startedAt)
	if err := r.persistStatusWithRetry(ctx, taskAction, func(latest *flyteorgv1.TaskAction) {
		if latest.Status.AttemptQueuedAt == nil {
			latest.Status.AttemptQueuedAt = taskAction.Status.AttemptQueuedAt
		}
		taskAction.Status.AttemptQueuedAt = latest.Status.AttemptQueuedAt
		if latest.Status.AttemptStartedAt == nil {
			latest.Status.AttemptStartedAt = &finalStartedAt
		}
		finalStartedAt = *latest.Status.AttemptStartedAt
	}); err != nil {
		return err
	}
	taskAction.Status.AttemptStartedAt = &finalStartedAt
	return nil
}

// markTimeoutPending records the deadline that expired, together with any plugin
// state this reconcile produced — one write, because losing that state would
// leave the subsequent Abort unable to find the resource it must tear down.
func (r *TaskActionReconciler) markTimeoutPending(
	ctx context.Context,
	taskAction *flyteorgv1.TaskAction,
	deadline time.Time,
	stateMgr *plugin.PluginStateManager,
) error {
	finalDeadline := metav1.NewTime(deadline)
	if err := r.persistStatusWithRetry(ctx, taskAction, func(latest *flyteorgv1.TaskAction) {
		if latest.Status.AttemptQueuedAt == nil {
			latest.Status.AttemptQueuedAt = taskAction.Status.AttemptQueuedAt
		}
		if latest.Status.TimeoutAt == nil {
			latest.Status.TimeoutAt = &finalDeadline
			latest.Status.PluginPhase = taskAction.Status.PluginPhase
		}
		finalDeadline = *latest.Status.TimeoutAt
		mutateTaskActionState(latest, stateMgr)
	}); err != nil {
		return err
	}

	taskAction.Status.TimeoutAt = &finalDeadline
	mutateTaskActionState(taskAction, stateMgr)
	return nil
}

// setAttemptTimeout ends the current attempt at deadline. Persisting
// Status.TimeoutAt first lets a later reconcile resume the cleanup.
func (r *TaskActionReconciler) setAttemptTimeout(
	ctx context.Context,
	taskAction, original *flyteorgv1.TaskAction,
	p pluginsCore.Plugin,
	tCtx pluginsCore.TaskExecutionContext,
	stateMgr *plugin.PluginStateManager,
	timeouts taskTimeouts,
	deadline time.Time,
) (ctrl.Result, error) {
	if err := r.markTimeoutPending(ctx, taskAction, deadline, stateMgr); err != nil {
		return ctrl.Result{}, err
	}
	*stateMgr = *plugin.NewPluginStateManager(taskAction.Status.PluginState, taskAction.Status.PluginStateVersion)
	return r.reconcileTimedOutAttempt(ctx, taskAction, original, p, tCtx, timeouts)
}

func (r *TaskActionReconciler) reconcileTimedOutAttempt(
	ctx context.Context,
	taskAction *flyteorgv1.TaskAction,
	original *flyteorgv1.TaskAction,
	p pluginsCore.Plugin,
	tCtx pluginsCore.TaskExecutionContext,
	timeouts taskTimeouts,
) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	currentAttempts := observedAttempts(taskAction)
	maxAttempts := tCtx.TaskExecutionMetadata().GetMaxAttempts()
	// The action deadline bounds every attempt, so once it fires nothing is retried.
	deadlineExceeded := isDeadlineTimeout(taskAction, timeouts)
	// Another attempt would wait for the same resources, so a resource wait is not retried.
	waitingForResources := taskAction.Status.AttemptStartedAt == nil &&
		taskAction.Status.PluginPhase == pluginsCore.PhaseWaitingForResources.String()
	willRetry := !deadlineExceeded && !waitingForResources && currentAttempts < maxAttempts

	// A serializable cache reservation has to survive the gap between tearing
	// this attempt down and the next one starting, or another action takes the
	// key mid-cleanup. Extend it before anything destructive so a failure here
	// costs nothing; a terminal timeout releases it further down instead.
	if willRetry {
		if err := r.maintainCacheReservation(ctx, taskAction, tCtx); err != nil {
			logger.Error(err, "failed to maintain cache reservation during timeout cleanup, will retry")
			return ctrl.Result{RequeueAfter: r.requeueDuration()}, nil
		}
	}

	if err := p.Abort(ctx, tCtx); err != nil {
		logger.Error(err, "failed to abort timed out task attempt, will retry")
		return ctrl.Result{RequeueAfter: r.requeueDuration()}, nil
	}
	if err := p.Finalize(ctx, tCtx); err != nil {
		logger.Error(err, "failed to finalize timed out task attempt, will retry")
		return ctrl.Result{RequeueAfter: r.requeueDuration()}, nil
	}

	deadline := taskAction.Status.TimeoutAt.Time
	timeoutCode := TaskExecutionTimedOutCode
	timeoutMessage := fmt.Sprintf(
		"task attempt %d exceeded its max runtime of %s",
		currentAttempts,
		timeouts.maxRuntime,
	)
	requeueReason := "restarting task after max-runtime timeout"
	if taskAction.Status.AttemptStartedAt == nil {
		timeoutMessage = fmt.Sprintf(
			"task attempt %d exceeded its queued timeout of %s",
			currentAttempts,
			timeouts.queued,
		)
		requeueReason = "restarting task after queued-timeout"
		if waitingForResources {
			timeoutMessage += " while waiting for resources"
		}
	}
	if deadlineExceeded {
		timeoutCode = TaskDeadlineExceededCode
		timeoutMessage = fmt.Sprintf(
			"task exceeded its deadline of %s across all attempts (attempt %d)",
			timeouts.deadline,
			currentAttempts,
		)
	}
	timeoutInfo := pluginsCore.PhaseInfoRetryableFailure(
		timeoutCode,
		timeoutMessage,
		&pluginsCore.TaskInfo{OccurredAt: &deadline},
	)

	if willRetry {
		// Publish TIMED_OUT for this attempt before advancing the status.
		timeoutEvent := r.buildActionEvent(ctx, taskAction, timeoutInfo)
		if err := r.recordEvent(ctx, taskAction, timeoutEvent, observedActionPhase(taskAction)); err != nil {
			logger.Error(err, "failed to persist timed out attempt event, will retry")
			return ctrl.Result{RequeueAfter: r.requeueDuration()}, nil
		}

		phaseInfo := pluginsCore.PhaseInfoNotReady(
			r.now(),
			pluginsCore.DefaultPhaseVersion,
			requeueReason,
		)
		taskAction.Status.Attempts = currentAttempts + 1
		taskAction.Status.AttemptStartedAt = nil
		taskAction.Status.TimeoutAt = nil
		taskAction.Status.PluginState = nil
		taskAction.Status.PluginStateVersion = 0
		r.scheduleNextAttempt(ctx, taskAction, currentAttempts)
		// Same rule as an in-place restart: a fresh attempt does not inherit
		// the previous one's system-failure count.
		taskAction.Status.SystemFailures = 0
		taskAction.Status.CacheStatus = observedCacheStatus(phaseInfo.Info())
		if err := r.applyTimeoutPhase(ctx, taskAction, original, phaseInfo); err != nil {
			return ctrl.Result{}, err
		}
		if remaining := r.backoffRemaining(taskAction); remaining > 0 {
			return r.backoffRequeue(taskAction, timeouts, remaining), nil
		}
		return ctrl.Result{Requeue: true}, nil
	}

	if err := r.releaseTaskCacheReservation(ctx, taskAction, tCtx); err != nil {
		logger.Error(err, "failed to release cache reservation after terminal timeout, will retry")
		return ctrl.Result{RequeueAfter: r.requeueDuration()}, nil
	}

	phaseInfo := pluginsCore.PhaseInfoFailed(
		pluginsCore.PhasePermanentFailure,
		timeoutInfo.Err(),
		timeoutInfo.Info(),
	)
	if err := r.applyTimeoutPhase(ctx, taskAction, original, phaseInfo); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.ensureTerminalLabels(ctx, taskAction); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

// applyTimeoutPhase maps phaseInfo onto the TaskAction and persists it, shared by
// the retry and terminal outcomes of a timeout so the two cannot drift.
func (r *TaskActionReconciler) applyTimeoutPhase(
	ctx context.Context,
	taskAction, original *flyteorgv1.TaskAction,
	phaseInfo pluginsCore.PhaseInfo,
) error {
	mapPhaseToConditions(taskAction, phaseInfo)
	taskAction.Status.PluginPhase = phaseInfo.Phase().String()
	taskAction.Status.PluginPhaseVersion = phaseInfo.Version()
	if actionSpec, _ := taskAction.Spec.GetActionSpec(); actionSpec != nil {
		taskAction.Status.StateJSON = createStateJSON(actionSpec, phaseInfo.Phase().String())
	}
	return r.updateTaskActionStatus(ctx, original, taskAction, phaseInfo)
}

// resetPluginResource clears the resource and clocks for a system relaunch.
func (r *TaskActionReconciler) resetPluginResource(
	ctx context.Context,
	taskAction *flyteorgv1.TaskAction,
	p pluginsCore.Plugin,
	tCtx pluginsCore.TaskExecutionContext,
) {
	if abortErr := p.Abort(ctx, tCtx); abortErr != nil {
		log.FromContext(ctx).Error(abortErr, "failed to abort during system-error reset", "plugin", p.GetID())
	}
	taskAction.Status.PluginState = nil
	taskAction.Status.PluginStateVersion = 0
	queuedAt := metav1.NewTime(r.now())
	taskAction.Status.AttemptQueuedAt = &queuedAt
	taskAction.Status.AttemptInitializedAt = nil
	taskAction.Status.AttemptStartedAt = nil
	queued := pluginsCore.PhaseInfoNotReady(queuedAt.Time, pluginsCore.DefaultPhaseVersion, systemRetryReason)
	mapPhaseToConditions(taskAction, queued)
	taskAction.Status.PluginPhase = queued.Phase().String()
	taskAction.Status.PluginPhaseVersion = queued.Version()
	if actionSpec, _ := taskAction.Spec.GetActionSpec(); actionSpec != nil {
		taskAction.Status.StateJSON = createStateJSON(actionSpec, queued.Phase().String())
	}
}

// recordSystemRetry publishes the system failure an attempt is about to be retried
// from, in place and under the same attempt number. The action is reported Queued,
// which is where the relaunch takes it, and the failure travels as a warning cluster
// event carrying the plugin's code and message, so it lands in the attempt's event
// stream where the user can read it. The attempt's logs ride along, so the pod that
// failed stays reachable from the event.
func (r *TaskActionReconciler) recordSystemRetry(
	ctx context.Context,
	taskAction *flyteorgv1.TaskAction,
	failure pluginsCore.PhaseInfo,
) error {
	occurredAt := r.now()
	failureInfo := failure.Info()
	if failureInfo != nil && failureInfo.OccurredAt != nil {
		occurredAt = *failureInfo.OccurredAt
	}
	info := &pluginsCore.TaskInfo{
		OccurredAt: &occurredAt,
		AdditionalReasons: []pluginsCore.ReasonInfo{{
			Reason:     systemErrorFromPhaseInfo(failure).Error(),
			OccurredAt: &occurredAt,
			KubernetesEvent: &pluginsCore.K8sEventMetadata{
				Type:   corev1.EventTypeWarning,
				Reason: failure.Err().GetCode(),
			},
		}},
	}
	if failureInfo != nil {
		info.Logs = failureInfo.Logs
		info.LogContext = failureInfo.LogContext
	}
	// The system-retry count places this retry within the reserved range: it holds until
	// the retry is persisted, so republishing after a failed status update lands on the
	// same row and stays idempotent, and it moves on with every retry after that. The
	// system-failure count would not do: it also counts Plugin.Handle errors, which publish
	// no event, and goes back to zero on a new attempt.
	queued := pluginsCore.PhaseInfoQueuedWithTaskInfo(occurredAt, pluginsCore.DefaultPhaseVersion, systemRetryReason, info)
	event := r.buildActionEvent(ctx, taskAction, queued)
	event.Version = systemRetryEventVersionBase + taskAction.Status.SystemRetries
	return r.recordEvent(ctx, taskAction, event, observedActionPhase(taskAction))
}

// nonRetryableErrorCodes are plugin error codes whose failures are deterministic:
// the same input produces the same error, so retrying cannot change the outcome.
// Note this only matches errors returned directly by a plugin; errors built from
// a failure phase go through systemErrorFromPhaseInfo, which flattens the code
// into the message text.
var nonRetryableErrorCodes = []stdErrors.ErrorCode{
	pluginserrors.BadTaskSpecification,
	pluginserrors.MetadataTooLarge,
	pluginserrors.AppleSiliconNotAvailable,
}

// nonRetryableCode reports the first non-retryable code found in err's cause chain.
func nonRetryableCode(err error) (stdErrors.ErrorCode, bool) {
	for _, code := range nonRetryableErrorCodes {
		if stdErrors.IsCausedBy(err, code) {
			return code, true
		}
	}
	return "", false
}

// recordSystemError increments Status.SystemFailures and either requeues for
// another attempt or, once the configured threshold is exceeded, converts the
// TaskAction to a permanent failure. Errors carrying a non-retryable code skip
// the counter entirely and fail immediately. It does not touch the underlying plugin
// resource — callers that observed a failure phase should invoke
// resetPluginResource first.
func (r *TaskActionReconciler) recordSystemError(
	ctx context.Context,
	taskAction *flyteorgv1.TaskAction,
	original *flyteorgv1.TaskAction,
	pluginID string,
	handleErr error,
	timeouts taskTimeouts,
) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	if code, ok := nonRetryableCode(handleErr); ok {
		logger.Error(handleErr, "non-retryable plugin error, failing TaskAction", "plugin", pluginID, "code", code)
		return r.finalizePermanentFailure(ctx, taskAction, original, &core.ExecutionError{
			Kind:    core.ExecutionError_USER,
			Code:    code,
			Message: handleErr.Error(),
		})
	}

	logger.Error(handleErr, "system error from plugin", "plugin", pluginID)
	if r.Recorder != nil {
		r.Recorder.Eventf(taskAction, nil, corev1.EventTypeWarning, string(FailedPluginHandle), "HandlingPlugin",
			"Plugin %q system error: %v", pluginID, handleErr)
	}

	taskAction.Status.SystemFailures++
	if taskAction.Status.SystemFailures > r.maxSystemFailures() {
		execErr := &core.ExecutionError{
			Kind:    core.ExecutionError_SYSTEM,
			Code:    MaxSystemFailuresExceededCode,
			Message: fmt.Sprintf("plugin %q failed with system error %d times: %v", pluginID, taskAction.Status.SystemFailures, handleErr),
		}
		return r.finalizePermanentFailure(ctx, taskAction, original, execErr)
	}

	if taskActionStatusChanged(original.Status, taskAction.Status) {
		// A lost increment keeps the count below the limit, and the task retries forever.
		if err := r.persistStatusWithRetry(ctx, taskAction, func(latest *flyteorgv1.TaskAction) {
			if taskAction.Status.SystemRetries != original.Status.SystemRetries {
				// A system relaunch also reset the attempt's phase and clocks.
				applyReconciledStatus(latest, taskAction)
				return
			}
			latest.Status.SystemFailures = taskAction.Status.SystemFailures
			latest.Status.SystemRetries = taskAction.Status.SystemRetries
			latest.Status.PluginState = taskAction.Status.PluginState
			latest.Status.PluginStateVersion = taskAction.Status.PluginStateVersion
			if latest.Status.AttemptQueuedAt == nil {
				latest.Status.AttemptQueuedAt = taskAction.Status.AttemptQueuedAt
			}
		}); err != nil {
			logger.Error(err, "failed to persist SystemFailures counter")
			return ctrl.Result{}, err
		}
	}
	return r.timeoutAwareRequeue(taskAction, timeouts), nil
}

// finalizePermanentFailure converts the TaskAction to a terminal PermanentFailure
// with the given ExecutionError and stamps GC labels.
func (r *TaskActionReconciler) finalizePermanentFailure(
	ctx context.Context,
	taskAction *flyteorgv1.TaskAction,
	original *flyteorgv1.TaskAction,
	execErr *core.ExecutionError,
) (ctrl.Result, error) {
	phaseInfo := pluginsCore.PhaseInfoFailed(pluginsCore.PhasePermanentFailure, execErr, nil)
	mapPhaseToConditions(taskAction, phaseInfo)
	taskAction.Status.PluginPhase = phaseInfo.Phase().String()
	taskAction.Status.PluginPhaseVersion = phaseInfo.Version()
	if updErr := r.updateTaskActionStatus(ctx, original, taskAction, phaseInfo); updErr != nil {
		return ctrl.Result{}, updErr
	}
	if isTerminal(taskAction) {
		if labelErr := r.ensureTerminalLabels(ctx, taskAction); labelErr != nil {
			return ctrl.Result{}, labelErr
		}
	}
	return ctrl.Result{}, nil
}

// NewTaskActionReconciler creates a new TaskActionReconciler. meterProvider is the
// executor's OTel meter provider (otelutils.GetMeterProvider(otelServiceName) in
// executor/setup.go). cache is the manager's cache (mgr.GetCache()); the active-by-phase
// gauge counts TaskActions straight from its indexer to avoid deep-copying every CRD.
// TaskAction CRD operations are timed inline at the call sites via metrics.recordK8sOp.
func NewTaskActionReconciler(
	c client.Client,
	scheme *runtime.Scheme,
	registry *plugin.Registry,
	dataStore *storage.DataStore,
	eventsClient workflowconnect.EventsProxyServiceClient,
	cluster string,
	meterProvider metric.MeterProvider,
	cache ctrlcache.Cache,
) *TaskActionReconciler {
	metrics, err := registerTaskActionMetrics(meterProvider, cachedPhaseCounter(cache))
	if err != nil {
		// Non-fatal: degrade to no custom metrics rather than failing controller setup.
		log.Log.Error(err, "failed to register TaskAction OTel metrics")
	}
	hostname, _ := os.Hostname()
	return &TaskActionReconciler{
		Client:         c,
		Scheme:         scheme,
		PluginRegistry: registry,
		DataStore:      dataStore,
		eventsClient:   eventsClient,
		eventBatcher:   newEventBatcher(eventsClient, otelutils.GetTracerProvider("executor")), // matches otelServiceName in executor/setup.go; noop until registered
		cluster:        cluster,
		metrics:        metrics,
		// Same reportingInstance client-go gives the Recorder from mgr.GetEventRecorder.
		reportingInstance: "taskaction-controller-" + hostname,
	}
}

// +kubebuilder:rbac:groups=flyte.org,resources=taskactions,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=flyte.org,resources=taskactions/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=flyte.org,resources=taskactions/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch;create;update;patch;delete

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
func (r *TaskActionReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	// Fetch the TaskAction instance
	taskAction := &flyteorgv1.TaskAction{}
	start := time.Now()
	err := r.Get(ctx, req.NamespacedName, taskAction)
	r.metrics.recordK8sOp(ctx, opGet, start, err)
	if err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	r.metrics.observeCRDSize(ctx, taskAction)

	// Please do NOT modify `originalTaskActionInstance` in the following code. This is for checking
	// if the TaskAction instance changes
	originalTaskActionInstance := taskAction.DeepCopy()

	// Handle deletion
	if !taskAction.DeletionTimestamp.IsZero() {
		return r.handleAbortAndFinalize(ctx, taskAction)
	}

	// Check terminal conditions -- short-circuit
	if isTerminal(taskAction) {
		if err := r.ensureTerminalLabels(ctx, taskAction); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, r.reconcileTerminalCleanup(ctx, taskAction)
	}

	// A recovered action reuses a prior run's result and must never execute, so this comes
	// before any per-type dispatch.
	if taskAction.Spec.RecoveredFrom != nil {
		return r.reconcileRecovered(ctx, taskAction, originalTaskActionInstance)
	}

	// Per-type dispatch. Conditions have no plugin and no pod; they reach
	// terminal state via Signal or timeout, so they bypass the plugin path
	// (including validateTaskAction, which requires taskType/taskTemplate).
	switch taskAction.Spec.ActionType {
	case flyteorgv1.ActionTypeCondition:
		return r.reconcileCondition(ctx, taskAction, originalTaskActionInstance)
	default: // "" or "task"
		return r.reconcileTask(ctx, taskAction, originalTaskActionInstance)
	}
}

// reconcileTask drives a plugin-backed task action. This is the pre-existing
// Reconcile body, extracted verbatim for per-action-type dispatch.
func (r *TaskActionReconciler) reconcileTask(
	ctx context.Context,
	taskAction *flyteorgv1.TaskAction,
	originalTaskActionInstance *flyteorgv1.TaskAction,
) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	// Validate spec fields and resolve plugin before adding the finalizer
	// If either fails, the resource is marked terminal and not requeued — no finalizer to clean up
	p, timeouts, reason, err := validateTaskAction(taskAction, r.PluginRegistry)
	if err != nil {
		logger.Error(err, "TaskAction validation failed")
		eventType := FailedValidation
		if reason == flyteorgv1.ConditionReasonPluginNotFound {
			eventType = FailedPluginResolve
		}
		r.Recorder.Eventf(taskAction, nil, corev1.EventTypeWarning, string(eventType), "ValidatingTaskAction", "%v", err)
		setCondition(taskAction, flyteorgv1.ConditionTypeFailed, metav1.ConditionTrue, reason, err.Error())
		setCondition(taskAction, flyteorgv1.ConditionTypeProgressing, metav1.ConditionFalse, reason, err.Error())
		start := time.Now()
		updErr := r.Status().Update(ctx, taskAction)
		r.metrics.recordK8sOp(ctx, opStatusUpdate, start, updErr)
		return ctrl.Result{}, updErr
	}

	// Ensure finalizer is present (once validation passes)
	if !controllerutil.ContainsFinalizer(taskAction, taskActionFinalizer) {
		controllerutil.AddFinalizer(taskAction, taskActionFinalizer)
		start := time.Now()
		updErr := r.Update(ctx, taskAction)
		r.metrics.recordK8sOp(ctx, opUpdate, start, updErr)
		if updErr != nil {
			logger.Error(updErr, "Failed to update TaskAction with finalizer")
			return ctrl.Result{}, updErr
		}
		return ctrl.Result{}, nil
	}

	// A retried attempt waits out its retry backoff before the plugin launches it,
	// unless the action deadline passes first: then it is timed out below instead.
	actionEnd, hasActionDeadline := actionDeadline(taskAction, timeouts.deadline)
	actionDeadlinePassed := hasActionDeadline && !r.now().Before(actionEnd)
	if remaining := r.backoffRemaining(taskAction); remaining > 0 && !actionDeadlinePassed {
		return r.backoffRequeue(taskAction, timeouts, remaining), nil
	}
	retryLaunchableAt := taskAction.Status.NextAttemptAt
	taskAction.Status.NextAttemptAt = nil

	// Build PluginStateManager from persisted state
	stateMgr := plugin.NewPluginStateManager(
		taskAction.Status.PluginState,
		taskAction.Status.PluginStateVersion,
	)

	// Build TaskExecutionContext
	tCtx, err := plugin.NewTaskExecutionContext(
		taskAction,
		r.DataStore,
		stateMgr,
		r.SecretManager,
		r.ResourceManager,
		r.CatalogClient,
	)
	if err != nil {
		logger.Error(err, "failed to build task execution context")
		return r.timeoutAwareRequeue(taskAction, timeouts), nil
	}

	r.ensureAttemptQueuedAt(taskAction, retryLaunchableAt)

	// A recorded deadline means an earlier reconcile already committed to ending
	// this attempt. Resume that cleanup rather than handling the plugin again.
	if taskAction.Status.TimeoutAt != nil {
		return r.reconcileTimedOutAttempt(
			ctx,
			taskAction,
			originalTaskActionInstance,
			p,
			tCtx,
			timeouts,
		)
	}
	// Past the action deadline, an attempt that has not launched anything yet (a new
	// action, or a retry that waited out its backoff) is timed out without being
	// launched. One that has goes through Handle first, so a result that finished
	// before the deadline still wins.
	if actionDeadlinePassed && len(taskAction.Status.PluginState) == 0 {
		return r.setAttemptTimeout(ctx, taskAction, originalTaskActionInstance, p, tCtx, stateMgr, timeouts, actionEnd)
	}
	alreadyRunning := taskAction.Status.PluginPhase == pluginsCore.PhaseRunning.String()

	// cacheShortCircuited is true when cache handling already decided the outcome,
	// either via cache hit or waiting on the reservation owner.
	var cacheShortCircuited bool
	deadline, hasDeadline := effectiveDeadline(taskAction, timeouts)
	transition, cacheShortCircuited, err := r.evaluateCacheBeforeExecution(ctx, taskAction, tCtx, alreadyRunning)
	if err != nil {
		logger.Error(err, "cache pre-execution handling failed")
		if attemptClocksUnsaved(originalTaskActionInstance, taskAction) {
			if persistErr := r.persistAttemptClocks(ctx, taskAction); persistErr != nil {
				return ctrl.Result{}, persistErr
			}
		}
		// Yield to the deadline if there is one: a cache that keeps failing must
		// not be able to hold an attempt open past its max runtime or deadline.
		if hasDeadline && !r.now().Before(deadline) {
			return r.setAttemptTimeout(ctx, taskAction, originalTaskActionInstance, p, tCtx, stateMgr, timeouts, deadline)
		}
		// Queued can be an adoption report even when its plugin state was not saved.
		if len(taskAction.Status.PluginState) > 0 || isLaunchedPluginPhase(taskAction.Status.PluginPhase) {
			timeouts.queued = 0
		} else if queuedDeadline, ok := taskAttemptQueuedDeadline(taskAction, timeouts.queued); ok && !r.now().Before(queuedDeadline) {
			return r.setAttemptTimeout(ctx, taskAction, originalTaskActionInstance, p, tCtx, stateMgr, timeouts, queuedDeadline)
		}
		return r.timeoutAwareRequeue(taskAction, timeouts), nil
	}
	// Even when cache handling short-circuits execution, we still continue through the
	// shared reconcile tail below so the derived transition updates conditions, status,
	// and emitted action events in the same way as the normal plugin path.

	// Invoke plugin.Handle only when cache handling did not short-circuit execution.
	var handleErr error
	// Saved plugin state alone does not mean the resource exists: a plugin can save state while
	// it waits to launch. It counts as launched once it has reported Queued or later.
	hasState := len(taskAction.Status.PluginState) > 0
	launched := hasState && isLaunchedPluginPhase(taskAction.Status.PluginPhase)
	if cacheShortCircuited && hasState {
		// A cache wait is not a report from the resource. Once the plugin has saved state a resource
		// may exist, and the wait cannot show that it is still queued. Leave the queue deadline out
		// of this reconcile, including its requeue, which would otherwise spin on the expired deadline.
		timeouts.queued = 0
	}
	polledAt := r.now()
	if !cacheShortCircuited {
		queuedDeadline, ok := taskAttemptQueuedDeadline(taskAction, timeouts.queued)
		if ok && !hasState && !isLaunchedPluginPhase(taskAction.Status.PluginPhase) && !polledAt.Before(queuedDeadline) {
			return r.setAttemptTimeout(
				ctx, taskAction, originalTaskActionInstance, p, tCtx, stateMgr, timeouts, queuedDeadline)
		}
		transition, handleErr = p.Handle(ctx, tCtx)
	}
	// A plugin's first Queued report only says that it launched or adopted its resource. An adopted
	// resource may have been running since before the deadline, so wait for the next poll.
	_, _, wroteState := stateMgr.GetNewState()
	firstReport := !cacheShortCircuited && !launched && wroteState &&
		transition.Info().Phase() == pluginsCore.PhaseQueued

	if handleErr == nil {
		r.recordAttemptQueuedFromPhase(taskAction, transition.Info())
		if err := r.recordAttemptStart(ctx, taskAction, transition.Info(), alreadyRunning); err != nil {
			return ctrl.Result{}, err
		}
		r.recordAttemptInitialized(taskAction, transition.Info(), timeouts, polledAt)
	}

	// Enforce the per-attempt max runtime and the action deadline. A Handle failure at or past the
	// deadline can no longer establish that the attempt finished in time, so it
	// ends the attempt too instead of consuming a system-failure retry.
	if hasDeadline {
		if overran := attemptOverran(transition.Info(), deadline, r.now()); overran {
			return r.setAttemptTimeout(ctx, taskAction, originalTaskActionInstance, p, tCtx, stateMgr, timeouts, deadline)
		}
	}

	if handleErr == nil && transition.Info().Phase() == pluginsCore.PhaseUndefined {
		// A cold cache has not observed the resource's phase yet.
		timeouts.queued = 0
		if newBytes, newVersion, written := stateMgr.GetNewState(); written &&
			(newVersion != taskAction.Status.PluginStateVersion || !bytes.Equal(newBytes, taskAction.Status.PluginState)) {
			if err := r.persistStatusWithRetry(ctx, taskAction, func(latest *flyteorgv1.TaskAction) {
				latest.Status.PluginState = newBytes
				latest.Status.PluginStateVersion = newVersion
			}); err != nil {
				return ctrl.Result{}, err
			}
		}
		return r.timeoutAwareRequeue(taskAction, timeouts), nil
	}

	if deadline, ok := taskAttemptQueuedDeadline(taskAction, timeouts.queued); ok && handleErr == nil {
		// A persisted queued phase can lag behind the resource after downtime
		// or a failed event publication. Check the plugin before ending the attempt.
		// The action deadline is enforced above, so it wins when both have passed.
		if isQueuedPhase(transition.Info().Phase()) && !firstReport && !r.now().Before(deadline) {
			// Saved with the timeout so a resumed cleanup knows the attempt was waiting for resources.
			taskAction.Status.PluginPhase = transition.Info().Phase().String()
			return r.setAttemptTimeout(ctx, taskAction, originalTaskActionInstance, p, tCtx, stateMgr, timeouts, deadline)
		}
		if initializingMissedQueuedDeadline(transition.Info(), deadline, r.now(), polledAt) {
			return r.setAttemptTimeout(ctx, taskAction, originalTaskActionInstance, p, tCtx, stateMgr, timeouts, deadline)
		}
	}

	if handleErr != nil {
		// The plugin could not report its current phase. Keep the system-error
		// retry cadence instead of requeueing on an unconfirmed queued deadline.
		timeouts.queued = 0
		return r.recordSystemError(ctx, taskAction, originalTaskActionInstance, p.GetID(), handleErr, timeouts)
	}

	if transition, err = r.finalizeCacheAfterExecution(ctx, taskAction, tCtx, transition, cacheShortCircuited); err != nil {
		logger.Error(err, "cache post-execution handling failed")
		if attemptClocksUnsaved(originalTaskActionInstance, taskAction) {
			if persistErr := r.persistAttemptClocks(ctx, taskAction); persistErr != nil {
				return ctrl.Result{}, persistErr
			}
		}
		return r.timeoutAwareRequeue(taskAction, timeouts), nil
	}

	// Map transition phase to TaskAction conditions
	phaseInfo := transition.Info()

	if !cacheShortCircuited && isSystemRetryableFailure(phaseInfo) {
		// The attempt is relaunched in place and nothing past this point reports
		// the failure that caused it: recordSystemError persists a counter and a
		// Kubernetes event on the TaskAction, not an action event. Publish it
		// first, so the user can read why the action went back to Queued. The
		// event only explains the retry, so a failure to publish is logged and
		// left behind: holding the attempt back for it would turn a missing
		// explanation into a stuck task.
		if err := r.recordSystemRetry(ctx, taskAction, phaseInfo); err != nil {
			logger.Error(err, "failed to publish system retry event, continuing with the retry")
		}
		// Spent whether or not the event went out: a skipped version costs nothing, a
		// reused one drops the next retry's event. recordSystemError persists it along
		// with the failure count.
		taskAction.Status.SystemRetries++
		r.resetPluginResource(ctx, taskAction, p, tCtx)
		return r.recordSystemError(
			ctx,
			taskAction,
			originalTaskActionInstance,
			p.GetID(),
			systemErrorFromPhaseInfo(phaseInfo),
			timeouts,
		)
	}

	// Whether the plugin asked for its resource to be deleted if this failure ends the task.
	// Read it before the retry block below, which rebuilds a final failure without the flag.
	cleanupOnFailure := phaseInfo.CleanupOnFailure()

	// In-place task restart on USER-kind retryable failure: bump Status.Attempts
	// and relaunch the pod under the same TaskAction.
	var restartAttempts uint32
	if !cacheShortCircuited && phaseInfo.Phase() == pluginsCore.PhaseRetryableFailure {
		currentAttempts := observedAttempts(taskAction)
		maxAttempts := tCtx.TaskExecutionMetadata().GetMaxAttempts()

		if currentAttempts < maxAttempts {
			restartedAt := r.now()
			// Abort (delete) the current pod before incrementing attempts.
			// tCtx was built with the current attempt number so Abort targets the right pod.
			if abortErr := p.Abort(ctx, tCtx); abortErr != nil {
				logger.Error(abortErr, "failed to abort pod during in-place restart")
			}
			// Track the new attempt count; applied to Status.Attempts after the stateMgr block.
			restartAttempts = currentAttempts + 1
			// Not a system failure (those returned above), so the new attempt starts with a
			// clean system-failure count.
			taskAction.Status.SystemFailures = 0
			r.scheduleNextAttempt(ctx, taskAction, currentAttempts)
			logger.Info("restarting task in-place",
				"attempt", currentAttempts+1, "maxAttempts", maxAttempts, "nextAttemptAt", taskAction.Status.NextAttemptAt)
			// The retry has no submitted resource yet, but its public action phase remains Queued.
			transition = pluginsCore.DoTransition(queuedForInPlaceRestart(phaseInfo, restartedAt))
			phaseInfo = transition.Info()
		} else {
			// All retries exhausted — convert to a permanent (terminal) failure.
			execErr := phaseInfo.Err()
			if execErr == nil {
				execErr = &core.ExecutionError{
					Kind:    core.ExecutionError_USER,
					Code:    "MaxRetriesExceeded",
					Message: fmt.Sprintf("task failed after %d attempt(s)", currentAttempts),
				}
			}
			transition = pluginsCore.DoTransition(pluginsCore.PhaseInfoFailed(pluginsCore.PhasePermanentFailure, execErr, phaseInfo.Info()))
			phaseInfo = transition.Info()
		}
	}
	// A pod still pulling its image or an evicted gang could start again after the task fails.
	// Delete the resource after the failure is recorded when the plugin requests cleanup.
	abortAfterFailure := !cacheShortCircuited && cleanupOnFailure && phaseInfo.Phase() == pluginsCore.PhasePermanentFailure
	mapPhaseToConditions(taskAction, phaseInfo)
	if abortAfterFailure {
		setCondition(taskAction, flyteorgv1.ConditionTypeCleanupPending, metav1.ConditionTrue,
			flyteorgv1.ConditionReasonPermanentFailure, "Plugin cleanup is pending.")
	}

	// Update StateJSON for observability
	actionSpec, _ := taskAction.Spec.GetActionSpec()
	if actionSpec != nil {
		taskAction.Status.StateJSON = createStateJSON(actionSpec, phaseInfo.Phase().String())
	}

	// Persist new PluginState
	if newBytes, newVersion, written := stateMgr.GetNewState(); written {
		taskAction.Status.PluginState = newBytes
		taskAction.Status.PluginStateVersion = newVersion
	}

	// If an in-place restart was triggered, increment attempts and clear plugin state so the
	// next reconcile starts fresh with PhaseNotReady and creates a new pod.
	if restartAttempts > 0 {
		taskAction.Status.Attempts = restartAttempts
		taskAction.Status.PluginState = nil
		taskAction.Status.PluginStateVersion = 0
		taskAction.Status.AttemptStartedAt = nil
		taskAction.Status.TimeoutAt = nil
	}

	taskAction.Status.PluginPhase = phaseInfo.Phase().String()
	taskAction.Status.PluginPhaseVersion = phaseInfo.Version()
	taskAction.Status.Attempts = observedAttempts(taskAction)
	taskAction.Status.CacheStatus = observedCacheStatus(phaseInfo.Info())

	if err := r.updateTaskActionStatus(ctx, originalTaskActionInstance, taskAction, phaseInfo); err != nil {
		// Only a queue budget makes the first report matter, so a task without one behaves as before.
		if firstReport && timeouts.queued > 0 {
			r.keepLaunchProgress(ctx, taskAction)
		}
		return ctrl.Result{}, err
	}

	// If the TaskAction just became terminal, stamp GC labels
	if isTerminal(taskAction) {
		if err := r.ensureTerminalLabels(ctx, taskAction); err != nil {
			return ctrl.Result{}, err
		}
	}

	if abortAfterFailure {
		if err := r.reconcileTerminalCleanup(ctx, taskAction); err != nil {
			return ctrl.Result{}, err
		}
	}

	return r.timeoutAwareRequeue(taskAction, timeouts), nil
}

// ensureTerminalLabels adds GC-related labels to a terminal TaskAction if not already present.
// This is idempotent — if the labels are already set, it's a no-op.
// Uses a MergeFrom patch instead of a full Update to reduce conflict surface with concurrent reconciles.
func (r *TaskActionReconciler) ensureTerminalLabels(ctx context.Context, taskAction *flyteorgv1.TaskAction) error {
	labels := taskAction.GetLabels()
	if labels != nil && labels[LabelTerminationStatus] == LabelValueTerminated && labels[LabelCompletedTime] != "" {
		return nil // already labeled
	}

	patch := client.MergeFrom(taskAction.DeepCopy())

	if labels == nil {
		labels = make(map[string]string)
	}
	labels[LabelTerminationStatus] = LabelValueTerminated
	labels[LabelCompletedTime] = terminalTransitionTime(taskAction).Format(labelTimeFormat)
	taskAction.SetLabels(labels)

	if err := r.Patch(ctx, taskAction, patch); err != nil {
		log.FromContext(ctx).Error(err, "failed to set terminal labels on TaskAction")
		return err
	}
	return nil
}

func (r *TaskActionReconciler) reconcileTerminalCleanup(
	ctx context.Context,
	taskAction *flyteorgv1.TaskAction,
) error {
	if !meta.IsStatusConditionTrue(taskAction.Status.Conditions, string(flyteorgv1.ConditionTypeCleanupPending)) {
		return nil
	}
	p, err := r.PluginRegistry.ResolvePlugin(taskAction.Spec.TaskType)
	if err != nil {
		log.FromContext(ctx).Error(err, "cannot resolve terminal cleanup plugin; resources may need manual cleanup")
		return nil
	}
	stateMgr := plugin.NewPluginStateManager(taskAction.Status.PluginState, taskAction.Status.PluginStateVersion)
	tCtx, err := plugin.NewTaskExecutionContext(
		taskAction, r.DataStore, stateMgr, r.SecretManager, r.ResourceManager, r.CatalogClient,
	)
	if err != nil {
		log.FromContext(ctx).Error(err, "failed to build terminal cleanup context; resources may need manual cleanup")
		return nil
	}
	if err := p.Abort(ctx, tCtx); err != nil {
		return fmt.Errorf("plugin cleanup failed: %w", err)
	}
	if err := r.persistStatusWithRetry(ctx, taskAction, func(latest *flyteorgv1.TaskAction) {
		meta.RemoveStatusCondition(&latest.Status.Conditions, string(flyteorgv1.ConditionTypeCleanupPending))
	}); err != nil {
		return err
	}
	meta.RemoveStatusCondition(&taskAction.Status.Conditions, string(flyteorgv1.ConditionTypeCleanupPending))
	return nil
}

// handleAbortAndFinalize handles the deletion of a TaskAction by aborting and finalizing the plugin.
func (r *TaskActionReconciler) handleAbortAndFinalize(ctx context.Context, taskAction *flyteorgv1.TaskAction) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	if !controllerutil.ContainsFinalizer(taskAction, taskActionFinalizer) {
		return ctrl.Result{}, nil
	}

	p, err := r.PluginRegistry.ResolvePlugin(taskAction.Spec.TaskType)
	if err != nil {
		logger.Info("Cannot resolve plugin for abort/finalize, removing finalizer", "error", err)
		return r.removeFinalizer(ctx, taskAction)
	}
	terminal := isTerminal(taskAction)
	if terminal {
		if err := r.reconcileTerminalCleanup(ctx, taskAction); err != nil {
			logger.Error(err, "terminal cleanup failed during finalization; resources may need manual cleanup")
		}
	}

	stateMgr := plugin.NewPluginStateManager(
		taskAction.Status.PluginState,
		taskAction.Status.PluginStateVersion,
	)

	tCtx, err := plugin.NewTaskExecutionContext(
		taskAction, r.DataStore, stateMgr, r.SecretManager, r.ResourceManager, r.CatalogClient,
	)
	if err != nil {
		logger.Error(err, "failed to build context for abort/finalize")
		r.Recorder.Eventf(taskAction, nil, corev1.EventTypeWarning, "FinalizationSkipped", "FinalizingTaskAction",
			"Could not build task execution context; skipping Abort/Finalize. Underlying resources may need manual cleanup: %v", err)
		return r.removeFinalizer(ctx, taskAction)
	}

	// A terminal action already has its outcome; aborting it would report it as ABORTED.
	if !terminal {
		if err := p.Abort(ctx, tCtx); err != nil {
			logger.Error(err, "plugin Abort failed, will retry")
			return ctrl.Result{RequeueAfter: r.requeueDuration()}, nil
		}
	}

	if err := p.Finalize(ctx, tCtx); err != nil {
		logger.Error(err, "plugin Finalize failed, will retry")
		return ctrl.Result{RequeueAfter: r.requeueDuration()}, nil
	}

	if cacheCfg, ok, err := buildTaskCacheConfig(ctx, taskAction, tCtx); err != nil {
		logger.Error(err, "failed to build cache config for finalization cleanup")
	} else if ok {
		if err := r.releaseCacheReservation(ctx, cacheCfg); err != nil {
			logger.Error(err, "failed to release cache reservation during finalization cleanup")
		}
	}

	if terminal {
		return r.removeFinalizer(ctx, taskAction)
	}

	abortTime := time.Now()
	abortPhaseInfo := pluginsCore.PhaseInfoAborted(abortTime, pluginsCore.DefaultPhaseVersion, "aborted")
	actionEvent := r.buildActionEvent(ctx, taskAction, abortPhaseInfo)
	// buildActionEvent derives UpdatedTime from PhaseHistory, which doesn't include the
	// abort transition. Override it so mergeEvents uses the actual abort time as end_time.
	actionEvent.UpdatedTime = timestamppb.New(abortTime)
	if err := r.recordEvent(ctx, taskAction, actionEvent, observedActionPhase(taskAction)); err != nil {
		logger.Error(err, "failed to emit abort event, will retry")
		return ctrl.Result{RequeueAfter: r.requeueDuration()}, nil
	}

	return r.removeFinalizer(ctx, taskAction)
}

func (r *TaskActionReconciler) removeFinalizer(ctx context.Context, taskAction *flyteorgv1.TaskAction) (ctrl.Result, error) {
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latest := &flyteorgv1.TaskAction{}
		start := time.Now()
		getErr := r.Get(ctx, client.ObjectKeyFromObject(taskAction), latest)
		r.metrics.recordK8sOp(ctx, opGet, start, getErr)
		if getErr != nil {
			return client.IgnoreNotFound(getErr)
		}
		if latest.UID != taskAction.UID {
			return nil
		}
		if !controllerutil.RemoveFinalizer(latest, taskActionFinalizer) {
			return nil
		}
		start = time.Now()
		updErr := r.Update(ctx, latest)
		r.metrics.recordK8sOp(ctx, opUpdate, start, updErr)
		return updErr
	})
	return ctrl.Result{}, err
}

// updateTaskActionStatus updates the TaskAction status only when the status has changed,
// avoiding unnecessary API calls for unchanged state.
func (r *TaskActionReconciler) updateTaskActionStatus(
	ctx context.Context,
	oldTaskAction, newTaskAction *flyteorgv1.TaskAction,
	phaseInfo pluginsCore.PhaseInfo,
) (updateErr error) {
	logger := log.FromContext(ctx)
	defer func() {
		if updateErr == nil || !attemptClocksUnsaved(oldTaskAction, newTaskAction) {
			return
		}
		// An event or status outage must not restart the queue budget.
		if err := r.persistAttemptClocks(ctx, newTaskAction); err != nil {
			updateErr = errors.Join(updateErr, fmt.Errorf("persist queued clock: %w", err))
		}
	}()

	if !taskActionStatusChanged(oldTaskAction.Status, newTaskAction.Status) {
		return nil
	}

	actionEvent := r.buildActionEvent(ctx, newTaskAction, phaseInfo)
	if err := r.recordEvent(ctx, newTaskAction, actionEvent, observedActionPhase(oldTaskAction)); err != nil {
		r.Recorder.Eventf(
			newTaskAction,
			nil,
			corev1.EventTypeWarning,
			"ActionEventPublishFailed",
			"PublishingActionEvent",
			"Failed to record action event %q: %v",
			actionEvent.GetId().GetName(),
			err,
		)
		logger.Error(err, "failed to record action event", "action", actionEvent.GetId().GetName())
		return err
	}

	if err := r.persistStatusWithRetry(ctx, newTaskAction, func(latest *flyteorgv1.TaskAction) {
		applyReconciledStatus(latest, newTaskAction)
	}); err != nil {
		logger.Error(err, "Error updating status", "name", oldTaskAction.Name, "error", err, "TaskAction", newTaskAction)
		return err
	}

	return nil
}

// keepLaunchProgress saves the plugin state and phase of a launch or adoption whose event could not be
// published. Forgotten, the next reconcile would launch or adopt the resource again and take its report
// for the first one again, for as long as publishing keeps failing. The conditions and phase history that
// mark the event as unpublished are left alone, so it is still retried.
func (r *TaskActionReconciler) keepLaunchProgress(ctx context.Context, taskAction *flyteorgv1.TaskAction) {
	if err := r.persistStatusWithRetry(ctx, taskAction, func(latest *flyteorgv1.TaskAction) {
		latest.Status.PluginState = taskAction.Status.PluginState
		latest.Status.PluginStateVersion = taskAction.Status.PluginStateVersion
		latest.Status.PluginPhase = taskAction.Status.PluginPhase
	}); err != nil {
		log.FromContext(ctx).Error(err, "failed to keep the launch progress of the plugin")
	}
}

// applyReconciledStatus writes the reconciled status onto the re-fetched
// TaskAction, keeping the fields the actions service owns: the address its
// worker reported may land after this reconcile read the TaskAction, and
// copying the whole status would erase it. The controller never clears the
// address itself; a retry or relaunch hides it by moving Attempts or
// SystemRetries past the ones it was reported for.
func applyReconciledStatus(latest, reconciled *flyteorgv1.TaskAction) {
	address := latest.Status.Address
	queuedAt := latest.Status.AttemptQueuedAt
	sameLaunch := observedAttempts(latest) == observedAttempts(reconciled) &&
		latest.Status.SystemRetries == reconciled.Status.SystemRetries
	latest.Status = reconciled.Status
	latest.Status.Address = address
	if sameLaunch && queuedAt != nil {
		latest.Status.AttemptQueuedAt = queuedAt
		reconciled.Status.AttemptQueuedAt = queuedAt
	}
}

// persistStatusWithRetry re-fetches the TaskAction and applies the status
// mutation on each Status().Update attempt, retrying on conflict.
func (r *TaskActionReconciler) persistStatusWithRetry(
	ctx context.Context,
	taskAction *flyteorgv1.TaskAction,
	apply func(latest *flyteorgv1.TaskAction),
) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latest := &flyteorgv1.TaskAction{}
		start := time.Now()
		getErr := r.Get(ctx, client.ObjectKeyFromObject(taskAction), latest)
		r.metrics.recordK8sOp(ctx, opGet, start, getErr)
		if getErr != nil {
			return getErr
		}
		apply(latest)
		start = time.Now()
		updErr := r.Status().Update(ctx, latest)
		r.metrics.recordK8sOp(ctx, opStatusUpdate, start, updErr)
		return updErr
	})
}

func (r *TaskActionReconciler) buildActionEvent(
	ctx context.Context,
	taskAction *flyteorgv1.TaskAction,
	phaseInfo pluginsCore.PhaseInfo,
) *workflow.ActionEvent {
	actionID := actionIdentifierOf(taskAction)

	info := phaseInfo.Info()
	updatedTime := updatedTimestamp(taskAction.Status.PhaseHistory)

	event := &workflow.ActionEvent{
		Id:            actionID,
		Attempt:       observedAttempts(taskAction),
		Phase:         phaseToActionPhase(phaseInfo.Phase()),
		Version:       actionEventVersion(taskAction, phaseInfo.Version()),
		UpdatedTime:   updatedTime,
		ErrorInfo:     toActionErrorInfo(phaseInfo.Err()),
		Cluster:       r.cluster,
		Outputs:       outputRefs(ctx, taskAction),
		ClusterEvents: toClusterEvents(phaseInfo, updatedTime),
		ReportedTime:  timestamppb.New(time.Now()),
	}
	if isTaskExecutionTimedOut(phaseInfo) {
		event.Phase = common.ActionPhase_ACTION_PHASE_TIMED_OUT
		if taskAction.Status.TimeoutAt != nil {
			event.UpdatedTime = timestamppb.New(taskAction.Status.TimeoutAt.Time)
		}
	}

	if info != nil {
		event.LogInfo = info.Logs
		event.LogContext = info.LogContext
		event.CacheMetadata = info.CacheMetadata
	}
	event.CacheStatus = observedCacheStatus(info)

	return event
}

func observedAttempts(taskAction *flyteorgv1.TaskAction) uint32 {
	if taskAction.Status.Attempts > 0 {
		return taskAction.Status.Attempts
	}
	// if attempts is not set, default to 1
	return 1
}

func observedActionPhase(taskAction *flyteorgv1.TaskAction) common.ActionPhase {
	phase, err := pluginsCore.PhaseString(taskAction.Status.PluginPhase)
	if err != nil {
		return common.ActionPhase_ACTION_PHASE_UNSPECIFIED
	}
	return phaseToActionPhase(phase)
}

func observedCacheStatus(info *pluginsCore.TaskInfo) core.CatalogCacheStatus {
	if info == nil {
		return core.CatalogCacheStatus_CACHE_DISABLED
	}
	return cacheStatusFromExternalResources(info.ExternalResources)
}

func updatedTimestamp(history []flyteorgv1.PhaseTransition) *timestamppb.Timestamp {
	if n := len(history); n > 0 {
		return timestamppb.New(history[n-1].OccurredAt.Time)
	}
	return timestamppb.Now()
}

func outputRefs(ctx context.Context, taskAction *flyteorgv1.TaskAction) *task.OutputReferences {
	if taskAction.Spec.RunOutputBase == "" {
		return nil
	}
	attempt := observedAttempts(taskAction)
	prefix, err := plugin.ComputeActionOutputPath(ctx, taskAction.Namespace, taskAction.Name, taskAction.Spec.RunOutputBase, taskAction.Spec.ActionName, attempt)
	if err != nil {
		return nil
	}
	base := strings.TrimRight(string(prefix), "/")
	return &task.OutputReferences{
		OutputUri: plugin.OutputsFileURI(base),
		ReportUri: base + "/report.html",
	}
}

func phaseToActionPhase(phase pluginsCore.Phase) common.ActionPhase {
	switch phase {
	case pluginsCore.PhaseNotReady, pluginsCore.PhaseQueued:
		return common.ActionPhase_ACTION_PHASE_QUEUED
	case pluginsCore.PhaseWaitingForResources, pluginsCore.PhaseWaitingForCache:
		return common.ActionPhase_ACTION_PHASE_WAITING_FOR_RESOURCES
	case pluginsCore.PhaseInitializing:
		return common.ActionPhase_ACTION_PHASE_INITIALIZING
	case pluginsCore.PhaseRunning:
		return common.ActionPhase_ACTION_PHASE_RUNNING
	case pluginsCore.PhaseSuccess:
		return common.ActionPhase_ACTION_PHASE_SUCCEEDED
	case pluginsCore.PhaseRetryableFailure, pluginsCore.PhasePermanentFailure:
		return common.ActionPhase_ACTION_PHASE_FAILED
	case pluginsCore.PhaseAborted:
		return common.ActionPhase_ACTION_PHASE_ABORTED
	default:
		return common.ActionPhase_ACTION_PHASE_UNSPECIFIED
	}
}

func toActionErrorInfo(err *core.ExecutionError) *workflow.ErrorInfo {
	if err == nil {
		return nil
	}
	// Code and GpuFault are carried through as they are. They are the parts of the
	// failure the user can act on, and this event is the only place they reach the
	// console and the SDK from.
	out := &workflow.ErrorInfo{
		Message:  err.GetMessage(),
		Kind:     workflow.ErrorInfo_KIND_UNSPECIFIED,
		Code:     err.GetCode(),
		GpuFault: err.GetGpuFault(),
	}
	switch err.GetKind() {
	case core.ExecutionError_USER:
		out.Kind = workflow.ErrorInfo_KIND_USER
	case core.ExecutionError_SYSTEM:
		out.Kind = workflow.ErrorInfo_KIND_SYSTEM
	}
	return out
}

// errorStateFromExecError converts a plugin core.ExecutionError into the
// CR-persisted ErrorState.
func errorStateFromExecError(err *core.ExecutionError) *flyteorgv1.ErrorState {
	if err == nil {
		return nil
	}
	kind := ""
	switch err.GetKind() {
	case core.ExecutionError_USER:
		kind = "USER"
	case core.ExecutionError_SYSTEM:
		kind = "SYSTEM"
	}
	return &flyteorgv1.ErrorState{
		Code:    err.GetCode(),
		Kind:    kind,
		Message: err.GetMessage(),
	}
}

func isTaskExecutionTimedOut(info pluginsCore.PhaseInfo) bool {
	if info.Err() == nil {
		return false
	}
	code := info.Err().GetCode()
	return code == TaskExecutionTimedOutCode || code == TaskDeadlineExceededCode
}

// queuedForInPlaceRestart turns the failure an attempt reported into the Queued phase the
// in-place restart continues from.
//
// The reasons the failed attempt accumulated come along. They are the only account of what
// happened to it that reaches the user on this path, because the failure itself is being
// replaced here and never reported: for a GPU fault that is the line naming which worker
// the hardware failed on, and losing it leaves the user with a task that silently restarted.
// The rest of the failed attempt's task info is deliberately left behind, since its logs
// and custom info describe the pod that just went away rather than the one being queued.
func queuedForInPlaceRestart(failed pluginsCore.PhaseInfo, at time.Time) pluginsCore.PhaseInfo {
	// A retry has not submitted a resource; Queued is reserved for the plugin's launch report.
	queued := pluginsCore.PhaseInfoNotReady(at, pluginsCore.DefaultPhaseVersion, "restarting task")
	if failedInfo := failed.Info(); failedInfo != nil {
		queued.Info().AdditionalReasons = failedInfo.AdditionalReasons
	}
	return queued
}

func toClusterEvents(phaseInfo pluginsCore.PhaseInfo, fallbackTime *timestamppb.Timestamp) []*workflow.ClusterEvent {
	info := phaseInfo.Info()
	if phaseInfo.Reason() == "" && (info == nil || len(info.AdditionalReasons) == 0) {
		return nil
	}

	out := []*workflow.ClusterEvent{}
	if phaseInfo.Reason() != "" {
		e := &workflow.ClusterEvent{
			Message: phaseInfo.Reason(),
		}
		if info != nil && info.OccurredAt != nil {
			e.OccurredAt = timestamppb.New(*info.OccurredAt)
		} else {
			e.OccurredAt = fallbackTime
		}
		out = append(out, e)
	}

	if info == nil {
		return out
	}

	for _, reason := range info.AdditionalReasons {
		e := &workflow.ClusterEvent{
			Message: reason.Reason,
		}
		if reason.OccurredAt != nil {
			e.OccurredAt = timestamppb.New(*reason.OccurredAt)
		} else {
			e.OccurredAt = fallbackTime
		}
		if k8sEvent := reason.KubernetesEvent; k8sEvent != nil {
			e.Type = clusterEventType(k8sEvent.Type)
			e.Reason = k8sEvent.Reason
			e.SourceComponent = k8sEvent.SourceComponent
			e.Count = k8sEvent.Count
		}
		// The fault is carried over as the plugin attached it, which it does only for an
		// event it trusts. The message is never parsed for one here.
		e.GpuFault = reason.GpuFault
		out = append(out, e)
	}
	return out
}

// clusterEventType maps a Kubernetes event type onto the cluster event's own.
func clusterEventType(eventType string) workflow.ClusterEvent_Type {
	switch eventType {
	case corev1.EventTypeNormal:
		return workflow.ClusterEvent_TYPE_NORMAL
	case corev1.EventTypeWarning:
		return workflow.ClusterEvent_TYPE_WARNING
	default:
		return workflow.ClusterEvent_TYPE_UNSPECIFIED
	}
}

func cacheStatusFromExternalResources(resources []*pluginsCore.ExternalResource) core.CatalogCacheStatus {
	for _, resource := range resources {
		if resource == nil {
			continue
		}
		// Return the first explicit cache status signal.
		if resource.CacheStatus != core.CatalogCacheStatus_CACHE_DISABLED {
			return resource.CacheStatus
		}
	}
	return core.CatalogCacheStatus_CACHE_DISABLED
}

// taskActionStatusChanged reports whether any status field has changed between old and new,
// covering plugin phase/state, state version, conditions, and phase history.
func taskActionStatusChanged(oldStatus, newStatus flyteorgv1.TaskActionStatus) bool {
	if oldStatus.PluginStateVersion != newStatus.PluginStateVersion ||
		oldStatus.PluginPhase != newStatus.PluginPhase ||
		oldStatus.PluginPhaseVersion != newStatus.PluginPhaseVersion ||
		oldStatus.Attempts != newStatus.Attempts ||
		oldStatus.SystemFailures != newStatus.SystemFailures ||
		oldStatus.SystemRetries != newStatus.SystemRetries ||
		oldStatus.CacheStatus != newStatus.CacheStatus ||
		!oldStatus.AttemptQueuedAt.Equal(newStatus.AttemptQueuedAt) ||
		!oldStatus.AttemptInitializedAt.Equal(newStatus.AttemptInitializedAt) ||
		!oldStatus.AttemptStartedAt.Equal(newStatus.AttemptStartedAt) ||
		!oldStatus.TimeoutAt.Equal(newStatus.TimeoutAt) ||
		!oldStatus.NextAttemptAt.Equal(newStatus.NextAttemptAt) {
		return true
	}

	if !bytes.Equal(oldStatus.PluginState, newStatus.PluginState) {
		return true
	}

	if len(oldStatus.PhaseHistory) != len(newStatus.PhaseHistory) {
		return true
	}

	return !reflect.DeepEqual(oldStatus.Conditions, newStatus.Conditions)
}

// mapPhaseToConditions maps a plugin PhaseInfo to TaskAction conditions.
func mapPhaseToConditions(ta *flyteorgv1.TaskAction, info pluginsCore.PhaseInfo) {
	var phaseName string
	var msg string

	switch info.Phase() {
	case pluginsCore.PhaseNotReady, pluginsCore.PhaseQueued, pluginsCore.PhaseWaitingForResources, pluginsCore.PhaseWaitingForCache:
		phaseName = string(flyteorgv1.ConditionReasonQueued)
		msg = info.Reason()
		setCondition(ta, flyteorgv1.ConditionTypeProgressing, metav1.ConditionTrue,
			flyteorgv1.ConditionReasonQueued, msg)

	case pluginsCore.PhaseInitializing:
		phaseName = string(flyteorgv1.ConditionReasonInitializing)
		msg = info.Reason()
		setCondition(ta, flyteorgv1.ConditionTypeProgressing, metav1.ConditionTrue,
			flyteorgv1.ConditionReasonInitializing, msg)

	case pluginsCore.PhaseRunning:
		phaseName = string(flyteorgv1.ConditionReasonExecuting)
		msg = info.Reason()
		setCondition(ta, flyteorgv1.ConditionTypeProgressing, metav1.ConditionTrue,
			flyteorgv1.ConditionReasonExecuting, msg)

	case pluginsCore.PhaseSuccess:
		phaseName = string(flyteorgv1.ConditionReasonCompleted)
		msg = "TaskAction completed successfully"
		setCondition(ta, flyteorgv1.ConditionTypeProgressing, metav1.ConditionFalse,
			flyteorgv1.ConditionReasonCompleted, "TaskAction has completed")
		setCondition(ta, flyteorgv1.ConditionTypeSucceeded, metav1.ConditionTrue,
			flyteorgv1.ConditionReasonCompleted, msg)

	case pluginsCore.PhasePermanentFailure:
		reason := flyteorgv1.ConditionReasonPermanentFailure
		if isTaskExecutionTimedOut(info) {
			reason = flyteorgv1.ConditionReasonTimedOut
		}
		phaseName = string(reason)
		msg = info.Reason()
		if info.Err() != nil {
			msg = info.Err().GetMessage()
			ta.Status.ErrorState = errorStateFromExecError(info.Err())
		}
		setCondition(ta, flyteorgv1.ConditionTypeProgressing, metav1.ConditionFalse,
			reason, msg)
		setCondition(ta, flyteorgv1.ConditionTypeFailed, metav1.ConditionTrue,
			reason, msg)

	case pluginsCore.PhaseRetryableFailure:
		phaseName = string(flyteorgv1.ConditionReasonRetryableFailure)
		msg = info.Reason()
		if info.Err() != nil {
			msg = info.Err().GetMessage()
			ta.Status.ErrorState = errorStateFromExecError(info.Err())
		}
		setCondition(ta, flyteorgv1.ConditionTypeProgressing, metav1.ConditionTrue,
			flyteorgv1.ConditionReasonRetryableFailure, msg)

	case pluginsCore.PhaseAborted:
		phaseName = string(flyteorgv1.ConditionReasonAborted)
		msg = "TaskAction was aborted"
		setCondition(ta, flyteorgv1.ConditionTypeProgressing, metav1.ConditionFalse,
			flyteorgv1.ConditionReasonAborted, msg)
		setCondition(ta, flyteorgv1.ConditionTypeFailed, metav1.ConditionTrue,
			flyteorgv1.ConditionReasonAborted, msg)
	}

	if phaseName != "" {
		appendPhaseHistory(ta, phaseName, msg)
	}
}

// appendPhaseHistory appends a phase transition to the status timeline,
// deduping against the last entry.
func appendPhaseHistory(ta *flyteorgv1.TaskAction, phase, msg string) {
	if n := len(ta.Status.PhaseHistory); n > 0 && ta.Status.PhaseHistory[n-1].Phase == phase {
		return
	}
	ta.Status.PhaseHistory = append(ta.Status.PhaseHistory, flyteorgv1.PhaseTransition{
		Phase:      phase,
		OccurredAt: metav1.Now(),
		Message:    msg,
	})
}

// isTerminal returns true if the TaskAction has reached a terminal condition.
func isTerminal(ta *flyteorgv1.TaskAction) bool {
	for _, cond := range ta.Status.Conditions {
		if cond.Type == string(flyteorgv1.ConditionTypeSucceeded) && cond.Status == metav1.ConditionTrue {
			return true
		}
		if cond.Type == string(flyteorgv1.ConditionTypeFailed) && cond.Status == metav1.ConditionTrue {
			return true
		}
	}
	return false
}

// terminalTransitionTime returns the LastTransitionTime from the terminal condition
// (Succeeded or Failed). Falls back to time.Now().UTC() if no transition time is found.
func terminalTransitionTime(ta *flyteorgv1.TaskAction) time.Time {
	for _, cond := range ta.Status.Conditions {
		if cond.Status != metav1.ConditionTrue {
			continue
		}
		if cond.Type == string(flyteorgv1.ConditionTypeSucceeded) || cond.Type == string(flyteorgv1.ConditionTypeFailed) {
			if !cond.LastTransitionTime.IsZero() {
				return cond.LastTransitionTime.UTC()
			}
			break
		}
	}
	return time.Now().UTC()
}

// createStateJSON creates a simplified state JSON for observability.
func createStateJSON(actionSpec *workflow.ActionSpec, phase string) string {
	state := map[string]interface{}{
		"phase":     phase,
		"actionId":  fmt.Sprintf("%s/%s", actionSpec.ActionId.Run.Name, actionSpec.ActionId.Name),
		"timestamp": time.Now().Format(time.RFC3339),
	}

	stateBytes, err := json.Marshal(state)
	if err != nil {
		return "{}"
	}
	return string(stateBytes)
}

// SetupWithManager sets up the controller with the Manager.
func (r *TaskActionReconciler) SetupWithManager(mgr ctrl.Manager, maxConcurrentReconciles int) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&flyteorgv1.TaskAction{}).
		Owns(&corev1.Pod{}).
		Named("taskaction").
		WithOptions(controller.Options{MaxConcurrentReconciles: maxConcurrentReconciles}).
		Complete(r)
}

// pluginResolver is satisfied by *plugin.Registry and allows mocking in tests.
type pluginResolver interface {
	ResolvePlugin(taskType string) (pluginsCore.Plugin, error)
}

// validateTaskAction checks that all required spec fields are populated and that a plugin
// is registered for the given task type. Both checks happen before the finalizer is added,
// so a failure here leaves the resource finalizer-free and trivially deletable.
// It also returns the per-attempt max runtime parsed out of the task template so
// the caller does not have to deserialize it a second time.
func validateTaskAction(taskAction *flyteorgv1.TaskAction, registry pluginResolver) (pluginsCore.Plugin, taskTimeouts, flyteorgv1.TaskActionConditionReason, error) {
	var missing []string
	if taskAction.Spec.RunName == "" {
		missing = append(missing, "runName")
	}
	if taskAction.Spec.Project == "" {
		missing = append(missing, "project")
	}
	if taskAction.Spec.Domain == "" {
		missing = append(missing, "domain")
	}
	if taskAction.Spec.ActionName == "" {
		missing = append(missing, "actionName")
	}
	if taskAction.Spec.TaskType == "" {
		missing = append(missing, "taskType")
	}
	if len(taskAction.Spec.TaskTemplate) == 0 {
		missing = append(missing, "taskTemplate")
	}
	if taskAction.Spec.InputURI == "" {
		missing = append(missing, "inputUri")
	}
	if taskAction.Spec.RunOutputBase == "" {
		missing = append(missing, "runOutputBase")
	}
	if len(missing) > 0 {
		return nil, taskTimeouts{}, flyteorgv1.ConditionReasonInvalidSpec,
			fmt.Errorf("required spec fields are empty: %v", missing)
	}
	timeouts, err := timeoutsFromTaskTemplate(taskAction.Spec.TaskTemplate)
	if err != nil {
		return nil, taskTimeouts{}, flyteorgv1.ConditionReasonInvalidSpec, err
	}
	p, err := registry.ResolvePlugin(taskAction.Spec.TaskType)
	if err != nil {
		return nil, taskTimeouts{}, flyteorgv1.ConditionReasonPluginNotFound,
			fmt.Errorf("no plugin found for task type %q: %w", taskAction.Spec.TaskType, err)
	}

	return p, timeouts, "", nil
}

// conditionMessageLimit is the maxLength of metav1.Condition.Message
// (+kubebuilder:validation:MaxLength=32768), which the TaskAction CRD copies.
// apimachinery exports no constant for it. A longer message makes the
// apiserver reject the status update, so the TaskAction never leaves its
// last accepted phase.
const conditionMessageLimit = 32768

// truncatedSuffix ends a condition message that conditionMessage has cut.
const truncatedSuffix = " ... (truncated)"

// conditionMessage cuts message to conditionMessageLimit bytes. The full
// message stays in the ErrorState and the error document of the task.
func conditionMessage(message string) string {
	if len(message) <= conditionMessageLimit {
		return message
	}
	return truncateUTF8(message, conditionMessageLimit-len(truncatedSuffix)) + truncatedSuffix
}

// setCondition sets or updates a condition on the TaskAction.
func setCondition(taskAction *flyteorgv1.TaskAction, conditionType flyteorgv1.TaskActionConditionType, status metav1.ConditionStatus, reason flyteorgv1.TaskActionConditionReason, message string) {
	condition := metav1.Condition{
		Type:    string(conditionType),
		Status:  status,
		Reason:  string(reason),
		Message: conditionMessage(message),
	}
	meta.SetStatusCondition(&taskAction.Status.Conditions, condition)
}
