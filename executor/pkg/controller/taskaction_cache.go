package controller

import (
	"context"
	"fmt"
	"time"

	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/log"

	flyteorgv1 "github.com/flyteorg/flyte/v2/executor/api/v1"
	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/catalog"
	pluginsCore "github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/core"
	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/ioutils"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/common"
	corepb "github.com/flyteorg/flyte/v2/gen/go/flyteidl2/core"
)

// cacheReservationHeartbeat is the reservation lease requested from the catalog.
// The reservation is only ever extended on the next reconcile, so the lease has
// to track the requeue duration rather than a fixed interval.
//
// This is a request, not a guarantee. cache_service clamps it to its own
// maxReservationHeartbeat (Manager.resolvedHeartbeat) and expires the
// reservation after heartbeatGracePeriodMultiplier of the clamped value, which
// defaults to 10s times 3. Raising requeueDuration past that window without also
// raising cache_service's maxReservationHeartbeat leaves a gap in which another
// owner can take the reservation before this TaskAction is reconciled again.
func (r *TaskActionReconciler) cacheReservationHeartbeat() time.Duration {
	return r.requeueDuration()
}

type taskCacheConfig struct {
	key          catalog.Key
	ownerID      string
	serializable bool
	// overwrite skips the lookup and replaces the cached entry, as v1 propeller does for an
	// execution with overwrite_cache.
	overwrite bool
}

func (r *TaskActionReconciler) evaluateCacheBeforeExecution(
	ctx context.Context,
	taskAction *flyteorgv1.TaskAction,
	tCtx pluginsCore.TaskExecutionContext,
	alreadyRunning bool,
) (pluginsCore.Transition, bool, error) {
	cacheCfg, ok, err := buildTaskCacheConfig(ctx, taskAction, tCtx)
	if err != nil || !ok || r.Catalog == nil {
		return pluginsCore.UnknownTransition, false, err
	}

	if !alreadyRunning && !cacheCfg.overwrite {
		entry, err := r.Catalog.Get(ctx, cacheCfg.key)
		if err == nil {
			if err := tCtx.OutputWriter().Put(ctx, entry.GetOutputs()); err != nil {
				return pluginsCore.UnknownTransition, false, fmt.Errorf("persisting cached outputs: %w", err)
			}

			info := cacheTaskInfo(corepb.CatalogCacheStatus_CACHE_HIT, "cache hit")
			info.CacheMetadata = cacheHitMetadata(entry.GetStatus().GetMetadata().GetSourceTaskExecution())
			return pluginsCore.DoTransition(pluginsCore.PhaseInfoSuccess(info)), true, nil
		}

		if !catalog.IsNotFound(err) {
			log.FromContext(ctx).Error(err, "cache lookup failed, continuing with task execution")
			return pluginsCore.UnknownTransition, false, nil
		}
	}

	if cacheCfg.serializable {
		reservation, err := r.Catalog.GetOrExtendReservation(ctx, cacheCfg.key, cacheCfg.ownerID, r.cacheReservationHeartbeat())
		if err != nil {
			return pluginsCore.UnknownTransition, false, fmt.Errorf("acquiring cache reservation: %w", err)
		}
		if reservation.GetOwnerId() == cacheCfg.ownerID {
			return pluginsCore.UnknownTransition, false, nil
		}

		info := cacheTaskInfo(corepb.CatalogCacheStatus_CACHE_MISS, "waiting for serialized cache owner")
		phaseInfo := pluginsCore.PhaseInfoWaitingForCache(taskAction.Status.PluginPhaseVersion, info)
		phaseInfo.WithReason(fmt.Sprintf("waiting for cache to be populated by reservation owner %q", reservation.GetOwnerId()))
		return pluginsCore.DoTransition(phaseInfo), true, nil
	}

	return pluginsCore.UnknownTransition, false, nil
}

