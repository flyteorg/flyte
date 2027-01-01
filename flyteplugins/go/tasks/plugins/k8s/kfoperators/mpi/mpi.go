package mpi

import (
	"context"
	"fmt"
	"strings"
	"time"

	kubeflowv1 "github.com/kubeflow/training-operator/pkg/apis/kubeflow.org/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"

	flyteerr "github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/errors"
	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery"
	pluginsCore "github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/core"
	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/flytek8s"
	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/k8s"
	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/utils"
	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/plugins/k8s/kfoperators/common"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/plugins"
	kfplugins "github.com/flyteorg/flyte/v2/gen/go/flyteidl2/plugins/kubeflow"
)

const workerSpecCommandKey = "worker_spec_command"

type mpiOperatorResourceHandler struct {
}

// Sanity test that the plugin implements method of k8s.Plugin
var _ k8s.Plugin = mpiOperatorResourceHandler{}

// The job's replica pods are where a node daemon records what the hardware did, so the
// framework has to be able to find them from the CR this plugin tracks.
var _ k8s.ChildPodDiscovery = mpiOperatorResourceHandler{}

func (mpiOperatorResourceHandler) GetProperties() k8s.PluginProperties {
	// Every replica is built from ToK8sPodSpec (common.ToReplicaSpec).
	return k8s.PluginProperties{KeepsPodSpecMutations: true}
}

// Defines a func to create a query object (typically just object and type meta portions) that's used to query k8s
// resources.
func (mpiOperatorResourceHandler) BuildIdentityResource(ctx context.Context, taskCtx pluginsCore.TaskExecutionMetadata) (client.Object, error) {
	return &kubeflowv1.MPIJob{
		TypeMeta: metav1.TypeMeta{
			Kind:       kubeflowv1.MPIJobKind,
			APIVersion: kubeflowv1.SchemeGroupVersion.String(),
		},
	}, nil
}

