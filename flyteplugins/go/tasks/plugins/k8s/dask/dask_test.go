package dask

import (
	"context"
	"reflect"
	"testing"
	"time"

	daskAPI "github.com/dask/dask-kubernetes/v2023/dask_kubernetes/operator/go_client/pkg/apis/kubernetes.dask.org/v1"
	"github.com/golang/protobuf/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	pluginsCore "github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/core"
	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/core/mocks"
	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/flytek8s"
	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/flytek8s/config"
	pluginIOMocks "github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/io/mocks"
	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/k8s"
	k8smocks "github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/k8s/mocks"
	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/utils"
	stdlibUtils "github.com/flyteorg/flyte/v2/flytestdlib/utils"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/core"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/plugins"
)

const (
	defaultTestImage             = "image://"
	testNWorkers                 = 10
	testTaskID                   = "some-acceptable-name"
	podTemplateName              = "dask-dummy-pod-template-name"
	defaultServiceAccountName    = "default-service-account"
	defaultNamespace             = "default-namespace"
	podTempaltePriorityClassName = "pod-template-priority-class-name"
)

var (
	testEnvVars = []v1.EnvVar{
		{Name: "Env_Var", Value: "Env_Val"},
	}
	testArgs = []string{
		"execute-dask-task",
	}
	testAnnotations       = map[string]string{"annotation-1": "val1"}
	testLabels            = map[string]string{"label-1": "val1"}
	testPlatformResources = v1.ResourceRequirements{
		Requests: v1.ResourceList{
			v1.ResourceCPU:    resource.MustParse("4"),
			v1.ResourceMemory: resource.MustParse("10G"),
		},
		Limits: v1.ResourceList{
			v1.ResourceCPU:    resource.MustParse("10"),
			v1.ResourceMemory: resource.MustParse("24G"),
		},
	}
	defaultResources = v1.ResourceRequirements{
		Requests: v1.ResourceList{
			v1.ResourceCPU:    resource.MustParse("2"),
			v1.ResourceMemory: resource.MustParse("8G"),
		},
		Limits: v1.ResourceList{
			v1.ResourceCPU:    resource.MustParse("8"),
			v1.ResourceMemory: resource.MustParse("17G"),
		},
	}
	podTemplate = &v1.PodTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name: podTemplateName,
		},
		Template: v1.PodTemplateSpec{
			Spec: v1.PodSpec{
				PriorityClassName: podTempaltePriorityClassName,
			},
		},
	}
)

func dummyDaskJob(status daskAPI.JobStatus) *daskAPI.DaskJob {
	return &daskAPI.DaskJob{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "dask-job-name",
			Namespace: defaultNamespace,
		},
		Spec: daskAPI.DaskJobSpec{
			Cluster: daskAPI.DaskCluster{
				Spec: daskAPI.DaskClusterSpec{
					Scheduler: daskAPI.SchedulerSpec{
						Spec: v1.PodSpec{
							Containers: []v1.Container{
								{
									Name:  "scheduler",
									Image: defaultTestImage,
									Env:   testEnvVars,
								},
							},
						},
					},
				},
			},
		},
		Status: daskAPI.DaskJobStatus{
			ClusterName:      "dask-cluster-name",
			EndTime:          metav1.Time{Time: time.Now()},
			JobRunnerPodName: "job-runner-pod-name",
			JobStatus:        status,
			StartTime:        metav1.Time{Time: time.Now()},
		},
	}
}

func dummpyDaskCustomObj(customImage string, resources *core.Resources) *plugins.DaskJob {
	scheduler := plugins.DaskScheduler{
		Image:     customImage,
		Resources: resources,
	}

	workers := plugins.DaskWorkerGroup{
		NumberOfWorkers: 10,
		Image:           customImage,
		Resources:       resources,
	}

	daskJob := plugins.DaskJob{
		Scheduler: &scheduler,
		Workers:   &workers,
	}
	return &daskJob
}

func dummyDaskTaskTemplate(customImage string, resources *core.Resources, podTemplateName string) *core.TaskTemplate {
	// In a real usecase, resources will always be filled, but might be empty
	if resources == nil {
		resources = &core.Resources{
			Requests: []*core.Resources_ResourceEntry{},
			Limits:   []*core.Resources_ResourceEntry{},
		}
	}

	daskJob := dummpyDaskCustomObj(customImage, resources)
	daskJobJSON, err := utils.MarshalToString(daskJob)
	if err != nil {
		panic(err)
	}

	structObj := structpb.Struct{}
	err = stdlibUtils.UnmarshalStringToPb(daskJobJSON, &structObj)
	if err != nil {
		panic(err)
	}
	var envVars []*core.KeyValuePair
	for _, envVar := range testEnvVars {
		envVars = append(envVars, &core.KeyValuePair{Key: envVar.Name, Value: envVar.Value})
	}
	metadata := &core.TaskMetadata{
		PodTemplateName: podTemplateName,
	}
	return &core.TaskTemplate{
		Id:       &core.Identifier{Name: "test-build-resource"},
		Type:     daskTaskType,
		Metadata: metadata,
		Target: &core.TaskTemplate_Container{
			Container: &core.Container{
				Image: defaultTestImage,
				Args:  testArgs,
				Env:   envVars,
			},
		},
		Custom: &structObj,
	}
}

func dummyDaskTaskTemplateWithGroupResources(t *testing.T, task, scheduler, worker *core.Resources) *core.TaskTemplate {
	taskTemplate := dummyDaskTaskTemplate("", nil, "")
	taskTemplate.GetContainer().Resources = task
	custom, err := stdlibUtils.MarshalPbToStruct(&plugins.DaskJob{
		Scheduler: &plugins.DaskScheduler{Resources: scheduler},
		Workers:   &plugins.DaskWorkerGroup{NumberOfWorkers: testNWorkers, Resources: worker},
	})
	assert.NoError(t, err)
	taskTemplate.Custom = custom
	return taskTemplate
}