func (r *TaskActionReconciler) finalizeCacheAfterExecution(
	ctx context.Context,
	taskAction *flyteorgv1.TaskAction,
	tCtx pluginsCore.TaskExecutionContext,
	transition pluginsCore.Transition,
	cacheShortCircuited bool,
) (pluginsCore.Transition, error) {
	cacheCfg, ok, err := buildTaskCacheConfig(ctx, taskAction, tCtx)
	if err != nil || !ok || r.Catalog == nil {
		return transition, err
	}

	if cacheShortCircuited {
		return transition, nil
	}

	phase := transition.Info().Phase()
	if phase.IsSuccess() {
		status := corepb.CatalogCacheStatus_CACHE_POPULATED
		if err := r.writeTaskOutputsToCache(ctx, tCtx, cacheCfg.key, cacheCfg.overwrite); err != nil {
			if grpcstatus.Code(err) == codes.AlreadyExists {
				status = corepb.CatalogCacheStatus_CACHE_POPULATED
			} else {
				log.FromContext(ctx).Error(err, "failed to write task outputs to cache")
				status = corepb.CatalogCacheStatus_CACHE_PUT_FAILURE
			}
		}
		appendCacheStatus(transition.Info().Info(), status)
		if cacheCfg.serializable {
			if err := r.releaseCacheReservation(ctx, cacheCfg); err != nil {
				log.FromContext(ctx).Error(err, "failed to release cache reservation after success")
			}
		}
		return transition, nil
	}

	if cacheCfg.overwrite {
		appendCacheStatus(transition.Info().Info(), corepb.CatalogCacheStatus_CACHE_SKIPPED)
	}

	// A failure the attempt is relaunched from is not terminal: keep the reservation so another
	// owner cannot take the key between this attempt and the next, as the timeout retry does.
	if cacheCfg.serializable && (phase.IsFailure() || phase.IsAborted()) && !r.relaunchesAfter(taskAction, tCtx, transition.Info()) {
		if err := r.releaseCacheReservation(ctx, cacheCfg); err != nil {
			log.FromContext(ctx).Error(err, "failed to release cache reservation after terminal failure")
		}
	}

	return transition, nil
}

// relaunchesAfter reports whether reconcileTask retries the attempt after phaseInfo, either as a
// system relaunch within the system-failure budget or as an in-place restart with attempts left.
func (r *TaskActionReconciler) relaunchesAfter(
	taskAction *flyteorgv1.TaskAction,
	tCtx pluginsCore.TaskExecutionContext,
	phaseInfo pluginsCore.PhaseInfo,
) bool {
	if phaseInfo.Phase() != pluginsCore.PhaseRetryableFailure {
		return false
	}
	if isSystemRetryableFailure(phaseInfo) {
		return taskAction.Status.SystemFailures < r.maxSystemFailures()
	}
	return observedAttempts(taskAction) < tCtx.TaskExecutionMetadata().GetMaxAttempts()
}

func buildTaskCacheConfig(
	ctx context.Context,
	taskAction *flyteorgv1.TaskAction,
	tCtx pluginsCore.TaskExecutionContext,
) (*taskCacheConfig, bool, error) {
	taskTemplate, err := tCtx.TaskReader().Read(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("reading task template for cache handling: %w", err)
	}

	metadata := taskTemplate.GetMetadata()
	if metadata == nil || !metadata.GetDiscoverable() {
		return nil, false, nil
	}
	if taskTemplate.GetId() == nil {
		return nil, false, fmt.Errorf("discoverable task is missing identifier")
	}

	key := catalog.Key{
		Identifier:           proto.Clone(taskTemplate.GetId()).(*corepb.Identifier),
		CacheVersion:         taskAction.Spec.CacheKey,
		CacheIgnoreInputVars: metadata.GetCacheIgnoreInputVars(),
		TypedInterface:       taskTemplate.GetInterface(),
		InputReader:          tCtx.InputReader(),
	}
	if maxAge := metadata.GetCacheMaxAge(); maxAge != nil && maxAge.AsDuration() >= 0 {
		age := maxAge.AsDuration()
		key.MaxCacheAge = &age
	}

	overwrite := taskAction.Spec.OverwriteCache
	return &taskCacheConfig{
		key:     key,
		ownerID: cacheReservationOwnerID(taskAction),
		// An overwriting task never waits on another owner's reservation, nor holds one.
		serializable: metadata.GetCacheSerializable() && !overwrite,
		overwrite:    overwrite,
	}, true, nil
}

func cacheReservationOwnerID(taskAction *flyteorgv1.TaskAction) string {
	return types.NamespacedName{Name: taskAction.Name, Namespace: taskAction.Namespace}.String()
}

func (r *TaskActionReconciler) writeTaskOutputsToCache(ctx context.Context, tCtx pluginsCore.TaskExecutionContext, key catalog.Key, overwrite bool) error {
	outputPaths := ioutils.NewReadOnlyOutputFilePaths(ctx, r.DataStore, tCtx.OutputWriter().GetOutputPrefixPath())
	outputReader := ioutils.NewRemoteFileOutputReader(ctx, r.DataStore, outputPaths, 0)
	metadata := cacheMetadataForUpload(tCtx, key.Identifier)
	var err error
	if overwrite {
		_, err = r.Catalog.Update(ctx, key, outputReader, metadata)
	} else {
		_, err = r.Catalog.Put(ctx, key, outputReader, metadata)
	}
	return err
}

func (r *TaskActionReconciler) releaseCacheReservation(ctx context.Context, cacheCfg *taskCacheConfig) error {
	if r.Catalog == nil || cacheCfg == nil || !cacheCfg.serializable {
		return nil
	}

	return r.Catalog.ReleaseReservation(ctx, cacheCfg.key, cacheCfg.ownerID)
}

