package flytek8s

import (
	"context"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/errors"
	pluginscore "github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/core"
	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/core/template"
	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/flytek8s/config"
	"github.com/flyteorg/flyte/v2/flytestdlib/logger"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/core"
)

const resourceGPU = "gpu"

// ResourceNvidiaGPU is the name of the Nvidia GPU resource.
// Copied from: k8s.io/autoscaler/cluster-autoscaler/utils/gpu/gpu.go
const ResourceNvidiaGPU = "nvidia.com/gpu"

// Specifies whether resource resolution should assign unset resource requests or limits from platform defaults
// or existing container values.
const assignIfUnset = true

func MergeResources(in v1.ResourceRequirements, out *v1.ResourceRequirements) {
	if out.Limits == nil {
		out.Limits = in.Limits
	} else if in.Limits != nil {
		for key, val := range in.Limits {
			out.Limits[key] = val
		}
	}
	if out.Requests == nil {
		out.Requests = in.Requests
	} else if in.Requests != nil {
		for key, val := range in.Requests {
			out.Requests[key] = val
		}
	}
}

type ResourceRequirement struct {
	Request resource.Quantity
	Limit   resource.Quantity
}

func resolvePlatformDefaults(platformResources v1.ResourceRequirements, configCPU, configMemory resource.Quantity) v1.ResourceRequirements {
	if len(platformResources.Requests) == 0 {
		platformResources.Requests = make(v1.ResourceList)
	}

	if _, ok := platformResources.Requests[v1.ResourceCPU]; !ok {
		platformResources.Requests[v1.ResourceCPU] = configCPU
	}

	if _, ok := platformResources.Requests[v1.ResourceMemory]; !ok {
		platformResources.Requests[v1.ResourceMemory] = configMemory
	}

	if len(platformResources.Limits) == 0 {
		platformResources.Limits = make(v1.ResourceList)
	}

	return platformResources
}

// AdjustOrDefaultResource validates resources conform to platform limits and assigns defaults for Request and Limit values by
// using the Request when the Limit is unset, and vice versa. When mirrorLimitsRequest is false and platformLimit is
// set, an unset Limit takes platformLimit instead of the Request.
func AdjustOrDefaultResource(request, limit, platformDefault, platformLimit resource.Quantity,
	mirrorLimitsRequest bool) ResourceRequirement {
	if request.IsZero() {
		if !limit.IsZero() {
			request = limit
		} else {
			request = platformDefault
		}
	}

	if limit.IsZero() {
		if !mirrorLimitsRequest && !platformLimit.IsZero() {
			limit = platformLimit
		} else {
			limit = request
		}
	}

	return ensureResourceRange(request, limit, platformLimit)
}

func ensureResourceLimit(value, limit resource.Quantity) resource.Quantity {
	if value.IsZero() || limit.IsZero() {
		return value
	}

	if value.Cmp(limit) == 1 {
		return limit
	}

	return value
}

// ensureResourceRange doesn't assign resources unless they need to be adjusted downwards
func ensureResourceRange(request, limit, platformLimit resource.Quantity) ResourceRequirement {
	// Ensure request is < platformLimit
	request = ensureResourceLimit(request, platformLimit)
	// Ensure limit is < platformLimit
	limit = ensureResourceLimit(limit, platformLimit)
	// Ensure request is < limit
	request = ensureResourceLimit(request, limit)

	return ResourceRequirement{
		Request: request,
		Limit:   limit,
	}
}

func adjustResourceRequirement(resourceName v1.ResourceName, resourceRequirements,
	platformResources v1.ResourceRequirements, assignIfUnset, mirrorLimitsRequest bool) {

	var resourceValue ResourceRequirement
	if assignIfUnset {
		resourceValue = AdjustOrDefaultResource(resourceRequirements.Requests[resourceName],
			resourceRequirements.Limits[resourceName], platformResources.Requests[resourceName],
			platformResources.Limits[resourceName], mirrorLimitsRequest)
	} else {
		resourceValue = ensureResourceRange(resourceRequirements.Requests[resourceName],
			resourceRequirements.Limits[resourceName], platformResources.Limits[resourceName])
	}

	resourceRequirements.Requests[resourceName] = resourceValue.Request
	resourceRequirements.Limits[resourceName] = resourceValue.Limit
}