func dummyDaskTaskContext(taskTemplate *core.TaskTemplate, resources *v1.ResourceRequirements, extendedResources *core.ExtendedResources, isInterruptible bool) pluginsCore.TaskExecutionContext {
	taskCtx := &mocks.TaskExecutionContext{}

	inputReader := &pluginIOMocks.InputReader{}
	inputReader.EXPECT().GetInputPrefixPath().Return("/input/prefix")
	inputReader.EXPECT().GetInputPath().Return("/input")
	inputReader.EXPECT().Get(mock.Anything).Return(&core.LiteralMap{}, nil)
	taskCtx.EXPECT().InputReader().Return(inputReader)

	outputReader := &pluginIOMocks.OutputWriter{}
	outputReader.EXPECT().GetOutputPath().Return("/data/outputs.pb")
	outputReader.EXPECT().GetOutputPrefixPath().Return("/data/")
	outputReader.EXPECT().GetRawOutputPrefix().Return("")
	outputReader.EXPECT().GetCheckpointPrefix().Return("/checkpoint")
	outputReader.EXPECT().GetPreviousCheckpointsPrefix().Return("/prev")
	taskCtx.EXPECT().OutputWriter().Return(outputReader)

	taskReader := &mocks.TaskReader{}
	taskReader.EXPECT().Read(mock.Anything).Return(taskTemplate, nil)
	taskCtx.EXPECT().TaskReader().Return(taskReader)

	tID := &mocks.TaskExecutionID{}
	tID.EXPECT().GetID().Return(&core.TaskExecutionIdentifier{
		NodeExecutionId: &core.NodeExecutionIdentifier{
			ExecutionId: &core.WorkflowExecutionIdentifier{
				Name:    "my_name",
				Project: "my_project",
				Domain:  "my_domain",
			},
		},
	})
	tID.EXPECT().GetGeneratedName().Return(testTaskID)
	tID.EXPECT().GetUniqueNodeID().Return("an-unique-id")

	taskExecutionMetadata := &mocks.TaskExecutionMetadata{}
	taskExecutionMetadata.EXPECT().GetTaskExecutionID().Return(tID)
	taskExecutionMetadata.EXPECT().GetAnnotations().Return(testAnnotations)
	taskExecutionMetadata.EXPECT().GetLabels().Return(testLabels)
	taskExecutionMetadata.EXPECT().GetPlatformResources().Return(&testPlatformResources)
	taskExecutionMetadata.EXPECT().GetMaxAttempts().Return(uint32(1))
	taskExecutionMetadata.EXPECT().IsInterruptible().Return(isInterruptible)
	taskExecutionMetadata.EXPECT().GetEnvironmentVariables().Return(nil)
	taskExecutionMetadata.EXPECT().GetK8sServiceAccount().Return(defaultServiceAccountName)
	taskExecutionMetadata.EXPECT().GetNamespace().Return(defaultNamespace)
	taskExecutionMetadata.EXPECT().GetConsoleURL().Return("")
	overrides := &mocks.TaskOverrides{}
	overrides.EXPECT().GetResources().Return(resources)
	overrides.EXPECT().GetExtendedResources().Return(extendedResources)
	overrides.EXPECT().GetPodTemplate().Return(nil)
	overrides.EXPECT().GetContainerImage().Return("")
	taskExecutionMetadata.EXPECT().GetOverrides().Return(overrides)
	taskCtx.EXPECT().TaskExecutionMetadata().Return(taskExecutionMetadata)
	pluginStateReaderMock := mocks.PluginStateReader{}
	pluginStateReaderMock.EXPECT().Get(mock.AnythingOfType(reflect.TypeOf(&k8s.PluginState{}).String())).RunAndReturn(
		func(v interface{}) (uint8, error) {
			*(v.(*k8s.PluginState)) = k8s.PluginState{}
			return 0, nil
		})

	taskCtx.EXPECT().PluginStateReader().Return(&pluginStateReaderMock)
	return taskCtx
}

func dummyDaskPluginContext(taskTemplate *core.TaskTemplate, resources *v1.ResourceRequirements, pluginState k8s.PluginState) *k8smocks.PluginContext {
	return dummyDaskPluginContextWithPods(taskTemplate, resources, pluginState)
}

func dummyDaskPluginContextWithPods(taskTemplate *core.TaskTemplate, resources *v1.ResourceRequirements, pluginState k8s.PluginState, pods ...runtime.Object) *k8smocks.PluginContext {
	pCtx := &k8smocks.PluginContext{}

	inputReader := &pluginIOMocks.InputReader{}
	inputReader.EXPECT().GetInputPrefixPath().Return("/input/prefix")
	inputReader.EXPECT().GetInputPath().Return("/input")
	inputReader.EXPECT().Get(mock.Anything).Return(&core.LiteralMap{}, nil)
	pCtx.EXPECT().InputReader().Return(inputReader)

	outputReader := &pluginIOMocks.OutputWriter{}
	outputReader.EXPECT().GetOutputPath().Return("/data/outputs.pb")
	outputReader.EXPECT().GetOutputPrefixPath().Return("/data/")
	outputReader.EXPECT().GetRawOutputPrefix().Return("")
	outputReader.EXPECT().GetCheckpointPrefix().Return("/checkpoint")
	outputReader.EXPECT().GetPreviousCheckpointsPrefix().Return("/prev")
	pCtx.EXPECT().OutputWriter().Return(outputReader)

	taskReader := &mocks.TaskReader{}
	taskReader.EXPECT().Read(mock.Anything).Return(taskTemplate, nil)
	pCtx.EXPECT().TaskReader().Return(taskReader)

	tID := &mocks.TaskExecutionID{}
	tID.EXPECT().GetID().Return(&core.TaskExecutionIdentifier{
		NodeExecutionId: &core.NodeExecutionIdentifier{
			ExecutionId: &core.WorkflowExecutionIdentifier{
				Name:    "my_name",
				Project: "my_project",
				Domain:  "my_domain",
			},
		},
	})
	tID.EXPECT().GetGeneratedName().Return(testTaskID)
	tID.EXPECT().GetUniqueNodeID().Return("an-unique-id")

	taskExecutionMetadata := &mocks.TaskExecutionMetadata{}
	taskExecutionMetadata.EXPECT().GetTaskExecutionID().Return(tID)
	taskExecutionMetadata.EXPECT().GetAnnotations().Return(testAnnotations)
	taskExecutionMetadata.EXPECT().GetLabels().Return(testLabels)
	taskExecutionMetadata.EXPECT().GetPlatformResources().Return(&testPlatformResources)
	taskExecutionMetadata.EXPECT().GetMaxAttempts().Return(uint32(1))
	taskExecutionMetadata.EXPECT().IsInterruptible().Return(false)
	taskExecutionMetadata.EXPECT().GetEnvironmentVariables().Return(nil)
	taskExecutionMetadata.EXPECT().GetK8sServiceAccount().Return(defaultServiceAccountName)
	taskExecutionMetadata.EXPECT().GetNamespace().Return(defaultNamespace)
	taskExecutionMetadata.EXPECT().GetConsoleURL().Return("")
	overrides := &mocks.TaskOverrides{}
	overrides.EXPECT().GetResources().Return(resources)
	overrides.EXPECT().GetExtendedResources().Return(nil)
	overrides.EXPECT().GetContainerImage().Return("")
	taskExecutionMetadata.EXPECT().GetOverrides().Return(overrides)
	pCtx.EXPECT().TaskExecutionMetadata().Return(taskExecutionMetadata)

	pluginStateReaderMock := mocks.PluginStateReader{}
	pluginStateReaderMock.EXPECT().Get(mock.AnythingOfType(reflect.TypeOf(&pluginState).String())).RunAndReturn(
		func(v interface{}) (uint8, error) {
			*(v.(*k8s.PluginState)) = pluginState
			return 0, nil
		})

	// Add K8sReader mock
	reader := fake.NewFakeClient(pods...)
	pCtx.EXPECT().K8sReader().Return(reader)

	pCtx.EXPECT().PluginStateReader().Return(&pluginStateReaderMock)
	return pCtx
}

