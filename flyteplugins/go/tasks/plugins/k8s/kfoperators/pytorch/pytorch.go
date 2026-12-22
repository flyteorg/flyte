package pytorch

import (
	"context"
	"fmt"
	"strings"
	"time"

	kubeflowv1 "github.com/kubeflow/training-operator/pkg/apis/kubeflow.org/v1"
	"github.com/samber/lo"
	v1 "k8s.io/api/core/v1"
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
	"github.com/flyteorg/flyte/v2/flytestdlib/logger"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/core"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/plugins"
	kfplugins "github.com/flyteorg/flyte/v2/gen/go/flyteidl2/plugins/kubeflow"
)

type pytorchOperatorResourceHandler struct {
}

// Sanity test that the plugin implements method of k8s.Plugin
var _ k8s.Plugin = pytorchOperatorResourceHandler{}

// The job's replica pods are where a node daemon records what the hardware did, so the
// framework has to be able to find them from the CR this plugin tracks.
var _ k8s.ChildPodDiscovery = pytorchOperatorResourceHandler{}

func (pytorchOperatorResourceHandler) GetProperties() k8s.PluginProperties {
	// Every replica is built from ToK8sPodSpec (common.ToReplicaSpec).
	return k8s.PluginProperties{KeepsPodSpecMutations: true}
}

// Defines a func to create a query object (typically just object and type meta portions) that's used to query k8s
// resources.
func (pytorchOperatorResourceHandler) BuildIdentityResource(ctx context.Context, taskCtx pluginsCore.TaskExecutionMetadata) (client.Object, error) {
	return &kubeflowv1.PyTorchJob{
		TypeMeta: metav1.TypeMeta{
			Kind:       kubeflowv1.PyTorchJobKind,
			APIVersion: kubeflowv1.SchemeGroupVersion.String(),
		},
	}, nil
}

