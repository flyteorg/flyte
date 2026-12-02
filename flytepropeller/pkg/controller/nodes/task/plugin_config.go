package task

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/kubernetes"

	"github.com/flyteorg/flyte/flyteplugins/go/tasks/pluginmachinery/core"
	k8sconfig "github.com/flyteorg/flyte/flyteplugins/go/tasks/pluginmachinery/flytek8s/config"
	"github.com/flyteorg/flyte/flytepropeller/pkg/controller/nodes/task/backoff"
	"github.com/flyteorg/flyte/flytepropeller/pkg/controller/nodes/task/config"
	"github.com/flyteorg/flyte/flytepropeller/pkg/controller/nodes/task/k8s"
	"github.com/flyteorg/flyte/flytestdlib/logger"
)

var once sync.Once

func WranglePluginsAndGenerateFinalList(ctx context.Context, cfg *config.TaskPluginConfig, pr PluginRegistryIface,
	kubeClientset kubernetes.Interface) (enabledPlugins []core.PluginEntry, defaultForTaskTypes map[pluginID][]taskType, err error) {
	if cfg == nil {
		return nil, nil, fmt.Errorf("unable to initialize plugin list, cfg is a required argument")
	}

	// Register the GRPC plugin after the config is loaded
	pluginsConfigMeta, err := cfg.GetEnabledPlugins()

	if err != nil {
		return nil, nil, err
	}

	allPluginsEnabled := false
	if pluginsConfigMeta.EnabledPlugins.Len() == 0 {
		allPluginsEnabled = true
	}

	logger.Infof(ctx, "Enabled plugins: %v", pluginsConfigMeta.EnabledPlugins.List())
	logger.Infof(ctx, "Loading core Plugins, plugin configuration [all plugins enabled: %v]", allPluginsEnabled)
	for _, cpe := range pr.GetCorePlugins() {
		id := strings.ToLower(cpe.ID)
		if !allPluginsEnabled && !pluginsConfigMeta.EnabledPlugins.Has(id) {
			logger.Infof(ctx, "Plugin [%s] is DISABLED (not found in enabled plugins list).", id)
		} else {
			logger.Infof(ctx, "Plugin [%s] ENABLED", id)
			enabledPlugins = append(enabledPlugins, cpe)
		}
	}

	// Create a single backOffManager for all the plugins
	backOffController := backoff.NewController(ctx)

	// Create a single resource monitor object for all plugins to use
	monitorIndex := k8s.NewResourceMonitorIndex()

	k8sPlugins := pr.GetK8sPlugins()
	enabledK8sPluginIDs := sets.NewString()
	for i := range k8sPlugins {
		kpe := k8sPlugins[i]
		id := strings.ToLower(kpe.ID)
		if !allPluginsEnabled && !pluginsConfigMeta.EnabledPlugins.Has(id) {
			logger.Infof(ctx, "K8s Plugin [%s] is DISABLED (not found in enabled plugins list).", id)
		} else {
			logger.Infof(ctx, "K8s Plugin [%s] is ENABLED.", id)
			enabledK8sPluginIDs.Insert(id)
			plugin := core.PluginEntry{
				ID:                  id,
				RegisteredTaskTypes: kpe.RegisteredTaskTypes,
				LoadPlugin: func(ctx context.Context, iCtx core.SetupContext) (plugin core.Plugin, e error) {
					return k8s.NewPluginManagerWithBackOff(ctx, iCtx, kpe, backOffController, monitorIndex, kubeClientset)
				},
				IsDefault: kpe.IsDefault,
			}
			enabledPlugins = append(enabledPlugins, plugin)
		}
	}

	if unknown := unknownDeleteResourceOnFinalizeExcludedPlugins(
		k8sconfig.GetK8sPluginConfig().DeleteResourceOnFinalizeExcludedPlugins, enabledK8sPluginIDs); len(unknown) > 0 {
		logger.Warnf(ctx, "k8s.delete-resource-on-finalize-excluded-plugins contains IDs %v that don't match any enabled "+
			"k8s plugin and will have no effect. Enabled k8s plugins: %v", unknown, enabledK8sPluginIDs.List())
	}

	return enabledPlugins, pluginsConfigMeta.AllDefaultForTaskTypes, nil
}

// unknownDeleteResourceOnFinalizeExcludedPlugins returns the excluded plugin IDs that don't match an enabled k8s plugin.
func unknownDeleteResourceOnFinalizeExcludedPlugins(excluded []string, enabledK8sPluginIDs sets.String) []string {
	var unknown []string
	for _, id := range excluded {
		if !enabledK8sPluginIDs.Has(strings.ToLower(id)) {
			unknown = append(unknown, id)
		}
	}
	return unknown
}