func TestBuildResourceDaskHappyPath(t *testing.T) {
	daskResourceHandler := daskResourceHandler{}

	taskTemplate := dummyDaskTaskTemplate("", nil, "")
	taskContext := dummyDaskTaskContext(taskTemplate, &defaultResources, nil, false)
	r, err := daskResourceHandler.BuildResource(context.TODO(), taskContext)
	assert.Nil(t, err)
	assert.NotNil(t, r)
	daskJob, ok := r.(*daskAPI.DaskJob)
	assert.True(t, ok)

	var defaultTolerations []v1.Toleration
	defaultNodeSelector := map[string]string{}
	defaultAffinity := &v1.Affinity{
		NodeAffinity:    nil,
		PodAffinity:     nil,
		PodAntiAffinity: nil,
	}

	// Job
	jobSpec := daskJob.Spec.Job.Spec
	assert.Equal(t, testAnnotations, daskJob.GetAnnotations())
	assert.Equal(t, testLabels, daskJob.GetLabels())
	assert.Equal(t, v1.RestartPolicyNever, jobSpec.RestartPolicy)
	assert.Equal(t, "job-runner", jobSpec.Containers[0].Name)
	assert.Equal(t, defaultTestImage, jobSpec.Containers[0].Image)
	assert.Equal(t, testArgs, jobSpec.Containers[0].Args)
	assert.Equal(t, defaultResources, jobSpec.Containers[0].Resources)
	assert.Equal(t, defaultTolerations, jobSpec.Tolerations)
	assert.Equal(t, defaultNodeSelector, jobSpec.NodeSelector)
	assert.Equal(t, defaultAffinity, jobSpec.Affinity)

	// Flyte adds more environment variables to the runner
	assert.Contains(t, jobSpec.Containers[0].Env, testEnvVars[0])

	// Cluster
	assert.Equal(t, testAnnotations, daskJob.Spec.Cluster.GetAnnotations())
	assert.Equal(t, testLabels, daskJob.Spec.Cluster.GetLabels())

	// Scheduler
	schedulerSpec := daskJob.Spec.Cluster.Spec.Scheduler.Spec
	expectedPorts := []v1.ContainerPort{
		{
			Name:          "tcp-comm",
			ContainerPort: 8786,
			Protocol:      "TCP",
		},
		{
			Name:          "dashboard",
			ContainerPort: 8787,
			Protocol:      "TCP",
		},
	}
	assert.Equal(t, v1.RestartPolicyAlways, schedulerSpec.RestartPolicy)
	assert.Equal(t, defaultTestImage, schedulerSpec.Containers[0].Image)
	assert.Equal(t, defaultResources, schedulerSpec.Containers[0].Resources)
	assert.Equal(t, []string{"dask", "scheduler"}, schedulerSpec.Containers[0].Args)
	assert.Equal(t, expectedPorts, schedulerSpec.Containers[0].Ports)
	// Flyte adds more environment variables to the scheduler
	assert.Contains(t, schedulerSpec.Containers[0].Env, testEnvVars[0])
	assert.Equal(t, defaultTolerations, schedulerSpec.Tolerations)
	assert.Equal(t, defaultNodeSelector, schedulerSpec.NodeSelector)
	assert.Equal(t, defaultAffinity, schedulerSpec.Affinity)

	schedulerServiceSpec := daskJob.Spec.Cluster.Spec.Scheduler.Service
	expectedSelector := map[string]string{
		"dask.org/cluster-name": testTaskID,
		"dask.org/component":    "scheduler",
	}
	expectedSerivcePorts := []v1.ServicePort{
		{
			Name:       "tcp-comm",
			Protocol:   "TCP",
			Port:       8786,
			TargetPort: intstr.FromString("tcp-comm"),
		},
		{
			Name:       "dashboard",
			Protocol:   "TCP",
			Port:       8787,
			TargetPort: intstr.FromString("dashboard"),
		},
	}
	assert.Equal(t, v1.ServiceTypeNodePort, schedulerServiceSpec.Type)
	assert.Equal(t, expectedSelector, schedulerServiceSpec.Selector)
	assert.Equal(t, expectedSerivcePorts, schedulerServiceSpec.Ports)

	// Default Workers
	workerSpec := daskJob.Spec.Cluster.Spec.Worker.Spec
	assert.Equal(t, testNWorkers, daskJob.Spec.Cluster.Spec.Worker.Replicas)
	assert.Equal(t, "dask-worker", workerSpec.Containers[0].Name)
	assert.Equal(t, defaultTestImage, workerSpec.Containers[0].Image)
	assert.Equal(t, defaultResources, workerSpec.Containers[0].Resources)
	// Flyte adds more environment variables to the worker
	assert.Contains(t, workerSpec.Containers[0].Env, testEnvVars[0])
	assert.Equal(t, defaultTolerations, workerSpec.Tolerations)
	assert.Equal(t, defaultNodeSelector, workerSpec.NodeSelector)
	assert.Equal(t, defaultAffinity, workerSpec.Affinity)
	assert.Equal(t, []string{
		"dask",
		"worker",
		"--name",
		"$(DASK_WORKER_NAME)",
		"--nthreads",
		"8",
		"--memory-limit",
		"17G",
	}, workerSpec.Containers[0].Args)
	assert.Equal(t, workerSpec.RestartPolicy, v1.RestartPolicyAlways)
}

func TestBuildResourceDaskCustomImages(t *testing.T) {
	customImage := "customImage"

	daskResourceHandler := daskResourceHandler{}
	taskTemplate := dummyDaskTaskTemplate(customImage, nil, "")
	taskContext := dummyDaskTaskContext(taskTemplate, &v1.ResourceRequirements{}, nil, false)
	r, err := daskResourceHandler.BuildResource(context.TODO(), taskContext)
	assert.Nil(t, err)
	assert.NotNil(t, r)
	daskJob, ok := r.(*daskAPI.DaskJob)
	assert.True(t, ok)

	// Job
	jobSpec := daskJob.Spec.Job.Spec
	assert.Equal(t, defaultTestImage, jobSpec.Containers[0].Image)

	// Scheduler
	schedulerSpec := daskJob.Spec.Cluster.Spec.Scheduler.Spec
	assert.Equal(t, customImage, schedulerSpec.Containers[0].Image)

	// Default Workers
	workerSpec := daskJob.Spec.Cluster.Spec.Worker.Spec
	assert.Equal(t, customImage, workerSpec.Containers[0].Image)
}

func TestBuildResourceDaskDefaultResoureRequirements(t *testing.T) {
	flyteWorkflowResources := v1.ResourceRequirements{
		Requests: v1.ResourceList{
			v1.ResourceCPU: resource.MustParse("1"),
		},
		Limits: v1.ResourceList{
			v1.ResourceCPU:    resource.MustParse("2"),
			v1.ResourceMemory: resource.MustParse("2G"),
		},
	}

	daskResourceHandler := daskResourceHandler{}
	taskTemplate := dummyDaskTaskTemplate("", nil, "")
	taskContext := dummyDaskTaskContext(taskTemplate, &flyteWorkflowResources, nil, false)
	r, err := daskResourceHandler.BuildResource(context.TODO(), taskContext)
	assert.Nil(t, err)
	assert.NotNil(t, r)
	daskJob, ok := r.(*daskAPI.DaskJob)
	assert.True(t, ok)

	expectedResources := v1.ResourceRequirements{
		Requests: v1.ResourceList{
			v1.ResourceCPU:    resource.MustParse("1"),
			v1.ResourceMemory: resource.MustParse("2G"),
		},
		Limits: v1.ResourceList{
			v1.ResourceCPU:    resource.MustParse("2"),
			v1.ResourceMemory: resource.MustParse("2G"),
		},
	}

	// Job
	jobSpec := daskJob.Spec.Job.Spec
	assert.Equal(t, expectedResources, jobSpec.Containers[0].Resources)

	// Scheduler
	schedulerSpec := daskJob.Spec.Cluster.Spec.Scheduler.Spec
	assert.Equal(t, expectedResources, schedulerSpec.Containers[0].Resources)

	// Default Workers
	workerSpec := daskJob.Spec.Cluster.Spec.Worker.Spec
	assert.Equal(t, expectedResources, workerSpec.Containers[0].Resources)
	assert.Contains(t, workerSpec.Containers[0].Args, "--nthreads")
	assert.Contains(t, workerSpec.Containers[0].Args, "2")
	assert.Contains(t, workerSpec.Containers[0].Args, "--memory-limit")
	assert.Contains(t, workerSpec.Containers[0].Args, "2G")
}

