package plugin

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	toolscache "k8s.io/client-go/tools/cache"
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache/informertest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllertest"

	executorConfig "github.com/flyteorg/flyte/v2/executor/pkg/config"
	pluginsCore "github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/core"
	pluginsCoreMock "github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/core/mocks"
	k8sPlugin "github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/k8s"
	k8sMocks "github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/k8s/mocks"
	"github.com/flyteorg/flyte/v2/flytestdlib/promutils"
)

// mockCorePlugin is a minimal pluginsCore.Plugin for use in tests.
type mockCorePlugin struct{ id string }

func (m *mockCorePlugin) GetID() string { return m.id }
func (m *mockCorePlugin) GetProperties() pluginsCore.PluginProperties {
	return pluginsCore.PluginProperties{}
}
func (m *mockCorePlugin) Handle(_ context.Context, _ pluginsCore.TaskExecutionContext) (pluginsCore.Transition, error) {
	return pluginsCore.Transition{}, nil
}
func (m *mockCorePlugin) Abort(_ context.Context, _ pluginsCore.TaskExecutionContext) error {
	return nil
}
func (m *mockCorePlugin) Finalize(_ context.Context, _ pluginsCore.TaskExecutionContext) error {
	return nil
}

// mockPluginRegistry implements PluginRegistryIface with configurable entries.
type mockPluginRegistry struct {
	corePlugins []pluginsCore.PluginEntry
	k8sPlugins  []k8sPlugin.PluginEntry
}

func (m *mockPluginRegistry) GetCorePlugins() []pluginsCore.PluginEntry { return m.corePlugins }
func (m *mockPluginRegistry) GetK8sPlugins() []k8sPlugin.PluginEntry    { return m.k8sPlugins }

// coreEntry builds a PluginEntry backed by a mockCorePlugin.
func coreEntry(id string, taskTypes ...string) pluginsCore.PluginEntry {
	p := &mockCorePlugin{id: id}
	return pluginsCore.PluginEntry{
		ID:                  id,
		RegisteredTaskTypes: taskTypes,
		LoadPlugin: func(_ context.Context, _ pluginsCore.SetupContext) (pluginsCore.Plugin, error) {
			return p, nil
		},
	}
}

func newTestRegistry(reg PluginRegistryIface) *Registry {
	setupCtx := NewSetupContext(nil, nil, nil, nil, nil, "TaskAction", promutils.NewTestScope())
	return NewRegistry(setupCtx, reg)
}

// All compiled-in plugins are loaded.
func TestRegistry_LoadsAllPlugins(t *testing.T) {
	reg := &mockPluginRegistry{
		corePlugins: []pluginsCore.PluginEntry{
			coreEntry("container", "container"),
			coreEntry("sidecar", "sidecar"),
		},
	}
	r := newTestRegistry(reg)
	require.NoError(t, r.Initialize(context.Background()))

	p, err := r.ResolvePlugin("container")
	require.NoError(t, err)
	assert.Equal(t, "container", p.GetID())

	p, err = r.ResolvePlugin("sidecar")
	require.NoError(t, err)
	assert.Equal(t, "sidecar", p.GetID())
}

// 3.5 DefaultForTaskTypes routes a task type to a different loaded plugin.
func TestRegistry_DefaultForTaskTypes_Override(t *testing.T) {
	require.NoError(t, executorConfig.SetTaskPluginConfig(&executorConfig.TaskPluginConfig{
		DefaultForTaskTypes: map[string]string{"sidecar": "container"},
	}))
	t.Cleanup(func() { _ = executorConfig.SetTaskPluginConfig(&executorConfig.TaskPluginConfig{}) })

	reg := &mockPluginRegistry{
		corePlugins: []pluginsCore.PluginEntry{
			coreEntry("container", "container"),
			coreEntry("sidecar", "sidecar"),
		},
	}
	r := newTestRegistry(reg)
	require.NoError(t, r.Initialize(context.Background()))

	// sidecar task type must now resolve to the container plugin
	p, err := r.ResolvePlugin("sidecar")
	require.NoError(t, err)
	assert.Equal(t, "container", p.GetID())

	// container task type is unaffected
	p, err = r.ResolvePlugin("container")
	require.NoError(t, err)
	assert.Equal(t, "container", p.GetID())
}

