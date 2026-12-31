package flytek8s

import (
	"context"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"

	//propellerCfg "github.com/flyteorg/flyte/flytepropeller/pkg/controller/config"
	pluginsCore "github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/core"
	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/flytek8s/config"
	"github.com/flyteorg/flyte/v2/flytestdlib/contextutils"
	"github.com/flyteorg/flyte/v2/flytestdlib/telemetry"
)

const (
	flyteExecutionURL = "FLYTE_EXECUTION_URL"
)

func GetContextEnvVars(ownerCtx context.Context) []v1.EnvVar {
	var envVars []v1.EnvVar

	if ownerCtx == nil {
		return envVars
	}

	// Injecting useful env vars from the context
	if wfName := contextutils.Value(ownerCtx, contextutils.WorkflowIDKey); wfName != "" {
		envVars = append(envVars,
			v1.EnvVar{
				Name:  "FLYTE_INTERNAL_EXECUTION_WORKFLOW",
				Value: wfName,
			},
		)
	}
	return envVars
}

func GetExecutionEnvVars(id pluginsCore.TaskExecutionID, consoleURL string) []v1.EnvVar {

	if id == nil || id.GetID().NodeExecutionId == nil || id.GetID().NodeExecutionId.ExecutionId == nil {
		return []v1.EnvVar{}
	}

	// Execution level env variables.
	nodeExecutionID := id.GetID().NodeExecutionId.ExecutionId
	attemptNumber := strconv.Itoa(int(id.GetID().RetryAttempt))
	envVars := []v1.EnvVar{
		{
			Name:  "FLYTE_INTERNAL_EXECUTION_ID",
			Value: nodeExecutionID.Name,
		},
		{
			Name:  "FLYTE_INTERNAL_EXECUTION_PROJECT",
			Value: nodeExecutionID.Project,
		},
		{
			Name:  "FLYTE_INTERNAL_EXECUTION_DOMAIN",
			Value: nodeExecutionID.Domain,
		},
		{
			// FLYTE_INTERNAL_POD_NAME
			Name: "_F_PN",
			ValueFrom: &v1.EnvVarSource{
				FieldRef: &v1.ObjectFieldSelector{
					FieldPath: "metadata.name",
				},
			},
		},
		{
			Name:  "FLYTE_ATTEMPT_NUMBER",
			Value: attemptNumber,
		},
	}

	if len(consoleURL) > 0 {
		consoleURL = strings.TrimRight(consoleURL, "/")
		envVars = append(envVars, v1.EnvVar{
			Name:  flyteExecutionURL,
			Value: fmt.Sprintf("%s/projects/%s/domains/%s/executions/%s/nodeId/%s/nodes", consoleURL, nodeExecutionID.Project, nodeExecutionID.Domain, nodeExecutionID.Name, id.GetUniqueNodeID()),
		})
	}

	// Task definition Level env variables.
	if id.GetID().TaskId != nil {
		taskID := id.GetID().TaskId

		envVars = append(envVars,
			v1.EnvVar{
				Name:  "FLYTE_INTERNAL_TASK_PROJECT",
				Value: taskID.Project,
			},
			v1.EnvVar{
				Name:  "FLYTE_INTERNAL_TASK_DOMAIN",
				Value: taskID.Domain,
			},
			v1.EnvVar{
				Name:  "FLYTE_INTERNAL_TASK_NAME",
				Value: taskID.Name,
			},
			v1.EnvVar{
				Name:  "FLYTE_INTERNAL_TASK_VERSION",
				Value: taskID.Version,
			},
			// Historic Task Definition Level env variables.
			// Remove these once SDK is migrated to use the new ones.
			v1.EnvVar{
				Name:  "FLYTE_INTERNAL_PROJECT",
				Value: taskID.Project,
			},
			v1.EnvVar{
				Name:  "FLYTE_INTERNAL_DOMAIN",
				Value: taskID.Domain,
			},
			v1.EnvVar{
				Name:  "FLYTE_INTERNAL_NAME",
				Value: taskID.Name,
			},
			v1.EnvVar{
				Name:  "FLYTE_INTERNAL_VERSION",
				Value: taskID.Version,
			})

	}
	return envVars
}

func GetLiteralOffloadingEnvVars() []v1.EnvVar {
	// TODO @pvditt fix
	//propellerConfig := propellerCfg.GetConfig()
	//if !propellerConfig.LiteralOffloadingConfig.Enabled {
	//	return []v1.EnvVar{}
	//}

	envVars := []v1.EnvVar{}
	//if propellerConfig.LiteralOffloadingConfig.MinSizeInMBForOffloading > 0 {
	//	envVars = append(envVars,
	//		v1.EnvVar{
	//			Name:  "_F_L_MIN_SIZE_MB",
	//			Value: strconv.FormatInt(propellerConfig.LiteralOffloadingConfig.MinSizeInMBForOffloading, 10),
	//		},
	//	)
	//}
	//if propellerConfig.LiteralOffloadingConfig.MaxSizeInMBForOffloading > 0 {
	//	envVars = append(envVars,
	//		v1.EnvVar{
	//			Name:  "_F_L_MAX_SIZE_MB",
	//			Value: strconv.FormatInt(propellerConfig.LiteralOffloadingConfig.MaxSizeInMBForOffloading, 10),
	//		},
	//	)
	//}
	return envVars
}