func TestBuildResourceDaskAdjustResoureRequirements(t *testing.T) {
	flyteWorkflowResources := v1.ResourceRequirements{
		Requests: v1.ResourceList{
			v1.ResourceCPU:    resource.MustParse("1"),
			v1.ResourceMemory: resource.MustParse("2G"),
		},
		Limits: v1.ResourceList{
			v1.ResourceCPU: resource.MustParse("16"), // Higher than platform limits
			// Unset memory should be defaulted to from the request
		},
	}

	daskResourceHandler := daskResourceHandler{}
	taskTemplate := dummyDaskTaskTemplate("", nil, "")
	taskContext := dummyDaskTaskContext(taskTemplate, &flyteWorkflowResources, nil, false)
	r, err := daskResourceHandler.BuildResource(context.TODO(), taskContext)
	assert.Nil(t, err)
	assert.NotNil(t, r)
	daskJob, ok := r.(*daskAPI.DaskJob)
	assert.True(t, ok)

	expectedResources := v1.ResourceRequirements{
		Requests: v1.ResourceList{
			v1.ResourceCPU:    resource.MustParse("1"),
			v1.ResourceMemory: resource.MustParse("2G"),
		},
		Limits: v1.ResourceList{
			v1.ResourceCPU:    testPlatformResources.Limits[v1.ResourceCPU],
			v1.ResourceMemory: flyteWorkflowResources.Requests[v1.ResourceMemory],
		},
	}

	// Job
	jobSpec := daskJob.Spec.Job.Spec
	assert.Equal(t, expectedResources, jobSpec.Containers[0].Resources)

	// Scheduler
	schedulerSpec := daskJob.Spec.Cluster.Spec.Scheduler.Spec
	assert.Equal(t, expectedResources, schedulerSpec.Containers[0].Resources)

	// Default Workers
	workerSpec := daskJob.Spec.Cluster.Spec.Worker.Spec
	assert.Equal(t, expectedResources, workerSpec.Containers[0].Resources)
	assert.Contains(t, workerSpec.Containers[0].Args, "--nthreads")
	assert.Contains(t, workerSpec.Containers[0].Args, "10") // from the adjusted, platform limits
	assert.Contains(t, workerSpec.Containers[0].Args, "--memory-limit")
	assert.Contains(t, workerSpec.Containers[0].Args, "2G")
}

func TestBuildResourcesDaskCustomResoureRequirements(t *testing.T) {
	protobufResources := core.Resources{
		Requests: []*core.Resources_ResourceEntry{
			{
				Name:  core.Resources_CPU,
				Value: "5",
			},
		},
		Limits: []*core.Resources_ResourceEntry{
			{
				Name:  core.Resources_CPU,
				Value: "10",
			},
			{
				Name:  core.Resources_MEMORY,
				Value: "15G",
			},
		},
	}
	expectedPbResources := proto.Clone(&protobufResources).(*core.Resources)
	// We expect the unset memory request to come from the set memory limit
	expectedPbResources.Requests = append(expectedPbResources.Requests, &core.Resources_ResourceEntry{
		Name:  core.Resources_MEMORY,
		Value: "15G",
	})
	expectedResources, _ := flytek8s.ToK8sResourceRequirements(expectedPbResources)

	flyteWorkflowResources := v1.ResourceRequirements{
		Requests: v1.ResourceList{
			v1.ResourceCPU: resource.MustParse("1"),
		},
		Limits: v1.ResourceList{
			v1.ResourceCPU:    resource.MustParse("2"),
			v1.ResourceMemory: resource.MustParse("2G"),
		},
	}

	daskResourceHandler := daskResourceHandler{}
	taskTemplate := dummyDaskTaskTemplate("", &protobufResources, "")
	taskContext := dummyDaskTaskContext(taskTemplate, &flyteWorkflowResources, nil, false)
	r, err := daskResourceHandler.BuildResource(context.TODO(), taskContext)
	assert.Nil(t, err)
	assert.NotNil(t, r)
	daskJob, ok := r.(*daskAPI.DaskJob)
	assert.True(t, ok)

	expectedJobResources := v1.ResourceRequirements{
		Requests: v1.ResourceList{
			v1.ResourceCPU:    resource.MustParse("1"),
			v1.ResourceMemory: resource.MustParse("2G"),
		},
		Limits: v1.ResourceList{
			v1.ResourceCPU:    resource.MustParse("2"),
			v1.ResourceMemory: resource.MustParse("2G"),
		},
	}

	// Job
	jobSpec := daskJob.Spec.Job.Spec
	assert.Equal(t, expectedJobResources, jobSpec.Containers[0].Resources)

	// Scheduler
	schedulerSpec := daskJob.Spec.Cluster.Spec.Scheduler.Spec
	assert.Equal(t, *expectedResources, schedulerSpec.Containers[0].Resources)

	// Default Workers
	workerSpec := daskJob.Spec.Cluster.Spec.Worker.Spec
	assert.Equal(t, *expectedResources, workerSpec.Containers[0].Resources)
	assert.Contains(t, workerSpec.Containers[0].Args, "--nthreads")
	assert.Contains(t, workerSpec.Containers[0].Args, "10")
	assert.Contains(t, workerSpec.Containers[0].Args, "--memory-limit")
	assert.Contains(t, workerSpec.Containers[0].Args, "15G")
}

func TestBuildResourceDaskInterruptible(t *testing.T) {
	defaultNodeSelector := map[string]string{}
	var defaultAffinity v1.Affinity
	var defaultTolerations []v1.Toleration

	interruptibleNodeSelector := map[string]string{
		"x/interruptible": "true",
	}
	interruptibleNodeSelectorRequirement := &v1.NodeSelectorRequirement{
		Key:      "x/interruptible",
		Operator: v1.NodeSelectorOpIn,
		Values:   []string{"true"},
	}
	interruptibleTolerations := []v1.Toleration{
		{
			Key:      "x/flyte",
			Value:    "interruptible",
			Operator: "Equal",
			Effect:   "NoSchedule",
		},
	}

	assert.NoError(t, config.SetK8sPluginConfig(&config.K8sPluginConfig{
		InterruptibleNodeSelector:            interruptibleNodeSelector,
		InterruptibleNodeSelectorRequirement: interruptibleNodeSelectorRequirement,
		InterruptibleTolerations:             interruptibleTolerations,
	}))

	daskResourceHandler := daskResourceHandler{}

	taskTemplate := dummyDaskTaskTemplate("", nil, "")
	taskContext := dummyDaskTaskContext(taskTemplate, &defaultResources, nil, true)
	r, err := daskResourceHandler.BuildResource(context.TODO(), taskContext)
	assert.Nil(t, err)
	assert.NotNil(t, r)
	daskJob, ok := r.(*daskAPI.DaskJob)
	assert.True(t, ok)

	// Job pod - should not be interruptible
	jobSpec := daskJob.Spec.Job.Spec
	assert.Equal(t, defaultTolerations, jobSpec.Tolerations)
	assert.Equal(t, defaultNodeSelector, jobSpec.NodeSelector)
	assert.Equal(t, &defaultAffinity, jobSpec.Affinity)

	// Scheduler - should not be interruptible
	schedulerSpec := daskJob.Spec.Cluster.Spec.Scheduler.Spec
	assert.Equal(t, defaultTolerations, schedulerSpec.Tolerations)
	assert.Equal(t, defaultNodeSelector, schedulerSpec.NodeSelector)
	assert.Equal(t, &defaultAffinity, schedulerSpec.Affinity)

	// Default Workers - Should be interruptible
	workerSpec := daskJob.Spec.Cluster.Spec.Worker.Spec
	assert.Equal(t, interruptibleTolerations, workerSpec.Tolerations)
	assert.Equal(t, interruptibleNodeSelector, workerSpec.NodeSelector)
	assert.Equal(
		t,
		workerSpec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms[0].MatchExpressions[0],
		*interruptibleNodeSelectorRequirement,
	)
}