// SanitizeGPUResourceRequirements converts generic 'gpu' resource requirements to the desired accelerator resource name.
// When the accelerator asks for a partition and its device class sets PartitionResourceName, the
// desired name is the rendered per-partition resource, and requirements already expressed in the
// device class's ResourceName are moved to it as well, keeping the same count.
func SanitizeGPUResourceRequirements(resources *v1.ResourceRequirements, accelerator *core.GPUAccelerator) {
	// The Apple Silicon GPU is reached through the devbox's host bridge, not a device plugin, so
	// there is no k8s resource to translate the request into. This keeps the primary container clean
	// early; ApplyAppleSiliconBridge strips every container again after pod templates merge, and that
	// pass is the authoritative one (it also covers apps, which don't come through here).
	if IsAppleSilicon(accelerator) {
		stripAcceleratorResources(resources)
		return
	}
	resourceName := config.GetK8sPluginConfig().GpuResourceName //nolint: staticcheck
	if accelerator != nil {
		resourceName = getAcceleratorResourceName(accelerator)
		if baseName := getAcceleratorConfig(accelerator).ResourceName; baseName != resourceName {
			renameResource(resources, baseName, resourceName)
		}
	}

	renameResource(resources, resourceGPU, resourceName)
}

// renameResource moves the request and limit for resource from to resource to.
func renameResource(resources *v1.ResourceRequirements, from, to v1.ResourceName) {
	if res, found := resources.Requests[from]; found {
		resources.Requests[to] = res
		delete(resources.Requests, from)
	}

	if res, found := resources.Limits[from]; found {
		resources.Limits[to] = res
		delete(resources.Limits, from)
	}
}

// ApplyPartitionResourceName moves the device class's ResourceName to the rendered per-partition
// resource in every container of the pod spec when the accelerator asks for a partition and its
// device class sets PartitionResourceName. It covers resources that PodTemplates merge in after
// the task's own resources were sanitized. A container that already requests the per-partition
// resource keeps its value, and the device class's ResourceName is dropped.
func ApplyPartitionResourceName(podSpec *v1.PodSpec, accelerator *core.GPUAccelerator) {
	accelConfig := getAcceleratorConfig(accelerator)
	partitionName, ok := partitionResourceName(accelConfig, accelerator)
	if !ok || partitionName == accelConfig.ResourceName {
		return
	}

	for _, containers := range [][]v1.Container{podSpec.Containers, podSpec.InitContainers} {
		for i := range containers {
			for _, list := range []v1.ResourceList{containers[i].Resources.Requests, containers[i].Resources.Limits} {
				if q, found := list[accelConfig.ResourceName]; found {
					if _, exists := list[partitionName]; !exists {
						list[partitionName] = q
					}
					delete(list, accelConfig.ResourceName)
				}
			}
		}
	}
}

// acceleratorPlatformResources returns the platform resources to apply to the accelerator
// resource name. For a per-partition resource, the request and the limit are each taken from
// the platform values for that resource when set, and otherwise from the values configured for
// its device class's resource name, so a platform GPU limit also caps the number of partitions a
// task can request.
func acceleratorPlatformResources(name v1.ResourceName, platformResources v1.ResourceRequirements) v1.ResourceRequirements {
	base, ok := acceleratorBaseResourceName(name)
	if !ok || base == name {
		return platformResources
	}

	out := v1.ResourceRequirements{Requests: v1.ResourceList{}, Limits: v1.ResourceList{}}
	if q, found := platformResources.Requests[name]; found {
		out.Requests[name] = q
	} else if q, found := platformResources.Requests[base]; found {
		out.Requests[name] = q
	}
	if q, found := platformResources.Limits[name]; found {
		out.Limits[name] = q
	} else if q, found := platformResources.Limits[base]; found {
		out.Limits[name] = q
	}
	return out
}