// Defines a func to create the full resource object that will be posted to k8s.
func (pytorchOperatorResourceHandler) BuildResource(ctx context.Context, taskCtx pluginsCore.TaskExecutionContext) (client.Object, error) {
	taskTemplate, err := taskCtx.TaskReader().Read(ctx)

	if err != nil {
		return nil, flyteerr.Errorf(flyteerr.BadTaskSpecification, "unable to fetch task specification [%v]", err.Error())
	} else if taskTemplate == nil {
		return nil, flyteerr.Errorf(flyteerr.BadTaskSpecification, "nil task specification")
	}

	runPolicy := kubeflowv1.RunPolicy{}
	var elasticPolicy *kubeflowv1.ElasticPolicy

	var masterReplicaSpec, workerReplicaSpec *kubeflowv1.ReplicaSpec

	switch taskTemplate.TaskTypeVersion {
	case 0:
		pytorchTaskExtraArgs := plugins.DistributedPyTorchTrainingTask{}

		err = utils.UnmarshalStruct(taskTemplate.GetCustom(), &pytorchTaskExtraArgs) //nolint: staticcheck
		if err != nil {
			return nil, flyteerr.Errorf(flyteerr.BadTaskSpecification, "invalid TaskSpecification [%v], Err: [%v]", taskTemplate.GetCustom(), err.Error())
		}

		replicaSpec, err := common.ToReplicaSpec(ctx, taskCtx, kubeflowv1.PyTorchJobDefaultContainerName)
		if err != nil {
			return nil, flyteerr.Errorf(flyteerr.BadTaskSpecification, "Unable to create replica spec: [%v]", err.Error())
		}
		masterReplicaSpec = replicaSpec.DeepCopy()
		masterReplicas := int32(1)
		masterReplicaSpec.Replicas = &masterReplicas
		workerReplicaSpec = replicaSpec.DeepCopy()
		workerReplicas := pytorchTaskExtraArgs.GetWorkers()
		workerReplicaSpec.Replicas = &workerReplicas

		// Set elastic config
		elasticConfig := pytorchTaskExtraArgs.GetElasticConfig()
		if elasticConfig != nil {
			elasticPolicy = ParseElasticConfig(elasticConfig)
		}
	case 1:
		kfPytorchTaskExtraArgs := kfplugins.DistributedPyTorchTrainingTask{}

		err = utils.UnmarshalStruct(taskTemplate.GetCustom(), &kfPytorchTaskExtraArgs) //nolint: staticcheck
		if err != nil {
			return nil, flyteerr.Errorf(flyteerr.BadTaskSpecification, "invalid TaskSpecification [%v], Err: [%v]", taskTemplate.GetCustom(), err.Error())
		}

		masterReplicaSpec, err = common.ToReplicaSpecWithOverrides(ctx, taskCtx, kfPytorchTaskExtraArgs.GetMasterReplicas(), kubeflowv1.PyTorchJobDefaultContainerName, true)
		if err != nil {
			return nil, flyteerr.Errorf(flyteerr.BadTaskSpecification, "Unable to create master replica spec: [%v]", err.Error())
		}

		workerReplicaSpec, err = common.ToReplicaSpecWithOverrides(ctx, taskCtx, kfPytorchTaskExtraArgs.GetWorkerReplicas(), kubeflowv1.PyTorchJobDefaultContainerName, false)
		if err != nil {
			return nil, flyteerr.Errorf(flyteerr.BadTaskSpecification, "Unable to create worker replica spec: [%v]", err.Error())
		}

		if kfPytorchTaskExtraArgs.GetRunPolicy() != nil {
			runPolicy = common.ParseRunPolicy(kfPytorchTaskExtraArgs.GetRunPolicy())
		}
		// Set elastic config
		elasticConfig := kfPytorchTaskExtraArgs.GetElasticConfig()
		if elasticConfig != nil {
			elasticPolicy = ParseElasticConfig(elasticConfig)
		}
	default:
		return nil, flyteerr.Errorf(flyteerr.BadTaskSpecification,
			"Invalid TaskSpecification, unsupported task template version [%v] key", taskTemplate.TaskTypeVersion)
	}

	if *workerReplicaSpec.Replicas <= 0 {
		return nil, fmt.Errorf("number of workers must be greater than 0")
	}

	jobSpec := kubeflowv1.PyTorchJobSpec{
		PyTorchReplicaSpecs: map[kubeflowv1.ReplicaType]*kubeflowv1.ReplicaSpec{
			kubeflowv1.PyTorchJobReplicaTypeMaster: masterReplicaSpec,
			kubeflowv1.PyTorchJobReplicaTypeWorker: workerReplicaSpec,
		},
		RunPolicy: runPolicy,
	}

	if elasticPolicy != nil {
		jobSpec.ElasticPolicy = elasticPolicy
		// Remove master replica spec if elastic policy is set
		delete(jobSpec.PyTorchReplicaSpecs, kubeflowv1.PyTorchJobReplicaTypeMaster)
	}

	// Propagate the task's pod metadata (k8s_pod / pod_template labels and annotations) onto the CR
	// itself, as the ray and dask plugins do. The replica pod templates already receive this metadata
	// via common.ToReplicaSpec; without this the CR only gets the execution-level labels that the
	// plugin manager stamps on every resource.
	_, objectMeta, _, err := flytek8s.ToK8sPodSpec(ctx, taskCtx)
	if err != nil {
		return nil, flyteerr.Errorf(flyteerr.BadTaskSpecification, "Unable to create pod spec: [%v]", err.Error())
	}

	job := &kubeflowv1.PyTorchJob{
		TypeMeta: metav1.TypeMeta{
			Kind:       kubeflowv1.PyTorchJobKind,
			APIVersion: kubeflowv1.SchemeGroupVersion.String(),
		},
		ObjectMeta: *objectMeta,
		Spec:       jobSpec,
	}

	return job, nil
}

// Interface for unified elastic config handling across plugin version v0 and v1. This interface should
// always be aligned with the ElasticConfig defined in flyteidl.
type ElasticConfig interface {
	GetMinReplicas() int32
	GetMaxReplicas() int32
	GetNprocPerNode() int32
	GetMaxRestarts() int32
	GetRdzvBackend() string
}