// Defines a func to create the full resource object that will be posted to k8s.
func (mpiOperatorResourceHandler) BuildResource(ctx context.Context, taskCtx pluginsCore.TaskExecutionContext) (client.Object, error) {
	taskTemplate, err := taskCtx.TaskReader().Read(ctx)

	if err != nil {
		return nil, flyteerr.Errorf(flyteerr.BadTaskSpecification, "unable to fetch task specification [%v]", err.Error())
	} else if taskTemplate == nil {
		return nil, flyteerr.Errorf(flyteerr.BadTaskSpecification, "nil task specification")
	}

	slots := int32(1)
	runPolicy := kubeflowv1.RunPolicy{}

	var launcherReplicaSpec, workerReplicaSpec *kubeflowv1.ReplicaSpec

	switch taskTemplate.TaskTypeVersion {
	case 0:
		mpiTaskExtraArgs := plugins.DistributedMPITrainingTask{}
		err = utils.UnmarshalStruct(taskTemplate.GetCustom(), &mpiTaskExtraArgs) //nolint: staticcheck
		if err != nil {
			return nil, flyteerr.Errorf(flyteerr.BadTaskSpecification, "invalid TaskSpecification [%v], Err: [%v]", taskTemplate.GetCustom(), err.Error())
		}

		replicaSpec, err := common.ToReplicaSpec(ctx, taskCtx, kubeflowv1.MPIJobDefaultContainerName)
		if err != nil {
			return nil, flyteerr.Errorf(flyteerr.BadTaskSpecification, "Unable to create replica spec: [%v]", err.Error())
		}
		launcherReplicaSpec = replicaSpec.DeepCopy()
		// TODO (jeev): Is this even a valid configuration. Can there be more than 1
		// launcher? TaskTypeVersion 1 does not support overriding this value.
		launcherReplicas := mpiTaskExtraArgs.GetNumLauncherReplicas()
		if launcherReplicas < 1 {
			launcherReplicas = 1
		}
		launcherReplicaSpec.Replicas = &launcherReplicas
		workerReplicaSpec = replicaSpec.DeepCopy()
		workerReplicas := mpiTaskExtraArgs.GetNumWorkers()
		workerReplicaSpec.Replicas = &workerReplicas
		slots = mpiTaskExtraArgs.GetSlots()

		// V1 requires passing worker command as template config parameter
		taskTemplateConfig := taskTemplate.GetConfig()
		workerSpecCommand := []string{}
		if val, ok := taskTemplateConfig[workerSpecCommandKey]; ok {
			workerSpecCommand = strings.Split(val, " ")
		}

		for k := range workerReplicaSpec.Template.Spec.Containers {
			if workerReplicaSpec.Template.Spec.Containers[k].Name == kubeflowv1.MPIJobDefaultContainerName {
				workerReplicaSpec.Template.Spec.Containers[k].Args = workerSpecCommand
				workerReplicaSpec.Template.Spec.Containers[k].Command = []string{}
			}
		}

	case 1:
		kfMPITaskExtraArgs := kfplugins.DistributedMPITrainingTask{}

		err = utils.UnmarshalStruct(taskTemplate.GetCustom(), &kfMPITaskExtraArgs) //nolint: staticcheck
		if err != nil {
			return nil, flyteerr.Errorf(flyteerr.BadTaskSpecification, "invalid TaskSpecification [%v], Err: [%v]", taskTemplate.GetCustom(), err.Error())
		}

		launcherReplicaSpec, err = common.ToReplicaSpecWithOverrides(ctx, taskCtx, kfMPITaskExtraArgs.GetLauncherReplicas(), kubeflowv1.MPIJobDefaultContainerName, true)
		if err != nil {
			return nil, flyteerr.Errorf(flyteerr.BadTaskSpecification, "Unable to create launcher replica spec: [%v]", err.Error())
		}

		workerReplicaSpec, err = common.ToReplicaSpecWithOverrides(ctx, taskCtx, kfMPITaskExtraArgs.GetWorkerReplicas(), kubeflowv1.MPIJobDefaultContainerName, false)
		if err != nil {
			return nil, flyteerr.Errorf(flyteerr.BadTaskSpecification, "Unable to create worker replica spec: [%v]", err.Error())
		}

		if kfMPITaskExtraArgs.GetSlots() > 0 {
			slots = kfMPITaskExtraArgs.GetSlots()
		}

		if kfMPITaskExtraArgs.GetRunPolicy() != nil {
			runPolicy = common.ParseRunPolicy(kfMPITaskExtraArgs.GetRunPolicy())
		}

	default:
		return nil, flyteerr.Errorf(flyteerr.BadTaskSpecification,
			"Invalid TaskSpecification, unsupported task template version [%v] key", taskTemplate.TaskTypeVersion)
	}

	if *workerReplicaSpec.Replicas <= 0 {
		return nil, fmt.Errorf("number of workers must be greater than 0")
	}
	if *launcherReplicaSpec.Replicas <= 0 {
		return nil, fmt.Errorf("number of launchers must be greater than 0")
	}

	jobSpec := kubeflowv1.MPIJobSpec{
		SlotsPerWorker: &slots,
		RunPolicy:      runPolicy,
		MPIReplicaSpecs: map[kubeflowv1.ReplicaType]*kubeflowv1.ReplicaSpec{
			kubeflowv1.MPIJobReplicaTypeLauncher: launcherReplicaSpec,
			kubeflowv1.MPIJobReplicaTypeWorker:   workerReplicaSpec,
		},
	}

	// Propagate the task's pod metadata (k8s_pod / pod_template labels and annotations) onto the CR
	// itself, as the pytorch plugin does. Otherwise only the replica pod templates carry it.
	_, objectMeta, _, err := flytek8s.ToK8sPodSpec(ctx, taskCtx)
	if err != nil {
		return nil, flyteerr.Errorf(flyteerr.BadTaskSpecification, "Unable to create pod spec: [%v]", err.Error())
	}

	job := &kubeflowv1.MPIJob{
		TypeMeta: metav1.TypeMeta{
			Kind:       kubeflowv1.MPIJobKind,
			APIVersion: kubeflowv1.SchemeGroupVersion.String(),
		},
		ObjectMeta: *objectMeta,
		Spec:       jobSpec,
	}

	return job, nil
}

