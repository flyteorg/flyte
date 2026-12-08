package plugin

import (
	"context"
	"fmt"
	"sync"

	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"

	executorConfig "github.com/flyteorg/flyte/v2/executor/pkg/config"
	executorK8s "github.com/flyteorg/flyte/v2/executor/pkg/plugin/k8s"
	pluginsCore "github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/core"
	k8sPlugin "github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/k8s"
	"github.com/flyteorg/flyte/v2/flytestdlib/logger"
)

// PluginRegistryIface provides access to registered plugin entries.
type PluginRegistryIface interface {
	GetCorePlugins() []pluginsCore.PluginEntry
	GetK8sPlugins() []k8sPlugin.PluginEntry
}

// Registry resolves a pluginsCore.Plugin for a given task type by wrapping the global
// plugin registry. K8s plugins are wrapped in a PluginManager; core plugins are loaded
// via their PluginLoader.
type Registry struct {
	mu sync.RWMutex

	setupCtx       pluginsCore.SetupContext
	pluginRegistry PluginRegistryIface

	// taskType -> pluginsCore.Plugin
	plugins       map[string]pluginsCore.Plugin
	defaultPlugin pluginsCore.Plugin
	initialized   bool

	// eventCache is the cache the k8s plugins' event watcher reads Events from. When it is
	// nil, the watcher uses the kube client's cache.
	eventCache ctrlcache.Cache
}

// RegistryOption configures a Registry.
type RegistryOption func(*Registry)

// WithEventCache makes the k8s plugins' event watcher read Events from the given cache
// instead of the kube client's cache.
func WithEventCache(eventCache ctrlcache.Cache) RegistryOption {
	return func(r *Registry) {
		r.eventCache = eventCache
	}
}

// NewRegistry creates a Registry backed by the given plugin source and setup context.
func NewRegistry(setupCtx pluginsCore.SetupContext, pluginRegistry PluginRegistryIface, opts ...RegistryOption) *Registry {
	r := &Registry{
		setupCtx:       setupCtx,
		pluginRegistry: pluginRegistry,
		plugins:        make(map[string]pluginsCore.Plugin),
	}
	for _, opt := range opts {
		opt(r)
	}
	return r
}

// Initialize loads all registered plugins. Must be called once during startup.
func (r *Registry) Initialize(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.initialized {
		return nil
	}

	// Every k8s plugin shares one event watcher, so each event is stored once. It is built for
	// the first k8s plugin, so an executor without k8s plugins never subscribes to events.
	var eventWatcher executorK8s.ObjectEventWatcher

	// Load k8s plugins
	for _, entry := range r.pluginRegistry.GetK8sPlugins() {
		if entry.ClusterPlugin != nil {
			logger.Infof(ctx, "Skipping k8s plugin %q: cluster plugin entries are not supported by the executor", entry.ID)
			continue
		}
		if entry.Plugin == nil {
			return fmt.Errorf("invalid k8s plugin entry %q: Plugin is nil", entry.ID)
		}
		if eventWatcher == nil {
			eventCache := r.eventCache
			if eventCache == nil {
				eventCache = r.setupCtx.KubeClient().GetCache()
			}
			watcher, err := executorK8s.NewObjectEventWatcher(ctx, eventCache)
			if err != nil {
				return fmt.Errorf("failed to initialize k8s object event watcher: %w", err)
			}
			eventWatcher = watcher
		}
		pm := executorK8s.NewPluginManager(
			entry.ID,
			entry.Plugin,
			r.setupCtx.KubeClient(),
			eventWatcher,
		)

		for _, taskType := range entry.RegisteredTaskTypes {
			if existing, ok := r.plugins[taskType]; ok {
				logger.Warnf(ctx, "Task type %q already registered by plugin %q, overwriting with %q",
					taskType, existing.GetID(), entry.ID)
			}
			r.plugins[taskType] = pm
		}

		if entry.IsDefault {
			if r.defaultPlugin != nil {
				logger.Warnf(ctx, "Multiple default plugins found, overwriting %q with %q",
					r.defaultPlugin.GetID(), entry.ID)
			}
			r.defaultPlugin = pm
		}

		logger.Infof(ctx, "Registered k8s plugin [%s] for task types %v", entry.ID, entry.RegisteredTaskTypes)
	}

	// Load core plugins
	for _, entry := range r.pluginRegistry.GetCorePlugins() {
		plugin, err := pluginsCore.LoadPlugin(ctx, r.setupCtx, entry)
		if err != nil {
			return fmt.Errorf("failed to load core plugin %s: %w", entry.ID, err)
		}

		for _, taskType := range entry.RegisteredTaskTypes {
			if existing, ok := r.plugins[taskType]; ok {
				logger.Warnf(ctx, "Task type %q already registered by plugin %q, overwriting with %q",
					taskType, existing.GetID(), entry.ID)
			}
			r.plugins[taskType] = plugin
		}

		if entry.IsDefault && r.defaultPlugin == nil {
			r.defaultPlugin = plugin
		}

		logger.Infof(ctx, "Registered core plugin [%s] for task types %v", entry.ID, entry.RegisteredTaskTypes)
	}

	// Apply defaultForTaskTypes overrides from config. Runs after all plugins are
	// loaded so any plugin ID (k8s or core) can be referenced.
	for taskType, pluginID := range executorConfig.GetTaskPluginConfig().DefaultForTaskTypes {
		var found pluginsCore.Plugin
		for _, pm := range r.plugins {
			if pm.GetID() == pluginID {
				found = pm
				break
			}
		}
		if found != nil {
			r.plugins[taskType] = found
			logger.Infof(ctx, "Overriding task type %q to use plugin %q (from default-for-task-types config)", taskType, pluginID)
		} else {
			logger.Warnf(ctx, "default-for-task-types: plugin %q not found for task type %q override", pluginID, taskType)
		}
	}

	r.initialized = true
	return nil
}

// ResolvePlugin returns the plugin registered for the given task type.
// Falls back to the default plugin if no specific match is found.
func (r *Registry) ResolvePlugin(taskType string) (pluginsCore.Plugin, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	if p, ok := r.plugins[taskType]; ok {
		return p, nil
	}

	if r.defaultPlugin != nil {
		return r.defaultPlugin, nil
	}

	return nil, fmt.Errorf("no plugin registered for task type %q and no default plugin available", taskType)
}