func TestBuildResouceDaskUsePodTemplate(t *testing.T) {
	flytek8s.DefaultPodTemplateStore.Store(podTemplate)
	daskResourceHandler := daskResourceHandler{}
	taskTemplate := dummyDaskTaskTemplate("", nil, podTemplateName)
	taskContext := dummyDaskTaskContext(taskTemplate, &defaultResources, nil, false)
	r, err := daskResourceHandler.BuildResource(context.TODO(), taskContext)
	assert.Nil(t, err)
	assert.NotNil(t, r)
	daskJob, ok := r.(*daskAPI.DaskJob)
	assert.True(t, ok)

	assert.Equal(t, podTempaltePriorityClassName, daskJob.Spec.Job.Spec.PriorityClassName)
	assert.Equal(t, podTempaltePriorityClassName, daskJob.Spec.Cluster.Spec.Scheduler.Spec.PriorityClassName)
	assert.Equal(t, podTempaltePriorityClassName, daskJob.Spec.Cluster.Spec.Worker.Spec.PriorityClassName)

	// Cleanup
	flytek8s.DefaultPodTemplateStore.Delete(podTemplate)
}

func TestBuildResourceDaskExtendedResources(t *testing.T) {
	assert.NoError(t, config.SetK8sPluginConfig(&config.K8sPluginConfig{
		GpuDeviceNodeLabel:                 "gpu-node-label",
		GpuPartitionSizeNodeLabel:          "gpu-partition-size",
		GpuResourceName:                    flytek8s.ResourceNvidiaGPU,
		AddTolerationsForExtendedResources: []string{"nvidia.com/gpu"},
	}))

	fixtures := []struct {
		name                      string
		resources                 *v1.ResourceRequirements
		extendedResourcesBase     *core.ExtendedResources
		extendedResourcesOverride *core.ExtendedResources
		expectedNsr               []v1.NodeSelectorTerm
		expectedTol               []v1.Toleration
	}{
		{
			"without overrides",
			&v1.ResourceRequirements{
				Limits: v1.ResourceList{
					flytek8s.ResourceNvidiaGPU: resource.MustParse("1"),
				},
			},
			&core.ExtendedResources{
				GpuAccelerator: &core.GPUAccelerator{
					Device: "nvidia-tesla-t4",
				},
			},
			nil,
			[]v1.NodeSelectorTerm{
				{
					MatchExpressions: []v1.NodeSelectorRequirement{
						{
							Key:      "gpu-node-label",
							Operator: v1.NodeSelectorOpIn,
							Values:   []string{"nvidia-tesla-t4"},
						},
					},
				},
			},
			[]v1.Toleration{
				{
					Key:      "gpu-node-label",
					Value:    "nvidia-tesla-t4",
					Operator: v1.TolerationOpEqual,
					Effect:   v1.TaintEffectNoSchedule,
				},
				{
					Key:      "nvidia.com/gpu",
					Operator: v1.TolerationOpExists,
					Effect:   v1.TaintEffectNoSchedule,
				},
			},
		},
		{
			"with overrides",
			&v1.ResourceRequirements{
				Limits: v1.ResourceList{
					flytek8s.ResourceNvidiaGPU: resource.MustParse("1"),
				},
			},
			&core.ExtendedResources{
				GpuAccelerator: &core.GPUAccelerator{
					Device: "nvidia-tesla-t4",
				},
			},
			&core.ExtendedResources{
				GpuAccelerator: &core.GPUAccelerator{
					Device: "nvidia-tesla-a100",
					PartitionSizeValue: &core.GPUAccelerator_PartitionSize{
						PartitionSize: "1g.5gb",
					},
				},
			},
			[]v1.NodeSelectorTerm{
				{
					MatchExpressions: []v1.NodeSelectorRequirement{
						{
							Key:      "gpu-node-label",
							Operator: v1.NodeSelectorOpIn,
							Values:   []string{"nvidia-tesla-a100"},
						},
						{
							Key:      "gpu-partition-size",
							Operator: v1.NodeSelectorOpIn,
							Values:   []string{"1g.5gb"},
						},
					},
				},
			},
			[]v1.Toleration{
				{
					Key:      "gpu-node-label",
					Value:    "nvidia-tesla-a100",
					Operator: v1.TolerationOpEqual,
					Effect:   v1.TaintEffectNoSchedule,
				},
				{
					Key:      "gpu-partition-size",
					Value:    "1g.5gb",
					Operator: v1.TolerationOpEqual,
					Effect:   v1.TaintEffectNoSchedule,
				},
				{
					Key:      "nvidia.com/gpu",
					Operator: v1.TolerationOpExists,
					Effect:   v1.TaintEffectNoSchedule,
				},
			},
		},
	}

	for _, f := range fixtures {
		t.Run(f.name, func(t *testing.T) {
			taskTemplate := dummyDaskTaskTemplate("", nil, "")
			taskTemplate.ExtendedResources = f.extendedResourcesBase
			taskContext := dummyDaskTaskContext(taskTemplate, f.resources, f.extendedResourcesOverride, false)
			daskResourceHandler := daskResourceHandler{}
			r, err := daskResourceHandler.BuildResource(context.TODO(), taskContext)
			assert.Nil(t, err)
			assert.NotNil(t, r)
			daskJob, ok := r.(*daskAPI.DaskJob)
			assert.True(t, ok)

			// Job pod
			jobSpec := daskJob.Spec.Job.Spec
			assert.EqualValues(
				t,
				f.expectedNsr,
				jobSpec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms,
			)
			assert.EqualValues(
				t,
				f.expectedTol,
				jobSpec.Tolerations,
			)

			// Scheduler
			schedulerSpec := daskJob.Spec.Cluster.Spec.Scheduler.Spec
			assert.EqualValues(
				t,
				f.expectedNsr,
				schedulerSpec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms,
			)
			assert.EqualValues(
				t,
				f.expectedTol,
				schedulerSpec.Tolerations,
			)

			// Default Workers
			workerSpec := daskJob.Spec.Cluster.Spec.Worker.Spec
			assert.EqualValues(
				t,
				f.expectedNsr,
				workerSpec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms,
			)
			assert.EqualValues(
				t,
				f.expectedTol,
				workerSpec.Tolerations,
			)
		})
	}
}