// DecorateEnvVars adds the system, execution and platform env vars to a container's own. In rising priority:
// defaultEnvironmentVariables, the container's env, taskEnvironmentVariables, then what the system sets.
func DecorateEnvVars(ctx context.Context, envVars []v1.EnvVar, envFroms []v1.EnvFromSource, taskEnvironmentVariables, defaultEnvironmentVariables map[string]string, id pluginsCore.TaskExecutionID, consoleURL string) ([]v1.EnvVar, []v1.EnvFromSource) {
	systemEnvVars := GetContextEnvVars(ctx)
	systemEnvVars = append(systemEnvVars, GetExecutionEnvVars(id, consoleURL)...)
	systemEnvVars = append(systemEnvVars, GetLiteralOffloadingEnvVars()...)
	envVars = append(envVars, systemEnvVars...)

	// Added after the env vars above so a default can reference them with $(NAME), which only
	// resolves names defined earlier. A key set anywhere else is skipped, not just outranked:
	// dedupeEnvVars would otherwise move the winning value up to the default's position.
	setNames := make(map[string]struct{}, len(envVars))
	for _, ev := range envVars {
		setNames[ev.Name] = struct{}{}
	}
	for _, k := range slices.Sorted(maps.Keys(defaultEnvironmentVariables)) {
		_, set := setNames[k]
		_, overridden := taskEnvironmentVariables[k]
		if !set && !overridden {
			envVars = append(envVars, v1.EnvVar{Name: k, Value: defaultEnvironmentVariables[k]})
		}
	}

	// Execution metadata env vars come from the run spec, which users control, so
	// they cannot replace a value the system sets for this execution.
	systemNames := make(map[string]struct{}, len(systemEnvVars))
	for _, ev := range systemEnvVars {
		systemNames[ev.Name] = struct{}{}
	}
	for k, v := range taskEnvironmentVariables {
		if _, ok := systemNames[k]; ok {
			continue
		}
		envVars = append(envVars, v1.EnvVar{Name: k, Value: v})
	}
	for k, v := range config.GetK8sPluginConfig().DefaultEnvVars {
		envVars = append(envVars, v1.EnvVar{Name: k, Value: v})
	}
	for k, envVarName := range config.GetK8sPluginConfig().DefaultEnvVarsFromEnv {
		value := os.Getenv(envVarName)
		envVars = append(envVars, v1.EnvVar{Name: k, Value: value})
	}
	// A deployment that opted out of telemetry opts out its task pods too, so
	// the SDK inside them stays quiet. Last, so the task env cannot undo it.
	if telemetry.Disabled() {
		envVars = append(envVars, v1.EnvVar{Name: telemetry.DisableEnvVar, Value: "1"})
	}

	for _, secretName := range config.GetK8sPluginConfig().DefaultEnvFromSecrets {
		optional := true
		secretRef := v1.SecretEnvSource{LocalObjectReference: v1.LocalObjectReference{Name: secretName}, Optional: &optional}
		envFroms = append(envFroms, v1.EnvFromSource{SecretRef: &secretRef})
	}

	for _, cmName := range config.GetK8sPluginConfig().DefaultEnvFromConfigMaps {
		optional := true
		cmRef := v1.ConfigMapEnvSource{LocalObjectReference: v1.LocalObjectReference{Name: cmName}, Optional: &optional}
		envFroms = append(envFroms, v1.EnvFromSource{ConfigMapRef: &cmRef})
	}

	return dedupeEnvVars(envVars), envFroms
}

// dedupeEnvVars collapses repeated env var names, keeping the first occurrence's position and the
// last occurrence's value — the value kubelet resolves for a Pod, where duplicates are tolerated.
// CRD-backed resources (JobSet, RayJob, SparkApplication, ...) declare container `env` as a
// listType=map keyed by name, so the API server rejects a duplicate outright. A task-spec env var
// that also arrives through the execution metadata — e.g. _F_SYS_PATH, baked in at deploy time and
// re-sent on the run spec — must therefore not reach them twice.
func dedupeEnvVars(envVars []v1.EnvVar) []v1.EnvVar {
	if len(envVars) == 0 {
		return envVars
	}
	out := make([]v1.EnvVar, 0, len(envVars))
	index := make(map[string]int, len(envVars))
	for _, ev := range envVars {
		if i, seen := index[ev.Name]; seen {
			out[i] = ev
			continue
		}
		index[ev.Name] = len(out)
		out = append(out, ev)
	}
	return out
}

func GetPodTolerations(interruptible bool, resourceRequirements ...v1.ResourceRequirements) []v1.Toleration {
	// 1. Get the tolerations for the resources requested
	var tolerations []v1.Toleration
	resourceNames := sets.NewString()
	for _, resources := range resourceRequirements {
		for r := range resources.Limits {
			resourceNames.Insert(r.String())
		}
		for r := range resources.Requests {
			resourceNames.Insert(r.String())
		}
	}

	// A per-partition accelerator resource such as nvidia.com/mig-1g.5gb also picks up the
	// tolerations of its device class's resource name, since the partitioned nodes are tainted
	// like any other node of that class.
	for _, r := range resourceNames.UnsortedList() {
		if base, ok := acceleratorBaseResourceName(v1.ResourceName(r)); ok {
			resourceNames.Insert(base.String())
		}
	}

	resourceTols := config.GetK8sPluginConfig().ResourceTolerations
	for _, r := range resourceNames.UnsortedList() {
		if v, ok := resourceTols[v1.ResourceName(r)]; ok {
			tolerations = append(tolerations, v...)
		}
	}

	// 2. Get the tolerations for interruptible pods
	if interruptible {
		tolerations = append(tolerations, config.GetK8sPluginConfig().InterruptibleTolerations...)
	}

	// 3. Add default tolerations
	tolerations = append(tolerations, config.GetK8sPluginConfig().DefaultTolerations...)

	return tolerations
}