// ApplyResourceOverrides handles resource resolution, allocation and validation. Primarily, it ensures that container
// resources do not exceed defined platformResource limits and in the case of assignIfUnset, ensures that limits and
// requests are sensibly set for resources of all types. mirrorLimitsRequest decides how an unset limit is filled, as
// described in AdjustOrDefaultResource.
func ApplyResourceOverrides(resources, platformResources v1.ResourceRequirements,
	assignIfUnset, mirrorLimitsRequest bool) v1.ResourceRequirements {
	if len(resources.Requests) == 0 {
		resources.Requests = make(v1.ResourceList)
	}

	if len(resources.Limits) == 0 {
		resources.Limits = make(v1.ResourceList)
	}

	// As a fallback, in the case the Flyte workflow object does not have platformResource defaults set, the defaults
	// come from the plugin config.
	platformResources = resolvePlatformDefaults(platformResources, config.GetK8sPluginConfig().DefaultCPURequest,
		config.GetK8sPluginConfig().DefaultMemoryRequest)

	adjustResourceRequirement(v1.ResourceCPU, resources, platformResources, assignIfUnset, mirrorLimitsRequest)
	adjustResourceRequirement(v1.ResourceMemory, resources, platformResources, assignIfUnset, mirrorLimitsRequest)

	_, ephemeralStorageRequested := resources.Requests[v1.ResourceEphemeralStorage]
	_, ephemeralStorageLimited := resources.Limits[v1.ResourceEphemeralStorage]
	_, ephemeralStorageDefaulted := platformResources.Requests[v1.ResourceEphemeralStorage]

	if ephemeralStorageRequested || ephemeralStorageLimited || (assignIfUnset && ephemeralStorageDefaulted) {
		adjustResourceRequirement(v1.ResourceEphemeralStorage, resources, platformResources, assignIfUnset,
			mirrorLimitsRequest)
	}

	// TODO: Make configurable. 1/15/2019 Flyte Cluster doesn't support setting storage requests/limits.
	// https://github.com/kubernetes/enhancements/issues/362

	// Check for accelerator resources (GPU, TPU, Neuron, etc.), including per-partition
	// resources such as nvidia.com/mig-1g.5gb.
	acceleratorResourceNames := make(map[v1.ResourceName]struct{})
	for _, list := range []v1.ResourceList{resources.Requests, resources.Limits} {
		for name := range list {
			if _, ok := acceleratorBaseResourceName(name); ok {
				acceleratorResourceNames[name] = struct{}{}
			}
		}
	}
	for acceleratorResourceName := range acceleratorResourceNames {
		// Kubernetes requires accelerator requests and limits to be equal, so an unset accelerator limit always
		// takes the request regardless of mirrorLimitsRequest.
		adjustResourceRequirement(acceleratorResourceName, resources,
			acceleratorPlatformResources(acceleratorResourceName, platformResources), assignIfUnset, true)
	}

	return resources
}

// BuildRawContainer constructs a Container based on the definition passed by the TaskExecutionContext.
func BuildRawContainer(ctx context.Context, tCtx pluginscore.TaskExecutionContext) (*v1.Container, error) {
	taskTemplate, err := tCtx.TaskReader().Read(ctx)
	if err != nil {
		logger.Warnf(ctx, "failed to read task information when trying to construct container, err: %s", err.Error())
		return nil, err
	}

	// validate arguments
	taskContainer := taskTemplate.GetContainer()
	if taskContainer == nil {
		return nil, errors.Errorf(errors.BadTaskSpecification, "unable to create container with no definition in TaskTemplate")
	}
	if tCtx.TaskExecutionMetadata().GetOverrides() == nil || tCtx.TaskExecutionMetadata().GetOverrides().GetResources() == nil {
		return nil, errors.Errorf(errors.BadTaskSpecification, "resource requirements not found for container task, required!")
	}

	// Make the container name the same as the pod name, unless it violates K8s naming conventions
	// Container names are subject to the DNS-1123 standard
	containerName := tCtx.TaskExecutionMetadata().GetTaskExecutionID().GetGeneratedName()
	if errs := validation.IsDNS1123Label(containerName); len(errs) > 0 {
		containerName = rand.String(4)
	}

	res, err := ToK8sResourceRequirements(taskContainer.Resources)
	if err != nil {
		return nil, err
	}

	container := &v1.Container{
		Name:                     containerName,
		Image:                    taskContainer.GetImage(),
		Args:                     taskContainer.GetArgs(),
		Command:                  taskContainer.GetCommand(),
		Env:                      ToK8sEnvVar(taskContainer.GetEnv()),
		TerminationMessagePolicy: v1.TerminationMessageFallbackToLogsOnError,
		Resources:                *res,
		ImagePullPolicy:          config.GetK8sPluginConfig().ImagePullPolicy,
	}

	return container, nil
}

// ToK8sContainer builds a Container based on the definition passed by the TaskExecutionContext. This involves applying
// all Flyte configuration including k8s plugins and resource requests.
func ToK8sContainer(ctx context.Context, tCtx pluginscore.TaskExecutionContext) (*v1.Container, error) {
	// build raw container
	container, err := BuildRawContainer(ctx, tCtx)
	if err != nil {
		return nil, err
	}

	// extract task template and extended resources
	taskTemplate, err := tCtx.TaskReader().Read(ctx)
	if err != nil {
		return nil, err
	}

	extendedResources := ApplyExtendedResourcesOverrides(
		taskTemplate.GetExtendedResources(),
		tCtx.TaskExecutionMetadata().GetOverrides().GetExtendedResources(),
	)

	if container.SecurityContext == nil && config.GetK8sPluginConfig().DefaultSecurityContext != nil {
		container.SecurityContext = config.GetK8sPluginConfig().DefaultSecurityContext.DeepCopy()
	}

	// add flyte resource customizations to the container
	templateParameters := template.Parameters{
		TaskExecMetadata: tCtx.TaskExecutionMetadata(),
		Inputs:           tCtx.InputReader(),
		OutputPath:       tCtx.OutputWriter(),
		Task:             tCtx.TaskReader(),
	}

	if err := AddFlyteCustomizationsToContainer(ctx, templateParameters, ResourceCustomizationModeMergeExistingResources, container, extendedResources); err != nil {
		return nil, err
	}

	return container, nil
}