// To support parsing elastic config from both v0 and v1 of kubeflow pytorch idl
func ParseElasticConfig(elasticConfig ElasticConfig) *kubeflowv1.ElasticPolicy {
	minReplicas := elasticConfig.GetMinReplicas()
	maxReplicas := elasticConfig.GetMaxReplicas()
	nProcPerNode := elasticConfig.GetNprocPerNode()
	maxRestarts := elasticConfig.GetMaxRestarts()
	rdzvBackend := kubeflowv1.RDZVBackend(elasticConfig.GetRdzvBackend())
	return &kubeflowv1.ElasticPolicy{
		MinReplicas:  &minReplicas,
		MaxReplicas:  &maxReplicas,
		RDZVBackend:  &rdzvBackend,
		NProcPerNode: &nProcPerNode,
		MaxRestarts:  &maxRestarts,
	}
}

// Analyses the k8s resource and reports the status as TaskPhase. This call is expected to be relatively fast,
// any operations that might take a long time (limits are configured system-wide) should be offloaded to the
// background.
func (pytorchOperatorResourceHandler) GetTaskPhase(ctx context.Context, pluginContext k8s.PluginContext, resource client.Object) (pluginsCore.PhaseInfo, error) {
	app, ok := resource.(*kubeflowv1.PyTorchJob)
	if !ok {
		return pluginsCore.PhaseInfoUndefined, fmt.Errorf("failed to convert resource data type")
	}

	// Elastic PytorchJobs don't use master replicas
	hasMaster := false
	if _, ok := app.Spec.PyTorchReplicaSpecs[kubeflowv1.PyTorchJobReplicaTypeMaster]; ok {
		hasMaster = true
	}

	workersCount := common.GetReplicaCount(app.Spec.PyTorchReplicaSpecs, kubeflowv1.PyTorchJobReplicaTypeWorker)

	taskTemplate, err := pluginContext.TaskReader().Read(ctx)
	if err != nil {
		return pluginsCore.PhaseInfoUndefined, err
	}

	taskLogs, err := common.GetLogs(pluginContext, common.PytorchTaskType, app.ObjectMeta, taskTemplate, hasMaster, *workersCount, 0, 0, 0, kubeflowv1.PyTorchJobDefaultContainerName)
	if err != nil {
		return pluginsCore.PhaseInfoUndefined, err
	}

	isSuspended := app.Spec.RunPolicy.Suspend != nil && *app.Spec.RunPolicy.Suspend
	if !isSuspended && app.Status.StartTime == nil && app.CreationTimestamp.Add(common.GetConfig().Timeout.Duration).Before(time.Now()) {
		return pluginsCore.PhaseInfoUndefined, fmt.Errorf("kubeflow operator hasn't updated the pytorch custom resource since creation time %v", app.CreationTimestamp)
	}
	currentCondition, err := common.ExtractCurrentCondition(app.Status.Conditions)
	if err != nil {
		return pluginsCore.PhaseInfoUndefined, err
	}

	occurredAt := time.Now()
	statusDetails, _ := utils.MarshalObjToStruct(app.Status) //nolint: staticcheck
	podList := &v1.PodList{}
	err = pluginContext.K8sReader().List(ctx, podList, client.MatchingLabels{kubeflowv1.JobNameLabel: app.Name})
	if err != nil {
		return pluginsCore.PhaseInfoUndefined, fmt.Errorf("failed to list pytorch execution pods. Error: %w", err)
	}
	logger.Debugf(ctx, "podlist: %+v", podList)
	taskPhaseInfo := pluginsCore.TaskInfo{
		Logs:       taskLogs,
		LogContext: logContextForPods(app.Name, podList.Items),
		OccurredAt: &occurredAt,
		CustomInfo: statusDetails,
	}
	var phaseInfo pluginsCore.PhaseInfo
	podName := fmt.Sprintf("%s-%s", app.Name, "worker-0")
	phaseInfo, err = flytek8s.DemystifyFailedOrPendingPod(ctx, pluginContext, taskPhaseInfo, app.Namespace, podName, "pytorch")
	if err != nil {
		logger.Errorf(ctx, "Failed to demystify pod status for pytorch worker-0/master. Error: %v", err)
	}
	if phaseInfo.Phase().IsFailure() {
		// If the master node or worker-0 is in a failure state, we can fail fast without checking the PytorchJob status.
		return phaseInfo, nil
	}
	logger.Debugf(ctx, "logcontext: %+v", taskPhaseInfo.LogContext)
	logger.Debugf(ctx, "PyTorchJob phase is %s", phaseInfo.Phase())
	logger.Debugf(ctx, "PytorchJob currentCondition: %v", currentCondition)
	phaseInfo, err = common.GetPhaseInfo(currentCondition, occurredAt, taskPhaseInfo)

	phaseVersionUpdateErr := k8s.MaybeUpdatePhaseVersionFromPluginContext(&phaseInfo, &pluginContext)
	if phaseVersionUpdateErr != nil {
		return phaseInfo, phaseVersionUpdateErr
	}

	return phaseInfo, err
}

