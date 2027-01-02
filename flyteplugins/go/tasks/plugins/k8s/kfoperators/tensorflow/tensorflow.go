package tensorflow

import (
	"context"
	"fmt"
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

type tensorflowOperatorResourceHandler struct {
}

// Sanity test that the plugin implements method of k8s.Plugin
var _ k8s.Plugin = tensorflowOperatorResourceHandler{}

// The job's replica pods are where a node daemon records what the hardware did, so the
// framework has to be able to find them from the CR this plugin tracks.
var _ k8s.ChildPodDiscovery = tensorflowOperatorResourceHandler{}

func (tensorflowOperatorResourceHandler) GetProperties() k8s.PluginProperties {
	// Every replica is built from ToK8sPodSpec (common.ToReplicaSpec).
	return k8s.PluginProperties{KeepsPodSpecMutations: true}
}

// Defines a func to create a query object (typically just object and type meta portions) that's used to query k8s
// resources.
func (tensorflowOperatorResourceHandler) BuildIdentityResource(ctx context.Context, taskCtx pluginsCore.TaskExecutionMetadata) (client.Object, error) {
	return &kubeflowv1.TFJob{
		TypeMeta: metav1.TypeMeta{
			Kind:       kubeflowv1.TFJobKind,
			APIVersion: kubeflowv1.SchemeGroupVersion.String(),
		},
	}, nil
}

// Defines a func to create the full resource object that will be posted to k8s.
func (tensorflowOperatorResourceHandler) BuildResource(ctx context.Context, taskCtx pluginsCore.TaskExecutionContext) (client.Object, error) {
	taskTemplate, err := taskCtx.TaskReader().Read(ctx)

	if err != nil {
		return nil, flyteerr.Errorf(flyteerr.BadTaskSpecification, "unable to fetch task specification [%v]", err.Error())
	} else if taskTemplate == nil {
		return nil, flyteerr.Errorf(flyteerr.BadTaskSpecification, "nil task specification")
	}

	replicaSpecMap := make(map[kubeflowv1.ReplicaType]*kubeflowv1.ReplicaSpec)
	runPolicy := kubeflowv1.RunPolicy{}

	if taskTemplate.TaskTypeVersion == 0 {
		tensorflowTaskExtraArgs := plugins.DistributedTensorflowTrainingTask{}

		err = utils.UnmarshalStruct(taskTemplate.GetCustom(), &tensorflowTaskExtraArgs) //nolint: staticcheck
		if err != nil {
			return nil, flyteerr.Errorf(flyteerr.BadTaskSpecification, "invalid TaskSpecification [%v], Err: [%v]", taskTemplate.GetCustom(), err.Error())
		}

		replicaSpec, err := common.ToReplicaSpec(ctx, taskCtx, kubeflowv1.TFJobDefaultContainerName)
		if err != nil {
			return nil, flyteerr.Errorf(flyteerr.BadTaskSpecification, "Unable to create replica spec: [%v]", err.Error())
		}

		replicaNumMap := map[kubeflowv1.ReplicaType]int32{
			kubeflowv1.TFJobReplicaTypeChief:  tensorflowTaskExtraArgs.GetChiefReplicas(),
			kubeflowv1.TFJobReplicaTypeWorker: tensorflowTaskExtraArgs.GetWorkers(),
			kubeflowv1.TFJobReplicaTypePS:     tensorflowTaskExtraArgs.GetPsReplicas(),
			kubeflowv1.TFJobReplicaTypeEval:   tensorflowTaskExtraArgs.GetEvaluatorReplicas(),
		}
		for t, r := range replicaNumMap {
			rs := replicaSpec.DeepCopy()
			replicas := r
			if replicas > 0 {
				rs.Replicas = &replicas
				replicaSpecMap[t] = rs
			}
		}

	} else if taskTemplate.TaskTypeVersion == 1 {
		kfTensorflowTaskExtraArgs := kfplugins.DistributedTensorflowTrainingTask{}

		err = utils.UnmarshalStruct(taskTemplate.GetCustom(), &kfTensorflowTaskExtraArgs) //nolint: staticcheck
		if err != nil {
			return nil, flyteerr.Errorf(flyteerr.BadTaskSpecification, "invalid TaskSpecification [%v], Err: [%v]", taskTemplate.GetCustom(), err.Error())
		}

		replicaSpecCfgMap := map[kubeflowv1.ReplicaType]*kfplugins.DistributedTensorflowTrainingReplicaSpec{
			kubeflowv1.TFJobReplicaTypeChief:  kfTensorflowTaskExtraArgs.GetChiefReplicas(),
			kubeflowv1.TFJobReplicaTypeWorker: kfTensorflowTaskExtraArgs.GetWorkerReplicas(),
			kubeflowv1.TFJobReplicaTypePS:     kfTensorflowTaskExtraArgs.GetPsReplicas(),
			kubeflowv1.TFJobReplicaTypeEval:   kfTensorflowTaskExtraArgs.GetEvaluatorReplicas(),
		}
		for t, cfg := range replicaSpecCfgMap {
			// Short circuit if replica set has no replicas to avoid unnecessarily
			// generating pod specs
			var replicas int32
			// replicas is deprecated since the common replica spec is introduced.
			// Therefore, if the common replica spec is set, use that to get the common fields
			if cfg.GetCommon() != nil {
				replicas = cfg.GetCommon().GetReplicas()
			} else {
				replicas = cfg.GetReplicas() //nolint: staticcheck
			}
			if replicas <= 0 {
				continue
			}

			rs, err := common.ToReplicaSpecWithOverrides(ctx, taskCtx, cfg, kubeflowv1.TFJobDefaultContainerName, false)
			if err != nil {
				return nil, flyteerr.Errorf(flyteerr.BadTaskSpecification, "Unable to create replica spec: [%v]", err.Error())
			}
			replicaSpecMap[t] = rs
		}

		if kfTensorflowTaskExtraArgs.GetRunPolicy() != nil {
			runPolicy = common.ParseRunPolicy(kfTensorflowTaskExtraArgs.GetRunPolicy())
		}

	} else {
		return nil, flyteerr.Errorf(flyteerr.BadTaskSpecification,
			"Invalid TaskSpecification, unsupported task template version [%v] key", taskTemplate.TaskTypeVersion)
	}

	if v, ok := replicaSpecMap[kubeflowv1.TFJobReplicaTypeWorker]; !ok || *v.Replicas <= 0 {
		return nil, fmt.Errorf("number of workers must be greater than 0")
	}

	jobSpec := kubeflowv1.TFJobSpec{
		TFReplicaSpecs: replicaSpecMap,
		RunPolicy:      runPolicy,
	}

	// Propagate the task's pod metadata (k8s_pod / pod_template labels and annotations) onto the CR
	// itself, as the pytorch plugin does. Otherwise only the replica pod templates carry it.
	_, objectMeta, _, err := flytek8s.ToK8sPodSpec(ctx, taskCtx)
	if err != nil {
		return nil, flyteerr.Errorf(flyteerr.BadTaskSpecification, "Unable to create pod spec: [%v]", err.Error())
	}

	job := &kubeflowv1.TFJob{
		TypeMeta: metav1.TypeMeta{
			Kind:       kubeflowv1.TFJobKind,
			APIVersion: kubeflowv1.SchemeGroupVersion.String(),
		},
		ObjectMeta: *objectMeta,
		Spec:       jobSpec,
	}

	return job, nil
}

// Analyses the k8s resource and reports the status as TaskPhase. This call is expected to be relatively fast,
// any operations that might take a long time (limits are configured system-wide) should be offloaded to the
// background.
func (tensorflowOperatorResourceHandler) GetTaskPhase(ctx context.Context, pluginContext k8s.PluginContext, resource client.Object) (pluginsCore.PhaseInfo, error) {
	app, ok := resource.(*kubeflowv1.TFJob)
	if !ok {
		return pluginsCore.PhaseInfoUndefined, fmt.Errorf("failed to convert resource data type")
	}

	taskTemplate, err := pluginContext.TaskReader().Read(ctx)
	if err != nil {
		return pluginsCore.PhaseInfoUndefined, err
	}

	workersCount := common.GetReplicaCount(app.Spec.TFReplicaSpecs, kubeflowv1.TFJobReplicaTypeWorker)
	psReplicasCount := common.GetReplicaCount(app.Spec.TFReplicaSpecs, kubeflowv1.TFJobReplicaTypePS)
	chiefCount := common.GetReplicaCount(app.Spec.TFReplicaSpecs, kubeflowv1.TFJobReplicaTypeChief)
	evaluatorReplicasCount := common.GetReplicaCount(app.Spec.TFReplicaSpecs, kubeflowv1.TFJobReplicaTypeEval)

	taskLogs, err := common.GetLogs(pluginContext, common.TensorflowTaskType, app.ObjectMeta, taskTemplate, false,
		*workersCount, *psReplicasCount, *chiefCount, *evaluatorReplicasCount, kubeflowv1.TFJobDefaultContainerName)
	if err != nil {
		return pluginsCore.PhaseInfoUndefined, err
	}

	isSuspended := app.Spec.RunPolicy.Suspend != nil && *app.Spec.RunPolicy.Suspend
	if !isSuspended && app.Status.StartTime == nil && app.CreationTimestamp.Add(common.GetConfig().Timeout.Duration).Before(time.Now()) {
		return pluginsCore.PhaseInfoUndefined, fmt.Errorf("kubeflow operator hasn't updated the tensorflow custom resource since creation time %v", app.CreationTimestamp)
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

// IsTerminal returns true if the TFJob is in a terminal state (Succeeded or Failed)
func (tensorflowOperatorResourceHandler) IsTerminal(_ context.Context, resource client.Object) (bool, error) {
	job, ok := resource.(*kubeflowv1.TFJob)
	if !ok {
		return false, fmt.Errorf("unexpected resource type: expected *TFJob, got %T", resource)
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
// framework tracks nothing of, since it tracks the TFJob.
func (tensorflowOperatorResourceHandler) ChildPods(
	ctx context.Context,
	taskCtx pluginsCore.TaskExecutionMetadata,
	resource client.Object,
) (labels.Selector, error) {
	if _, ok := resource.(*kubeflowv1.TFJob); !ok {
		return nil, flyteerr.Errorf(flyteerr.BadTaskSpecification, "expected a TFJob, got %T", resource)
	}
	return common.ChildPods(ctx, taskCtx, resource)
}

// GetCompletionTime returns the completion time of the TFJob
func (tensorflowOperatorResourceHandler) GetCompletionTime(resource client.Object) (time.Time, error) {
	job, ok := resource.(*kubeflowv1.TFJob)
	if !ok {
		return time.Time{}, fmt.Errorf("unexpected resource type: expected *TFJob, got %T", resource)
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

	pluginmachinery.PluginRegistry().RegisterScheme(common.TensorflowTaskType, kubeflowv1.AddToScheme)

	pluginmachinery.PluginRegistry().RegisterK8sPlugin(
		k8s.PluginEntry{
			ID:                  common.TensorflowTaskType,
			RegisteredTaskTypes: []pluginsCore.TaskType{common.TensorflowTaskType},
			ResourceToWatch:     &kubeflowv1.TFJob{},
			Plugin:              tensorflowOperatorResourceHandler{},
			IsDefault:           false,
		})
}
