package webapi

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"k8s.io/utils/clock"

	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/core"
	coreMocks "github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/core/mocks"
	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/webapi"
	cacheMocks "github.com/flyteorg/flyte/v2/flytestdlib/autorefreshcache/mocks"
	"github.com/flyteorg/flyte/v2/flytestdlib/config"
	"github.com/flyteorg/flyte/v2/flytestdlib/promutils"
)

func TestHandleCreatesResourceOnTheCallThatGrantsItsToken(t *testing.T) {
	ctx := context.Background()

	tID := &coreMocks.TaskExecutionID{}
	tID.EXPECT().GetGeneratedName().Return("abc")
	tMeta := &coreMocks.TaskExecutionMetadata{}
	tMeta.EXPECT().GetTaskExecutionID().Return(tID)
	rm := &coreMocks.ResourceManager{}
	rm.EXPECT().AllocateResource(mock.Anything, core.ResourceNamespace("ns"), "abc", mock.Anything).
		Return(core.AllocationStatusGranted, nil)
	reader := &coreMocks.PluginStateReader{}
	reader.EXPECT().Get(mock.Anything).Return(0, nil)
	var saved *webapi.State
	writer := &coreMocks.PluginStateWriter{}
	writer.EXPECT().Put(mock.Anything, mock.Anything).Run(func(_ uint8, v interface{}) {
		saved = v.(*webapi.State)
	}).Return(nil)
	tCtx := &coreMocks.TaskExecutionContext{}
	tCtx.EXPECT().TaskExecutionMetadata().Return(tMeta)
	tCtx.EXPECT().ResourceManager().Return(rm)
	tCtx.EXPECT().PluginStateReader().Return(reader)
	tCtx.EXPECT().PluginStateWriter().Return(writer)

	p := newPluginWithProperties(webapi.PluginConfig{
		ResourceQuotas: map[core.ResourceNamespace]int{"ns": 1},
	})
	p.EXPECT().ResourceRequirements(mock.Anything, mock.Anything).Return("ns", core.ResourceConstraintsSpec{}, nil)
	p.EXPECT().Create(mock.Anything, mock.Anything).Return("remote-job", nil, nil)
	cache := &cacheMocks.AutoRefresh{}
	cache.EXPECT().GetOrCreate("abc", mock.Anything).Return(CacheItem{}, nil)

	plugin := CorePlugin{
		id:             "test",
		p:              p,
		cache:          cache,
		tokenAllocator: newTokenAllocator(clock.RealClock{}),
		metrics:        newMetrics(promutils.NewTestScope()),
	}
	transition, err := plugin.Handle(ctx, tCtx)

	assert.NoError(t, err)
	assert.Equal(t, core.PhaseQueued, transition.Info().Phase())
	assert.Equal(t, webapi.PhaseResourcesCreated, saved.Phase)
	assert.Equal(t, "remote-job", saved.ResourceMeta)
}

func Test_validateConfig(t *testing.T) {
	t.Run("In range", func(t *testing.T) {
		cfg := webapi.PluginConfig{
			ReadRateLimiter: webapi.RateLimiterConfig{
				QPS:   10,
				Burst: 100,
			},
			WriteRateLimiter: webapi.RateLimiterConfig{
				QPS:   10,
				Burst: 100,
			},
			Caching: webapi.CachingConfig{
				Size:           10,
				ResyncInterval: config.Duration{Duration: 10 * time.Second},
				Workers:        10,
			},
		}

		assert.NoError(t, validateConfig(cfg))
	})

	t.Run("Below min", func(t *testing.T) {
		cfg := webapi.PluginConfig{
			ReadRateLimiter: webapi.RateLimiterConfig{
				QPS:   0,
				Burst: 0,
			},
			WriteRateLimiter: webapi.RateLimiterConfig{
				QPS:   0,
				Burst: 0,
			},
			Caching: webapi.CachingConfig{
				Size:           0,
				ResyncInterval: config.Duration{Duration: 0 * time.Second},
				Workers:        0,
			},
		}

		err := validateConfig(cfg)
		assert.Error(t, err)
		assert.Equal(t, "\ncache size is expected to be between 10 and 500000. Provided value is 0\nworkers count is expected to be between 1 and 10000. Provided value is 0\nresync interval is expected to be between 5 and 3600. Provided value is 0\nread burst is expected to be between 5 and 10000. Provided value is 0\nread qps is expected to be between 1 and 100000. Provided value is 0\nwrite burst is expected to be between 5 and 10000. Provided value is 0\nwrite qps is expected to be between 1 and 100000. Provided value is 0", err.Error())
	})

	t.Run("Above max", func(t *testing.T) {
		cfg := webapi.PluginConfig{
			ReadRateLimiter: webapi.RateLimiterConfig{
				QPS:   1000,
				Burst: 1000000,
			},
			WriteRateLimiter: webapi.RateLimiterConfig{
				QPS:   1000,
				Burst: 1000000,
			},
			Caching: webapi.CachingConfig{
				Size:           1000000000,
				ResyncInterval: config.Duration{Duration: 10000 * time.Hour},
				Workers:        1000000000,
			},
		}

		err := validateConfig(cfg)
		assert.Error(t, err)
		assert.Equal(t, "\ncache size is expected to be between 10 and 500000. Provided value is 1000000000\nworkers count is expected to be between 1 and 10000. Provided value is 1000000000\nresync interval is expected to be between 5 and 3600. Provided value is 3.6e+07\nread burst is expected to be between 5 and 10000. Provided value is 1000000\nwrite burst is expected to be between 5 and 10000. Provided value is 1000000", err.Error())
	})
}

func TestCreateRemotePlugin(t *testing.T) {
	CreateRemotePlugin(webapi.PluginEntry{
		ID:                 "MyTestPlugin",
		SupportedTaskTypes: []core.TaskType{"test-task"},
		PluginLoader: func(ctx context.Context, iCtx webapi.PluginSetupContext) (webapi.AsyncPlugin, error) {
			return newPluginWithProperties(webapi.PluginConfig{
				Caching: webapi.CachingConfig{
					Size: 10,
				},
			}), nil
		},
		IsDefault:           false,
		DefaultForTaskTypes: []core.TaskType{"test-task"},
	})
}