// 3.6 DefaultForTaskTypes with an unknown plugin ID does not panic and leaves routing unchanged.
func TestRegistry_DefaultForTaskTypes_UnknownPluginID(t *testing.T) {
	require.NoError(t, executorConfig.SetTaskPluginConfig(&executorConfig.TaskPluginConfig{
		DefaultForTaskTypes: map[string]string{"container": "nonexistent-plugin"},
	}))
	t.Cleanup(func() { _ = executorConfig.SetTaskPluginConfig(&executorConfig.TaskPluginConfig{}) })

	reg := &mockPluginRegistry{
		corePlugins: []pluginsCore.PluginEntry{
			coreEntry("container", "container"),
		},
	}
	r := newTestRegistry(reg)
	require.NoError(t, r.Initialize(context.Background()))

	// routing for container must remain as the original container plugin
	p, err := r.ResolvePlugin("container")
	require.NoError(t, err)
	assert.Equal(t, "container", p.GetID())
}

// countingInformer counts the handlers registered on it, so a test can tell how many
// event watchers subscribed to the Event informer.
type countingInformer struct {
	*controllertest.FakeInformer
	handlers int
}

func (i *countingInformer) AddEventHandler(
	handler toolscache.ResourceEventHandler,
) (toolscache.ResourceEventHandlerRegistration, error) {
	i.handlers++
	return i.FakeInformer.AddEventHandler(handler)
}

// countingCache returns the same countingInformer for every informer request.
type countingCache struct {
	*informertest.FakeInformers
	informer *countingInformer
}

func (c *countingCache) GetInformer(
	_ context.Context,
	_ client.Object,
	_ ...ctrlcache.InformerGetOption,
) (ctrlcache.Informer, error) {
	return c.informer, nil
}

// All k8s plugins share one event watcher, so only one handler subscribes to the Event informer.
func TestRegistry_K8sPluginsShareOneEventWatcher(t *testing.T) {
	informer := &countingInformer{FakeInformer: &controllertest.FakeInformer{}}
	kubeClient := &pluginsCoreMock.KubeClient{}
	kubeClient.EXPECT().GetCache().Return(&countingCache{
		FakeInformers: &informertest.FakeInformers{},
		informer:      informer,
	})

	reg := &mockPluginRegistry{
		k8sPlugins: []k8sPlugin.PluginEntry{
			{ID: "pod", RegisteredTaskTypes: []string{"python"}, Plugin: &k8sMocks.Plugin{}},
			{ID: "dask", RegisteredTaskTypes: []string{"dask"}, Plugin: &k8sMocks.Plugin{}},
		},
	}
	setupCtx := NewSetupContext(kubeClient, nil, nil, nil, nil, "TaskAction", promutils.NewTestScope())
	r := NewRegistry(setupCtx, reg)
	require.NoError(t, r.Initialize(context.Background()))

	assert.Equal(t, 1, informer.handlers)

	p, err := r.ResolvePlugin("python")
	require.NoError(t, err)
	assert.Equal(t, "pod", p.GetID())

	p, err = r.ResolvePlugin("dask")
	require.NoError(t, err)
	assert.Equal(t, "dask", p.GetID())
}

// With an Event cache set, the event watcher subscribes to it and not to the kube client's cache.
func TestRegistry_EventWatcherUsesEventCache(t *testing.T) {
	kubeCacheInformer := &countingInformer{FakeInformer: &controllertest.FakeInformer{}}
	kubeClient := &pluginsCoreMock.KubeClient{}
	kubeClient.EXPECT().GetCache().Return(&countingCache{
		FakeInformers: &informertest.FakeInformers{},
		informer:      kubeCacheInformer,
	}).Maybe()

	eventCacheInformer := &countingInformer{FakeInformer: &controllertest.FakeInformer{}}
	eventCache := &countingCache{
		FakeInformers: &informertest.FakeInformers{},
		informer:      eventCacheInformer,
	}

	reg := &mockPluginRegistry{
		k8sPlugins: []k8sPlugin.PluginEntry{
			{ID: "pod", RegisteredTaskTypes: []string{"python"}, Plugin: &k8sMocks.Plugin{}},
		},
	}
	setupCtx := NewSetupContext(kubeClient, nil, nil, nil, nil, "TaskAction", promutils.NewTestScope())
	r := NewRegistry(setupCtx, reg, WithEventCache(eventCache))
	require.NoError(t, r.Initialize(context.Background()))

	assert.Equal(t, 1, eventCacheInformer.handlers)
	assert.Equal(t, 0, kubeCacheInformer.handlers)
}