// backoffWait is how long a retry waiting out remaining of its backoff sleeps before the
// next reconcile. A retry keeps its serializable cache reservation between attempts, and
// only a reconcile renews it, so it wakes within the heartbeat rather than let the lease
// lapse and another action take the key.
func (r *TaskActionReconciler) backoffWait(taskAction *flyteorgv1.TaskAction, remaining time.Duration) time.Duration {
	if heartbeat := r.cacheReservationHeartbeat(); remaining > heartbeat && r.holdsCacheReservation(taskAction) {
		return heartbeat
	}
	return remaining
}

// holdsCacheReservation reports whether taskAction's task serializes cache population, and
// so holds a cache reservation while it runs and between its attempts.
func (r *TaskActionReconciler) holdsCacheReservation(taskAction *flyteorgv1.TaskAction) bool {
	if r.Catalog == nil || taskAction.Spec.OverwriteCache || len(taskAction.Spec.TaskTemplate) == 0 {
		return false
	}
	taskTemplate := &corepb.TaskTemplate{}
	if err := proto.Unmarshal(taskAction.Spec.TaskTemplate, taskTemplate); err != nil {
		return false
	}
	metadata := taskTemplate.GetMetadata()
	return metadata.GetDiscoverable() && metadata.GetCacheSerializable()
}

func (r *TaskActionReconciler) maintainCacheReservation(
	ctx context.Context,
	taskAction *flyteorgv1.TaskAction,
	tCtx pluginsCore.TaskExecutionContext,
) error {
	cacheCfg, ok, err := buildTaskCacheConfig(ctx, taskAction, tCtx)
	if err != nil || !ok || r.Catalog == nil || !cacheCfg.serializable {
		return err
	}
	_, err = r.Catalog.GetOrExtendReservation(
		ctx,
		cacheCfg.key,
		cacheCfg.ownerID,
		r.cacheReservationHeartbeat(),
	)
	return err
}

func (r *TaskActionReconciler) releaseTaskCacheReservation(
	ctx context.Context,
	taskAction *flyteorgv1.TaskAction,
	tCtx pluginsCore.TaskExecutionContext,
) error {
	cacheCfg, ok, err := buildTaskCacheConfig(ctx, taskAction, tCtx)
	if err != nil || !ok {
		return err
	}
	return r.releaseCacheReservation(ctx, cacheCfg)
}

func cacheMetadataForUpload(tCtx pluginsCore.TaskExecutionContext, taskID *corepb.Identifier) catalog.Metadata {
	taskExecID := proto.Clone(tCtx.TaskExecutionMetadata().GetTaskExecutionID().GetID()).(*corepb.TaskExecutionIdentifier)
	taskExecID.TaskId = proto.Clone(taskID).(*corepb.Identifier)

	return catalog.Metadata{
		WorkflowExecutionIdentifier: taskExecID.GetNodeExecutionId().GetExecutionId(),
		NodeExecutionIdentifier:     taskExecID.GetNodeExecutionId(),
		TaskExecutionIdentifier:     taskExecID,
		CreatedAt:                   timestamppb.Now(),
	}
}

func cacheHitMetadata(source *corepb.TaskExecutionIdentifier) *common.CacheMetadata {
	node := source.GetNodeExecutionId()
	run := node.GetExecutionId()
	// The catalog stores zero-based retries. The action API exposes one-based attempts.
	attempt := source.GetRetryAttempt() + 1
	if run.GetName() == "" || run.GetProject() == "" || run.GetDomain() == "" || node.GetNodeId() == "" || attempt == 0 {
		return nil
	}
	return &common.CacheMetadata{SourceActionAttempt: &common.ActionAttemptIdentifier{
		ActionId: &common.ActionIdentifier{
			Run: &common.RunIdentifier{
				Org: run.GetOrg(), Project: run.GetProject(), Domain: run.GetDomain(), Name: run.GetName(),
			},
			Name: node.GetNodeId(),
		},
		Attempt: attempt,
	}}
}

func cacheTaskInfo(status corepb.CatalogCacheStatus, reason string) *pluginsCore.TaskInfo {
	now := time.Now()
	return &pluginsCore.TaskInfo{
		OccurredAt: &now,
		ExternalResources: []*pluginsCore.ExternalResource{
			{
				ExternalID:  "cache",
				CacheStatus: status,
			},
		},
		AdditionalReasons: []pluginsCore.ReasonInfo{
			{Reason: reason, OccurredAt: &now},
		},
	}
}

func appendCacheStatus(info *pluginsCore.TaskInfo, status corepb.CatalogCacheStatus) {
	if info == nil {
		return
	}
	info.ExternalResources = append(info.ExternalResources, &pluginsCore.ExternalResource{
		ExternalID:  "cache",
		CacheStatus: status,
	})
}