func TestBuildResourceDaskGroupResourcesGPU(t *testing.T) {
	originalConfig := *config.GetK8sPluginConfig()
	t.Cleanup(func() {
		assert.NoError(t, config.SetK8sPluginConfig(&originalConfig))
	})

	resourceToleration := v1.Toleration{
		Key:      "dedicated",
		Value:    "gpu",
		Operator: v1.TolerationOpEqual,
		Effect:   v1.TaintEffectNoSchedule,
	}
	extendedResourceToleration := v1.Toleration{
		Key:      flytek8s.ResourceNvidiaGPU,
		Operator: v1.TolerationOpExists,
		Effect:   v1.TaintEffectNoSchedule,
	}
	deviceToleration := v1.Toleration{
		Key:      "gpu-node-label",
		Value:    "nvidia-tesla-t4",
		Operator: v1.TolerationOpEqual,
		Effect:   v1.TaintEffectNoSchedule,
	}
	interruptibleToleration := v1.Toleration{
		Key:      "x/flyte",
		Value:    "interruptible",
		Operator: v1.TolerationOpEqual,
		Effect:   v1.TaintEffectNoSchedule,
	}
	deviceAffinity := &v1.Affinity{
		NodeAffinity: &v1.NodeAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: &v1.NodeSelector{
				NodeSelectorTerms: []v1.NodeSelectorTerm{
					{
						MatchExpressions: []v1.NodeSelectorRequirement{
							{
								Key:      "gpu-node-label",
								Operator: v1.NodeSelectorOpIn,
								Values:   []string{"nvidia-tesla-t4"},
							},
						},
					},
				},
			},
		},
	}
	assert.NoError(t, config.SetK8sPluginConfig(&config.K8sPluginConfig{
		GpuDeviceNodeLabel: "gpu-node-label",
		GpuResourceName:    flytek8s.ResourceNvidiaGPU,
		ResourceTolerations: map[v1.ResourceName][]v1.Toleration{
			flytek8s.ResourceNvidiaGPU: {resourceToleration},
		},
		AddTolerationsForExtendedResources: []string{flytek8s.ResourceNvidiaGPU},
		AcceleratorDeviceClasses: map[string]config.AcceleratorDeviceClassConfig{
			core.GPUAccelerator_AMD_GPU.String(): {ResourceName: "amd.com/gpu"},
		},
		InterruptibleTolerations: []v1.Toleration{interruptibleToleration},
	}))

	cpu := &core.Resources{
		Requests: []*core.Resources_ResourceEntry{{Name: core.Resources_CPU, Value: "1"}},
	}
	// The SDK sends a GPU as a request without a limit.
	gpu := &core.Resources{
		Requests: []*core.Resources_ResourceEntry{
			{Name: core.Resources_CPU, Value: "1"},
			{Name: core.Resources_GPU, Value: "2"},
		},
	}
	gpuLimit := &core.Resources{Limits: gpu.GetRequests()}
	t4 := &core.ExtendedResources{GpuAccelerator: &core.GPUAccelerator{Device: "nvidia-tesla-t4"}}

	tests := []struct {
		name              string
		task              *core.Resources
		scheduler         *core.Resources
		worker            *core.Resources
		extendedResources *core.ExtendedResources
		expectScheduler   bool
		expectWorker      bool
	}{
		{name: "worker", task: cpu, scheduler: cpu, worker: gpu, expectWorker: true},
		{name: "worker with only limits", task: cpu, scheduler: cpu, worker: gpuLimit, expectWorker: true},
		{name: "worker with accelerator", task: cpu, scheduler: cpu, worker: gpu, extendedResources: t4, expectWorker: true},
		{name: "scheduler", task: cpu, scheduler: gpu, worker: cpu, expectScheduler: true},
		{name: "scheduler with accelerator", task: cpu, scheduler: gpu, worker: cpu, extendedResources: t4, expectScheduler: true},
		{name: "scheduler and worker without own resources use the task's", task: gpu, expectScheduler: true, expectWorker: true},
		{name: "task, scheduler and worker with accelerator", task: gpu, scheduler: gpu, worker: gpu, extendedResources: t4, expectScheduler: true, expectWorker: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			taskTemplate := dummyDaskTaskTemplateWithGroupResources(t, tt.task, tt.scheduler, tt.worker)
			taskTemplate.ExtendedResources = tt.extendedResources
			taskContext := dummyDaskTaskContext(taskTemplate, &v1.ResourceRequirements{}, nil, false)
			r, err := daskResourceHandler{}.BuildResource(context.TODO(), taskContext)
			require.NoError(t, err)
			cluster := r.(*daskAPI.DaskJob).Spec.Cluster.Spec

			for _, group := range []struct {
				name      string
				spec      v1.PodSpec
				expectGPU bool
			}{
				{"scheduler", cluster.Scheduler.Spec, tt.expectScheduler},
				{"worker", cluster.Worker.Spec, tt.expectWorker},
			} {
				resources := group.spec.Containers[0].Resources
				assert.NotContains(t, resources.Requests, v1.ResourceName("gpu"), group.name)
				assert.NotContains(t, resources.Limits, v1.ResourceName("gpu"), group.name)

				if !group.expectGPU {
					assert.NotContains(t, resources.Requests, v1.ResourceName(flytek8s.ResourceNvidiaGPU), group.name)
					assert.NotContains(t, resources.Limits, v1.ResourceName(flytek8s.ResourceNvidiaGPU), group.name)
					assert.Empty(t, group.spec.Tolerations, group.name)
					continue
				}

				// Kubernetes requires the request and the limit of an extended resource to be equal.
				assert.Equal(t, resource.MustParse("2"), resources.Requests[flytek8s.ResourceNvidiaGPU], group.name)
				assert.Equal(t, resource.MustParse("2"), resources.Limits[flytek8s.ResourceNvidiaGPU], group.name)

				expectedTolerations := []v1.Toleration{resourceToleration, extendedResourceToleration}
				if tt.extendedResources != nil {
					expectedTolerations = append(expectedTolerations, deviceToleration)
					assert.Equal(t, deviceAffinity, group.spec.Affinity, group.name)
				}
				assert.ElementsMatch(t, expectedTolerations, group.spec.Tolerations, group.name)
			}
		})
	}

	t.Run("task GPU is not added to groups with their own resources", func(t *testing.T) {
		taskTemplate := dummyDaskTaskTemplateWithGroupResources(t, gpu, cpu, cpu)
		taskContext := dummyDaskTaskContext(taskTemplate, &v1.ResourceRequirements{}, nil, false)
		r, err := daskResourceHandler{}.BuildResource(context.TODO(), taskContext)
		require.NoError(t, err)
		spec := r.(*daskAPI.DaskJob).Spec

		assert.Equal(t, resource.MustParse("2"), spec.Job.Spec.Containers[0].Resources.Limits[flytek8s.ResourceNvidiaGPU])
		for _, podSpec := range []v1.PodSpec{spec.Cluster.Spec.Scheduler.Spec, spec.Cluster.Spec.Worker.Spec} {
			assert.NotContains(t, podSpec.Containers[0].Resources.Requests, v1.ResourceName(flytek8s.ResourceNvidiaGPU))
			assert.NotContains(t, podSpec.Containers[0].Resources.Limits, v1.ResourceName(flytek8s.ResourceNvidiaGPU))
		}
	})

	t.Run("accelerator override", func(t *testing.T) {
		taskTemplate := dummyDaskTaskTemplateWithGroupResources(t, cpu, cpu, gpu)
		taskTemplate.ExtendedResources = t4
		override := &core.ExtendedResources{GpuAccelerator: &core.GPUAccelerator{
			Device:      "amd-mi300x",
			DeviceClass: core.GPUAccelerator_AMD_GPU,
		}}
		taskContext := dummyDaskTaskContext(taskTemplate, &v1.ResourceRequirements{}, override, false)
		r, err := daskResourceHandler{}.BuildResource(context.TODO(), taskContext)
		require.NoError(t, err)

		resources := r.(*daskAPI.DaskJob).Spec.Cluster.Spec.Worker.Spec.Containers[0].Resources
		for _, list := range []v1.ResourceList{resources.Requests, resources.Limits} {
			assert.Equal(t, resource.MustParse("2"), list["amd.com/gpu"])
			assert.NotContains(t, list, v1.ResourceName("gpu"))
			assert.NotContains(t, list, v1.ResourceName(flytek8s.ResourceNvidiaGPU))
		}
	})

	t.Run("only the worker is interruptible", func(t *testing.T) {
		taskTemplate := dummyDaskTaskTemplateWithGroupResources(t, cpu, cpu, cpu)
		taskContext := dummyDaskTaskContext(taskTemplate, &v1.ResourceRequirements{}, nil, true)
		r, err := daskResourceHandler{}.BuildResource(context.TODO(), taskContext)
		require.NoError(t, err)

		cluster := r.(*daskAPI.DaskJob).Spec.Cluster.Spec
		assert.Empty(t, cluster.Scheduler.Spec.Tolerations)
		assert.Equal(t, []v1.Toleration{interruptibleToleration}, cluster.Worker.Spec.Tolerations)
	})
}