// Analyzes the k8s resource and reports the status as TaskPhase. This call is expected to be relatively fast,
// any operations that might take a long time (limits are configured system-wide) should be offloaded to the
// background.
func (mpiOperatorResourceHandler) GetTaskPhase(ctx context.Context, pluginContext k8s.PluginContext, resource client.Object) (pluginsCore.PhaseInfo, error) {
	var numWorkers, numLauncherReplicas *int32
	app, ok := resource.(*kubeflowv1.MPIJob)
	if !ok {
		return pluginsCore.PhaseInfoUndefined, fmt.Errorf("failed to convert resource data type")
	}

	taskTemplate, err := pluginContext.TaskReader().Read(ctx)
	if err != nil {
		return pluginsCore.PhaseInfoUndefined, err
	}

	numWorkers = common.GetReplicaCount(app.Spec.MPIReplicaSpecs, kubeflowv1.MPIJobReplicaTypeWorker)
	numLauncherReplicas = common.GetReplicaCount(app.Spec.MPIReplicaSpecs, kubeflowv1.MPIJobReplicaTypeLauncher)

	taskLogs, err := common.GetLogs(pluginContext, common.MPITaskType, app.ObjectMeta, taskTemplate, false,
		*numWorkers, *numLauncherReplicas, 0, 0, kubeflowv1.MPIJobDefaultContainerName)
	if err != nil {
		return pluginsCore.PhaseInfoUndefined, err
	}

	isSuspended := app.Spec.RunPolicy.Suspend != nil && *app.Spec.RunPolicy.Suspend
	if !isSuspended && app.Status.StartTime == nil && app.CreationTimestamp.Add(common.GetConfig().Timeout.Duration).Before(time.Now()) {
		return pluginsCore.PhaseInfoUndefined, fmt.Errorf("kubeflow operator hasn't updated the mpi custom resource since creation time %v", app.CreationTimestamp)
	}
	currentCondition, err := common.ExtractCurrentCondition(app.Status.Conditions)
	if err != nil {
		return pluginsCore.PhaseInfoUndefined, err
	}

	occurredAt := time.Now()
	statusDetails, _ := utils.MarshalObjToStruct(app.Status) //nolint: staticcheck
	taskPhaseInfo := pluginsCore.TaskInfo{
		Logs:       taskLogs,
		LogContext: nil, // TODO populate log context
		OccurredAt: &occurredAt,
		CustomInfo: statusDetails,
	}

	phaseInfo, err := common.GetPhaseInfo(currentCondition, occurredAt, taskPhaseInfo)

	phaseVersionUpdateErr := k8s.MaybeUpdatePhaseVersionFromPluginContext(&phaseInfo, &pluginContext)
	if phaseVersionUpdateErr != nil {
		return phaseInfo, phaseVersionUpdateErr
	}

	return phaseInfo, err
}

// IsTerminal returns true if the MPIJob is in a terminal state (Succeeded or Failed)
func (mpiOperatorResourceHandler) IsTerminal(_ context.Context, resource client.Object) (bool, error) {
	job, ok := resource.(*kubeflowv1.MPIJob)
	if !ok {
		return false, fmt.Errorf("unexpected resource type: expected *MPIJob, got %T", resource)
	}
	for _, condition := range job.Status.Conditions {
		if condition.Type == kubeflowv1.JobSucceeded || condition.Type == kubeflowv1.JobFailed {
			return true, nil
		}
	}
	return false, nil
}

// ChildPods implements k8s.ChildPodDiscovery. The pods that run the task are the launcher
// and worker pods the training operator expands from the templates this plugin built,
// which the framework tracks nothing of, since it tracks the MPIJob.
func (mpiOperatorResourceHandler) ChildPods(
	ctx context.Context,
	taskCtx pluginsCore.TaskExecutionMetadata,
	resource client.Object,
) (labels.Selector, error) {
	if _, ok := resource.(*kubeflowv1.MPIJob); !ok {
		return nil, flyteerr.Errorf(flyteerr.BadTaskSpecification, "expected an MPIJob, got %T", resource)
	}
	return common.ChildPods(ctx, taskCtx, resource)
}

// GetCompletionTime returns the completion time of the MPIJob
func (mpiOperatorResourceHandler) GetCompletionTime(resource client.Object) (time.Time, error) {
	job, ok := resource.(*kubeflowv1.MPIJob)
	if !ok {
		return time.Time{}, fmt.Errorf("unexpected resource type: expected *MPIJob, got %T", resource)
	}

	if job.Status.CompletionTime != nil {
		return job.Status.CompletionTime.Time, nil
	}

	// Fallback to last condition transition time
	for _, condition := range job.Status.Conditions {
		if condition.Type == kubeflowv1.JobSucceeded || condition.Type == kubeflowv1.JobFailed {
			if !condition.LastTransitionTime.IsZero() {
				return condition.LastTransitionTime.Time, nil
			}
		}
	}

	// Fallback to start time or creation time
	if job.Status.StartTime != nil {
		return job.Status.StartTime.Time, nil
	}

	return job.CreationTimestamp.Time, nil
}

func init() {
	if err := kubeflowv1.AddToScheme(scheme.Scheme); err != nil {
		panic(err)
	}

	pluginmachinery.PluginRegistry().RegisterScheme(common.MPITaskType, kubeflowv1.AddToScheme)

	pluginmachinery.PluginRegistry().RegisterK8sPlugin(
		k8s.PluginEntry{
			ID:                  common.MPITaskType,
			RegisteredTaskTypes: []pluginsCore.TaskType{common.MPITaskType},
			ResourceToWatch:     &kubeflowv1.MPIJob{},
			Plugin:              mpiOperatorResourceHandler{},
			IsDefault:           false,
		})
}