func logContextForPods(pytorchJobName string, pods []v1.Pod) *core.LogContext {
	pods = lo.Filter(pods, func(item v1.Pod, _ int) bool {
		// Running, Succeeded or Failed is OK
		return item.Status.Phase != v1.PodPending
	})
	logCtx := &core.LogContext{
		Pods: make([]*core.PodLogContext, len(pods)),
	}
	for i, pod := range pods {
		p := pod
		if strings.HasPrefix(p.Name, pytorchJobName) && strings.Contains(p.Name, "worker-0") {
			logCtx.PrimaryPodName = p.Name
		}
		logCtx.Pods[i] = flytek8s.BuildPodLogContext(&p)
	}
	return logCtx
}

// IsTerminal returns true if the PyTorchJob is in a terminal state (Succeeded or Failed)
func (pytorchOperatorResourceHandler) IsTerminal(_ context.Context, resource client.Object) (bool, error) {
	job, ok := resource.(*kubeflowv1.PyTorchJob)
	if !ok {
		return false, fmt.Errorf("unexpected resource type: expected *PyTorchJob, got %T", resource)
	}
	for _, condition := range job.Status.Conditions {
		if condition.Type == kubeflowv1.JobSucceeded || condition.Type == kubeflowv1.JobFailed {
			return true, nil
		}
	}
	return false, nil
}

// ChildPods implements k8s.ChildPodDiscovery. The pods that run the task are the replica
// pods the training operator expands from the templates this plugin built, which the
// framework tracks nothing of, since it tracks the PyTorchJob.
func (pytorchOperatorResourceHandler) ChildPods(
	ctx context.Context,
	taskCtx pluginsCore.TaskExecutionMetadata,
	resource client.Object,
) (labels.Selector, error) {
	if _, ok := resource.(*kubeflowv1.PyTorchJob); !ok {
		return nil, flyteerr.Errorf(flyteerr.BadTaskSpecification, "expected a PyTorchJob, got %T", resource)
	}
	return common.ChildPods(ctx, taskCtx, resource)
}

// GetCompletionTime returns the completion time of the PyTorchJob
func (pytorchOperatorResourceHandler) GetCompletionTime(resource client.Object) (time.Time, error) {
	job, ok := resource.(*kubeflowv1.PyTorchJob)
	if !ok {
		return time.Time{}, fmt.Errorf("unexpected resource type: expected *PyTorchJob, got %T", resource)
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

	pluginmachinery.PluginRegistry().RegisterScheme(common.PytorchTaskType, kubeflowv1.AddToScheme)

	pluginmachinery.PluginRegistry().RegisterK8sPlugin(
		k8s.PluginEntry{
			ID:                  common.PytorchTaskType,
			RegisteredTaskTypes: []pluginsCore.TaskType{common.PytorchTaskType},
			ResourceToWatch:     &kubeflowv1.PyTorchJob{},
			Plugin:              pytorchOperatorResourceHandler{},
			IsDefault:           false,
		})
}