func TestGetPropertiesDask(t *testing.T) {
	daskResourceHandler := daskResourceHandler{}
	expected := k8s.PluginProperties{KeepsPodSpecMutations: true}
	assert.Equal(t, expected, daskResourceHandler.GetProperties())
}

func TestBuildIdentityResourceDask(t *testing.T) {
	daskResourceHandler := daskResourceHandler{}
	expected := &daskAPI.DaskJob{
		TypeMeta: metav1.TypeMeta{
			Kind:       KindDaskJob,
			APIVersion: daskAPI.SchemeGroupVersion.String(),
		},
	}

	taskTemplate := dummyDaskTaskTemplate("", nil, "")
	taskContext := dummyDaskTaskContext(taskTemplate, &v1.ResourceRequirements{}, nil, false)
	identityResources, err := daskResourceHandler.BuildIdentityResource(context.TODO(), taskContext.TaskExecutionMetadata())
	if err != nil {
		panic(err)
	}
	assert.Equal(t, expected, identityResources)
}

func TestGetTaskPhaseDask(t *testing.T) {
	daskResourceHandler := daskResourceHandler{}
	ctx := context.TODO()

	taskTemplate := dummyDaskTaskTemplate("", nil, "")
	pluginContext := dummyDaskPluginContext(taskTemplate, &v1.ResourceRequirements{}, k8s.PluginState{})
	expectedLogCtx := &core.LogContext{
		PrimaryPodName: "job-runner-pod-name",
		Pods: []*core.PodLogContext{
			{
				Namespace:            defaultNamespace,
				PodName:              "job-runner-pod-name",
				PrimaryContainerName: "job-runner",
				Containers: []*core.ContainerContext{
					{
						ContainerName: "job-runner",
					},
				},
			},
		},
	}

	taskPhase, err := daskResourceHandler.GetTaskPhase(ctx, pluginContext, dummyDaskJob(""))
	assert.NoError(t, err)
	assert.Equal(t, taskPhase.Phase(), pluginsCore.PhaseInitializing)
	assert.NotNil(t, taskPhase.Info())
	assert.NotNil(t, taskPhase.Info().Logs)
	assert.NotNil(t, taskPhase.Info().LogContext)
	assert.Nil(t, err)

	taskPhase, err = daskResourceHandler.GetTaskPhase(ctx, pluginContext, dummyDaskJob(daskAPI.DaskJobCreated))
	assert.NoError(t, err)
	assert.Equal(t, taskPhase.Phase(), pluginsCore.PhaseInitializing)
	assert.NotNil(t, taskPhase.Info())
	assert.NotNil(t, taskPhase.Info().Logs)
	assert.NotNil(t, taskPhase.Info().LogContext)
	assert.Nil(t, err)

	taskPhase, err = daskResourceHandler.GetTaskPhase(ctx, pluginContext, dummyDaskJob(daskAPI.DaskJobClusterCreated))
	assert.NoError(t, err)
	assert.Equal(t, taskPhase.Phase(), pluginsCore.PhaseInitializing)
	assert.NotNil(t, taskPhase.Info())
	assert.NotNil(t, taskPhase.Info().Logs)
	assert.NotNil(t, taskPhase.Info().LogContext)
	assert.Nil(t, err)

	taskPhase, err = daskResourceHandler.GetTaskPhase(ctx, pluginContext, dummyDaskJob(daskAPI.DaskJobRunning))
	assert.NoError(t, err)
	assert.Equal(t, taskPhase.Phase(), pluginsCore.PhaseRunning)
	assert.NotNil(t, taskPhase.Info())
	assert.NotNil(t, taskPhase.Info().Logs)
	assert.Equal(t, expectedLogCtx.PrimaryPodName, taskPhase.Info().LogContext.PrimaryPodName)
	assert.Nil(t, err)

	taskPhase, err = daskResourceHandler.GetTaskPhase(ctx, pluginContext, dummyDaskJob(daskAPI.DaskJobSuccessful))
	assert.NoError(t, err)
	assert.Equal(t, taskPhase.Phase(), pluginsCore.PhaseSuccess)
	assert.NotNil(t, taskPhase.Info())
	assert.NotNil(t, taskPhase.Info().Logs)
	assert.Equal(t, expectedLogCtx.PrimaryPodName, taskPhase.Info().LogContext.PrimaryPodName)
	assert.Nil(t, err)

	taskPhase, err = daskResourceHandler.GetTaskPhase(ctx, pluginContext, dummyDaskJob(daskAPI.DaskJobFailed))
	assert.NoError(t, err)
	assert.Equal(t, taskPhase.Phase(), pluginsCore.PhaseRetryableFailure)
	assert.NotNil(t, taskPhase.Info())
	assert.NotNil(t, taskPhase.Info().Logs)
	assert.Equal(t, expectedLogCtx.PrimaryPodName, taskPhase.Info().LogContext.PrimaryPodName)
	assert.Nil(t, err)
}

func TestGetTaskPhaseIncreasePhaseVersion(t *testing.T) {
	daskResourceHandler := daskResourceHandler{}
	ctx := context.TODO()

	pluginState := k8s.PluginState{
		Phase:        pluginsCore.PhaseInitializing,
		PhaseVersion: pluginsCore.DefaultPhaseVersion,
		Reason:       "task submitted to K8s",
	}
	taskTemplate := dummyDaskTaskTemplate("", nil, "")

	pluginContext := dummyDaskPluginContext(taskTemplate, &v1.ResourceRequirements{}, pluginState)
	taskPhase, err := daskResourceHandler.GetTaskPhase(ctx, pluginContext, dummyDaskJob(daskAPI.DaskJobCreated))

	assert.NoError(t, err)
	assert.Equal(t, taskPhase.Version(), pluginsCore.DefaultPhaseVersion+1)
}

func TestGetTaskPhaseWithNamespaceInLogContext(t *testing.T) {
	daskResourceHandler := daskResourceHandler{}
	ctx := context.TODO()

	taskTemplate := dummyDaskTaskTemplate("", nil, "")
	pluginContext := dummyDaskPluginContext(taskTemplate, &v1.ResourceRequirements{}, k8s.PluginState{})

	taskPhase, err := daskResourceHandler.GetTaskPhase(ctx, pluginContext, dummyDaskJob(daskAPI.DaskJobRunning))
	assert.NoError(t, err)
	assert.NotNil(t, taskPhase.Info())
	assert.NotNil(t, taskPhase.Info().LogContext)
	assert.Equal(t, 1, len(taskPhase.Info().LogContext.Pods))

	// Verify namespace is set in the pod log context
	podLogContext := taskPhase.Info().LogContext.Pods[0]
	assert.Equal(t, defaultNamespace, podLogContext.Namespace)
	assert.Equal(t, "job-runner-pod-name", podLogContext.PodName)
	assert.Equal(t, defaultDaskJobRunnerPrimaryContainerName, podLogContext.PrimaryContainerName)
}

func TestSchedulerPodLookupIgnoresOtherDaskClusters(t *testing.T) {
	ctx := context.TODO()
	daskJobName := "dask-job-name"
	schedulerPodName := daskJobName + "-scheduler-abc12"

	mkSchedulerPod := func(clusterName, podName string, ready bool) *v1.Pod {
		return &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      podName,
				Namespace: defaultNamespace,
				Labels:    map[string]string{daskClusterNameLabelKey: clusterName},
			},
			Spec: v1.PodSpec{Containers: []v1.Container{{Name: "scheduler"}}},
			Status: v1.PodStatus{
				Phase:             v1.PodRunning,
				ContainerStatuses: []v1.ContainerStatus{{Name: "scheduler", Ready: ready}},
			},
		}
	}
	// Another job's scheduler pod also starts with this job's name and contains "scheduler".
	pCtx := &k8smocks.PluginContext{}
	pCtx.EXPECT().K8sReader().Return(fake.NewFakeClient(
		mkSchedulerPod(daskJobName, schedulerPodName, true),
		mkSchedulerPod(daskJobName+"-2", daskJobName+"-2-scheduler-def34", false),
	))

	ready, err := isDaskSchedulerReady(ctx, daskJobName, pCtx)
	assert.NoError(t, err)
	assert.True(t, ready)

	podName, err := getDaskSchedulerPodName(ctx, daskJobName, pCtx)
	assert.NoError(t, err)
	assert.Equal(t, schedulerPodName, podName)
}

