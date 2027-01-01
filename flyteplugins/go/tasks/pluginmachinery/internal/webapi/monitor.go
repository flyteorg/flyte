package webapi

import (
	"context"

	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/errors"
	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/core"
	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/webapi"
	"github.com/flyteorg/flyte/v2/flytestdlib/autorefreshcache"
	"github.com/flyteorg/flyte/v2/flytestdlib/logger"
)

func monitor(ctx context.Context, tCtx core.TaskExecutionContext, p Client, cache autorefreshcache.AutoRefresh, state *webapi.State) (
	newState *webapi.State, phaseInfo core.PhaseInfo, err error) {
	newCacheItem := CacheItem{
		State: *state,
	}

	cacheItemID := tCtx.TaskExecutionMetadata().GetTaskExecutionID().GetGeneratedName()
	item, err := cache.GetOrCreate(cacheItemID, newCacheItem)
	if err != nil {
		return nil, core.PhaseInfo{}, err
	}

	cacheItem, ok := item.(CacheItem)
	if !ok {
		logger.Errorf(ctx, "Error casting cache object into ExecutionState")
		return nil, core.PhaseInfo{}, errors.Errorf(
			errors.CacheFailed, "Failed to cast [%v]", cacheItem)
	}

	// If the cache has not synced yet, just return
	if cacheItem.Resource == nil {
		if cacheItem.Phase.IsTerminal() {
			return failSync(ctx, cache, cacheItemID, cacheItem, state)
		}
		return state, core.PhaseInfoUndefined, nil
	}

	newPhase, err := p.Status(ctx, newPluginContext(cacheItem.ResourceMeta, cacheItem.Resource, "", tCtx))
	if err != nil {
		return nil, core.PhaseInfoUndefined, err
	}

	newPluginPhase, err := ToPluginPhase(newPhase.Phase())
	if err != nil {
		return nil, core.PhaseInfoUndefined, err
	}

	// The sync loop has stopped fetching this resource, so a phase that is not final would never change again.
	if cacheItem.Phase == webapi.PhaseSystemFailure && !newPluginPhase.IsTerminal() {
		return failSync(ctx, cache, cacheItemID, cacheItem, state)
	}

	if cacheItem.Phase != newPluginPhase {
		logger.Debugf(ctx, "Moving phase for %s from %s to %s", cacheItemID, cacheItem.Phase, newPluginPhase)
	}

	cacheItem.Phase = newPluginPhase
	cacheItem.PhaseVersion = newPhase.Version()

	if newPluginPhase.IsTerminal() {
		// Queue item for deletion in the cache.
		err = cache.DeleteDelayed(cacheItemID)
		if err != nil {
			logger.Errorf(ctx, "Failed to queue item for deletion in the cache with Item Id: [%v]. Error: %v",
				cacheItemID, err)
		}
	}

	// If there were updates made to the state, we'll have picked them up automatically. Nothing more to do.
	return &cacheItem.State, newPhase, nil
}

// failSync fails the task because the sync loop gave up fetching its resource.
func failSync(ctx context.Context, cache autorefreshcache.AutoRefresh, cacheItemID string, cacheItem CacheItem,
	state *webapi.State) (*webapi.State, core.PhaseInfo, error) {
	if err := cache.DeleteDelayed(cacheItemID); err != nil {
		logger.Errorf(ctx, "Failed to queue item for deletion in the cache with Item Id: [%v]. Error: %v",
			cacheItemID, err)
	}
	return state, core.PhaseInfoFailure(errors.CacheFailed, cacheItem.ErrorMessage, nil), nil
}
