package webapi

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/client-go/util/workqueue"

	pluginErrors "github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/errors"
	core2 "github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/core"
	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/core/mocks"
	internalMocks "github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/internal/webapi/mocks"
	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/webapi"
	"github.com/flyteorg/flyte/v2/flytestdlib/autorefreshcache"
	cacheMocks "github.com/flyteorg/flyte/v2/flytestdlib/autorefreshcache/mocks"
	"github.com/flyteorg/flyte/v2/flytestdlib/config"
	"github.com/flyteorg/flyte/v2/flytestdlib/promutils"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/core"
)

func Test_monitor(t *testing.T) {
	ctx := context.Background()
	ctx, cancel := context.WithCancel(ctx)
	tCtx := &mocks.TaskExecutionContext{}
	ctxMeta := &mocks.TaskExecutionMetadata{}
	execID := &mocks.TaskExecutionID{}
	execID.On("GetGeneratedName").Return("generated_name")
	execID.On("GetID").Return(core.TaskExecutionIdentifier{})
	ctxMeta.On("GetTaskExecutionID").Return(execID)
	tCtx.On("TaskExecutionMetadata").Return(ctxMeta)

	client := internalMocks.NewClient(t)
	client.EXPECT().Status(ctx, mock.Anything).Return(core2.PhaseInfoSuccess(nil), nil)

	wg := sync.WaitGroup{}
	wg.Add(8)
	cacheObj, err := autorefreshcache.NewAutoRefreshCache(rand.String(5), func(ctx context.Context, batch autorefreshcache.Batch) (updatedBatch []autorefreshcache.ItemSyncResponse, err error) {
		wg.Done()
		t.Logf("Syncing Item [%+v]", batch[0])
		return []autorefreshcache.ItemSyncResponse{
			{
				ID:     batch[0].GetID(),
				Item:   batch[0].GetItem(),
				Action: autorefreshcache.Update,
			},
		}, nil
	}, workqueue.DefaultTypedControllerRateLimiter[*autorefreshcache.Batch](), time.Second, 1, 10, promutils.NewTestScope())
	assert.NoError(t, err)

	assert.NoError(t, cacheObj.Start(ctx))

	// Insert a dummy item to make sure the sync loop keeps getting invoked
	_, err = cacheObj.GetOrCreate("generated_name2", CacheItem{Resource: "fake_resource2"})
	assert.NoError(t, err)

	_, err = cacheObj.GetOrCreate("generated_name", CacheItem{Resource: "fake_resource"})
	assert.NoError(t, err)

	s := &webapi.State{}
	newState, phaseInfo, err := monitor(ctx, tCtx, client, cacheObj, s)
	assert.NoError(t, err)
	assert.NotNil(t, newState)
	assert.NotNil(t, phaseInfo)
	assert.Equal(t, core2.PhaseSuccess.String(), phaseInfo.Phase().String())

	// Make sure the item is still in the cache as is...
	cachedItem, err := cacheObj.GetOrCreate("generated_name", CacheItem{Resource: "shouldnt_insert"})
	assert.NoError(t, err)
	assert.Equal(t, "fake_resource", cachedItem.(CacheItem).Resource.(string))

	// Wait for sync to run to actually delete the resource
	wg.Wait()
	cancel()
	cachedItem, err = cacheObj.GetOrCreate("generated_name", CacheItem{Resource: "new_resource"})
	assert.NoError(t, err)
	assert.Equal(t, "new_resource", cachedItem.(CacheItem).Resource.(string))
}

// A resource that was seen running and then can no longer be fetched has to fail, not to report its last known
// phase forever.
func Test_monitor_failsWhenSyncKeepsFailingAfterASuccessfulSync(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	execID := &mocks.TaskExecutionID{}
	execID.On("GetGeneratedName").Return("generated_name")
	ctxMeta := &mocks.TaskExecutionMetadata{}
	ctxMeta.On("GetTaskExecutionID").Return(execID)
	tCtx := &mocks.TaskExecutionContext{}
	tCtx.On("TaskExecutionMetadata").Return(ctxMeta)

	client := internalMocks.NewClient(t)
	client.EXPECT().Get(mock.Anything, mock.Anything).Return("running", nil).Once()
	client.EXPECT().Get(mock.Anything, mock.Anything).Return(nil, errors.New("connection refused"))
	client.EXPECT().Status(mock.Anything, mock.Anything).Return(core2.PhaseInfoRunning(0, nil), nil).Maybe()

	resourceCache, err := NewResourceCache(ctx, "sync_failures", client, webapi.CachingConfig{
		Size:              10,
		Workers:           1,
		ResyncInterval:    config.Duration{Duration: 10 * time.Millisecond},
		MaxSystemFailures: 2,
	}, webapi.RateLimiterConfig{QPS: 1000, Burst: 1000}, promutils.NewTestScope())
	assert.NoError(t, err)
	assert.NoError(t, resourceCache.Start(ctx))

	state := &webapi.State{Phase: webapi.PhaseResourcesCreated, ResourceMeta: "meta"}
	var phaseInfo core2.PhaseInfo
	assert.Eventually(t, func() bool {
		var monitorErr error
		state, phaseInfo, monitorErr = monitor(ctx, tCtx, client, resourceCache, state)
		return monitorErr == nil && phaseInfo.Phase().IsTerminal()
	}, 5*time.Second, 10*time.Millisecond)

	assert.Equal(t, core2.PhasePermanentFailure.String(), phaseInfo.Phase().String())
	assert.Equal(t, pluginErrors.CacheFailed, phaseInfo.Err().GetCode())
	assert.Equal(t, "connection refused", phaseInfo.Err().GetMessage())
}

// The last resource fetched before the failures already says how the task ended.
func Test_monitor_keepsFinalPhaseWhenLaterSyncsFail(t *testing.T) {
	ctx := context.Background()

	execID := &mocks.TaskExecutionID{}
	execID.On("GetGeneratedName").Return("generated_name")
	ctxMeta := &mocks.TaskExecutionMetadata{}
	ctxMeta.On("GetTaskExecutionID").Return(execID)
	tCtx := &mocks.TaskExecutionContext{}
	tCtx.On("TaskExecutionMetadata").Return(ctxMeta)

	client := internalMocks.NewClient(t)
	client.EXPECT().Status(mock.Anything, mock.Anything).Return(core2.PhaseInfoSuccess(nil), nil)

	resourceCache := &cacheMocks.AutoRefresh{}
	resourceCache.EXPECT().GetOrCreate("generated_name", mock.Anything).Return(CacheItem{
		State:    webapi.State{Phase: webapi.PhaseSystemFailure, ErrorMessage: "connection refused"},
		Resource: "succeeded",
	}, nil)
	resourceCache.EXPECT().DeleteDelayed("generated_name").Return(nil)

	state, phaseInfo, err := monitor(ctx, tCtx, client, resourceCache, &webapi.State{Phase: webapi.PhaseResourcesCreated})
	assert.NoError(t, err)
	assert.Equal(t, core2.PhaseSuccess.String(), phaseInfo.Phase().String())
	assert.Equal(t, webapi.PhaseSucceeded, state.Phase)
}