func TestGetTaskPhaseWithFailedPod(t *testing.T) {
	daskResourceHandler := daskResourceHandler{}
	ctx := context.TODO()

	// Create a failed pod in the fake client
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "job-runner-pod-name",
			Namespace: defaultNamespace,
		},
		Status: v1.PodStatus{
			Phase: v1.PodFailed,
			ContainerStatuses: []v1.ContainerStatus{
				{
					Name: defaultDaskJobRunnerPrimaryContainerName,
					State: v1.ContainerState{
						Terminated: &v1.ContainerStateTerminated{
							ExitCode: 1,
							Reason:   "Error",
							Message:  "Container failed",
						},
					},
				},
			},
		},
	}

	taskTemplate := dummyDaskTaskTemplate("", nil, "")
	pluginContext := dummyDaskPluginContextWithPods(taskTemplate, &v1.ResourceRequirements{}, k8s.PluginState{}, pod)

	// Even though DaskJob status is running, should return failure due to pod status
	taskPhase, err := daskResourceHandler.GetTaskPhase(ctx, pluginContext, dummyDaskJob(daskAPI.DaskJobRunning))
	assert.NoError(t, err)
	assert.True(t, taskPhase.Phase().IsFailure())
}

func TestGetTaskPhaseWithPendingPodInvalidImage(t *testing.T) {
	daskResourceHandler := daskResourceHandler{}
	ctx := context.TODO()

	// Create a pending pod with InvalidImageName - this should fail immediately
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "job-runner-pod-name",
			Namespace: defaultNamespace,
		},
		Status: v1.PodStatus{
			Phase: v1.PodPending,
			Conditions: []v1.PodCondition{
				{
					Type:               v1.PodReady,
					Status:             v1.ConditionFalse,
					LastTransitionTime: metav1.Time{Time: time.Now()},
					Reason:             "ContainersNotReady",
					Message:            "containers with unready status: [job-runner]",
				},
			},
			ContainerStatuses: []v1.ContainerStatus{
				{
					Name:  defaultDaskJobRunnerPrimaryContainerName,
					Ready: false,
					State: v1.ContainerState{
						Waiting: &v1.ContainerStateWaiting{
							Reason:  "InvalidImageName",
							Message: "Invalid image name",
						},
					},
				},
			},
		},
	}

	taskTemplate := dummyDaskTaskTemplate("", nil, "")
	pluginContext := dummyDaskPluginContextWithPods(taskTemplate, &v1.ResourceRequirements{}, k8s.PluginState{}, pod)

	taskPhase, err := daskResourceHandler.GetTaskPhase(ctx, pluginContext, dummyDaskJob(daskAPI.DaskJobClusterCreated))
	assert.NoError(t, err)
	// Should detect the InvalidImageName and return a failure phase
	assert.True(t, taskPhase.Phase().IsFailure())
}

func TestGetTaskPhaseContainerNameConstant(t *testing.T) {
	daskResourceHandler := daskResourceHandler{}
	ctx := context.TODO()

	taskTemplate := dummyDaskTaskTemplate("", nil, "")
	pluginContext := dummyDaskPluginContext(taskTemplate, &v1.ResourceRequirements{}, k8s.PluginState{})

	taskPhase, err := daskResourceHandler.GetTaskPhase(ctx, pluginContext, dummyDaskJob(daskAPI.DaskJobSuccessful))
	assert.NoError(t, err)
	assert.NotNil(t, taskPhase.Info())
	assert.NotNil(t, taskPhase.Info().LogContext)

	// Verify the constant is used for container names
	podLogContext := taskPhase.Info().LogContext.Pods[0]
	assert.Equal(t, defaultDaskJobRunnerPrimaryContainerName, podLogContext.PrimaryContainerName)
	assert.Equal(t, 1, len(podLogContext.Containers))
	assert.Equal(t, defaultDaskJobRunnerPrimaryContainerName, podLogContext.Containers[0].ContainerName)
}

func TestIsTerminal(t *testing.T) {
	daskResourceHandler := daskResourceHandler{}
	ctx := context.Background()

	tests := []struct {
		name           string
		status         daskAPI.JobStatus
		expectedResult bool
	}{
		{"Successful", daskAPI.DaskJobSuccessful, true},
		{"Failed", daskAPI.DaskJobFailed, true},
		{"Running", daskAPI.DaskJobRunning, false},
		{"Created", daskAPI.DaskJobCreated, false},
		{"ClusterCreated", daskAPI.DaskJobClusterCreated, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			job := dummyDaskJob(tt.status)
			result, err := daskResourceHandler.IsTerminal(ctx, job)
			assert.NoError(t, err)
			assert.Equal(t, tt.expectedResult, result)
		})
	}
}

func TestIsTerminal_WrongResourceType(t *testing.T) {
	daskResourceHandler := daskResourceHandler{}
	ctx := context.Background()

	wrongResource := &v1.Pod{}
	result, err := daskResourceHandler.IsTerminal(ctx, wrongResource)
	assert.Error(t, err)
	assert.False(t, result)
	assert.Contains(t, err.Error(), "unexpected resource type")
}

func TestGetCompletionTime(t *testing.T) {
	daskResourceHandler := daskResourceHandler{}

	now := time.Now().Truncate(time.Second)
	earlier := now.Add(-1 * time.Hour)
	evenEarlier := now.Add(-2 * time.Hour)

	tests := []struct {
		name         string
		job          *daskAPI.DaskJob
		expectedTime time.Time
	}{
		{
			name: "uses EndTime",
			job: &daskAPI.DaskJob{
				ObjectMeta: metav1.ObjectMeta{
					CreationTimestamp: metav1.NewTime(evenEarlier),
				},
				Status: daskAPI.DaskJobStatus{
					EndTime:   metav1.NewTime(now),
					StartTime: metav1.NewTime(earlier),
				},
			},
			expectedTime: now,
		},
		{
			name: "falls back to StartTime",
			job: &daskAPI.DaskJob{
				ObjectMeta: metav1.ObjectMeta{
					CreationTimestamp: metav1.NewTime(evenEarlier),
				},
				Status: daskAPI.DaskJobStatus{
					StartTime: metav1.NewTime(now),
				},
			},
			expectedTime: now,
		},
		{
			name: "falls back to CreationTimestamp",
			job: &daskAPI.DaskJob{
				ObjectMeta: metav1.ObjectMeta{
					CreationTimestamp: metav1.NewTime(now),
				},
				Status: daskAPI.DaskJobStatus{},
			},
			expectedTime: now,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := daskResourceHandler.GetCompletionTime(tt.job)
			assert.NoError(t, err)
			assert.Equal(t, tt.expectedTime.Unix(), result.Unix())
		})
	}
}

func TestGetCompletionTime_WrongResourceType(t *testing.T) {
	daskResourceHandler := daskResourceHandler{}

	wrongResource := &v1.Pod{}
	result, err := daskResourceHandler.GetCompletionTime(wrongResource)
	assert.Error(t, err)
	assert.True(t, result.IsZero())
	assert.Contains(t, err.Error(), "unexpected resource type")
}