//go:generate enumer -type=ResourceCustomizationMode -trimprefix=ResourceCustomizationMode

type ResourceCustomizationMode int

const (
	// ResourceCustomizationModeAssignResources is used for container tasks where resources are validated and assigned if necessary.
	ResourceCustomizationModeAssignResources ResourceCustomizationMode = iota
	// ResourceCustomizationModeMergeExistingResources is used for primary containers in pod tasks where container requests and limits are
	// merged, validated and assigned if necessary.
	ResourceCustomizationModeMergeExistingResources
	// ResourceCustomizationModeEnsureExistingResourcesInRange is used for secondary containers in pod tasks where requests and limits are only
	// adjusted if needed (downwards).
	ResourceCustomizationModeEnsureExistingResourcesInRange
)

// AddFlyteCustomizationsToContainer takes a container definition which specifies how to run a Flyte task and fills in
// templated command and argument values, updates resources and decorates environment variables with platform and
// task-specific customizations.
func AddFlyteCustomizationsToContainer(ctx context.Context, parameters template.Parameters,
	mode ResourceCustomizationMode, container *v1.Container, extendedResources *core.ExtendedResources) error {
	modifiedCommand, err := template.Render(ctx, container.Command, parameters)
	if err != nil {
		return err
	}
	container.Command = modifiedCommand

	modifiedArgs, err := template.Render(ctx, container.Args, parameters)
	if err != nil {
		return err
	}
	container.Args = modifiedArgs

	// The flyteconsole url is added based on the `IncludeConsoleURL` bit set via the task template
	consoleURL := ""
	if parameters.IncludeConsoleURL {
		consoleURL = parameters.TaskExecMetadata.GetConsoleURL()
	}
	container.Env, container.EnvFrom = DecorateEnvVars(ctx, container.Env, container.EnvFrom, parameters.TaskExecMetadata.GetEnvironmentVariables(), parameters.TaskExecMetadata.GetTaskExecutionID(), consoleURL)

	// Sanitize base container GPU resource requirements
	// Overrides for extendedResources have already been applied at this point
	SanitizeGPUResourceRequirements(&container.Resources, extendedResources.GetGpuAccelerator())

	// retrieve platformResources and overrideResources to use when aggregating container resources
	platformResources := parameters.TaskExecMetadata.GetPlatformResources().DeepCopy()
	if platformResources == nil {
		platformResources = &v1.ResourceRequirements{}
	}

	mirrorLimitsRequest := parameters.TaskExecMetadata.GetMirrorLimitsRequest()

	var overrideResources *v1.ResourceRequirements
	if parameters.TaskExecMetadata.GetOverrides() != nil && parameters.TaskExecMetadata.GetOverrides().GetResources() != nil {
		overrideResources = parameters.TaskExecMetadata.GetOverrides().GetResources().DeepCopy()
	}

	if overrideResources == nil {
		overrideResources = &v1.ResourceRequirements{}
	} else {
		// Sanitize override resource requirements
		SanitizeGPUResourceRequirements(overrideResources, extendedResources.GetGpuAccelerator())
	}

	logger.Debugf(ctx, "ApplyResourceOverrides with Resources [%v], Platform Resources [%v] and Container"+
		" Resources [%v] with mode [%v]", overrideResources, platformResources, container.Resources, mode)

	switch mode {
	case ResourceCustomizationModeAssignResources:
		// this will use overrideResources to set container resources and fallback to the platformResource values.
		// it is important to note that this ignores the existing container.Resources values.
		container.Resources = ApplyResourceOverrides(*overrideResources, *platformResources, assignIfUnset,
			mirrorLimitsRequest)
	case ResourceCustomizationModeMergeExistingResources:
		// this merges the overrideResources on top of the existing container.Resources to apply the overrides, then it
		// uses the platformResource values to set defaults for any missing resource.
		MergeResources(*overrideResources, &container.Resources)
		container.Resources = ApplyResourceOverrides(container.Resources, *platformResources, assignIfUnset,
			mirrorLimitsRequest)
	case ResourceCustomizationModeEnsureExistingResourcesInRange:
		// this use the platformResources defaults to ensure that the container.Resources values are within the
		// platformResources limits. it will not override any existing container.Resources values.
		container.Resources = ApplyResourceOverrides(container.Resources, *platformResources, !assignIfUnset,
			mirrorLimitsRequest)
	}

	logger.Debugf(ctx, "Adjusted container resources [%v]", container.Resources)
	return nil
}
