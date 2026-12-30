package spark

import (
	"context"
	"os"
	"reflect"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	structpb "github.com/golang/protobuf/ptypes/struct"
	sj "github.com/kubeflow/spark-operator/v2/api/v1beta2"
	sparkOp "github.com/kubeflow/spark-operator/v2/api/v1beta2"
	sparkOpCommon "github.com/kubeflow/spark-operator/v2/pkg/common"
	sparkOpUtil "github.com/kubeflow/spark-operator/v2/pkg/util"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/logs"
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

const sparkMainClass = "MainClass"
const sparkApplicationFile = "local:///spark_app.py"
const testImage = "image://"
const sparkUIAddress = "https://spark-ui.flyte"

var (
	dummySparkConf = map[string]string{
		"spark.driver.memory":             "200M",
		"spark.driver.cores":              "1",
		"spark.executor.cores":            "2",
		"spark.executor.instances":        "3",
		"spark.executor.memory":           "500M",
		"spark.flyte.feature1.enabled":    "true",
		"spark.flyteorg.feature2.enabled": "true",
		"spark.flyteorg.feature3.enabled": "true",
		"spark.batchScheduler":            "volcano",
	}

	dummyEnvVars = []*core.KeyValuePair{
		{Key: "Env_Var", Value: "Env_Val"},
	}

	dummyEnvVarsWithSecretRef = []corev1.EnvVar{
		{Name: "Env_Var", Value: "Env_Val"},
		{Name: "SECRET", ValueFrom: &corev1.EnvVarSource{
			SecretKeyRef: &corev1.SecretKeySelector{
				Key: "key",
				LocalObjectReference: corev1.LocalObjectReference{
					Name: "secret-name",
				},
			},
		}},
	}

	testArgs = []string{
		"execute-spark-task",
	}
)

func TestGetApplicationType(t *testing.T) {
	assert.Equal(t, getApplicationType(plugins.SparkApplication_PYTHON), sj.SparkApplicationTypePython)
	assert.Equal(t, getApplicationType(plugins.SparkApplication_R), sj.SparkApplicationTypeR)
	assert.Equal(t, getApplicationType(plugins.SparkApplication_JAVA), sj.SparkApplicationTypeJava)
	assert.Equal(t, getApplicationType(plugins.SparkApplication_SCALA), sj.SparkApplicationTypeScala)
}

func TestGetEventInfo(t *testing.T) {
	assert.NoError(t, setSparkConfig(&Config{
		LogConfig: LogConfig{
			User: logs.LogConfig{
				IsCloudwatchEnabled:   true,
				CloudwatchTemplateURI: "https://console.aws.amazon.com/cloudwatch/home?region=us-east-1#logStream:group=/kubernetes/flyte;prefix=var.log.containers.{{ .podName }};streamFilter=typeLogStreamPrefix",
				IsKubernetesEnabled:   true,
				KubernetesURL:         "k8s.com",
			},
			System: logs.LogConfig{
				IsCloudwatchEnabled:   true,
				CloudwatchTemplateURI: "https://console.aws.amazon.com/cloudwatch/home?region=us-east-1#logStream:group=/kubernetes/flyte;prefix=system_log.var.log.containers.{{ .podName }};streamFilter=typeLogStreamPrefix",
			},
			AllUser: logs.LogConfig{
				IsCloudwatchEnabled:   true,
				CloudwatchTemplateURI: "https://console.aws.amazon.com/cloudwatch/home?region=us-east-1#logStream:group=/kubernetes/flyte;prefix=var.log.containers.{{ .podName }};streamFilter=typeLogStreamPrefix",
			},
			Mixed: logs.LogConfig{
				IsKubernetesEnabled: true,
				KubernetesURL:       "k8s.com",
			},
		},
	}))
	pluginContext := dummySparkPluginContext(dummySparkTaskTemplateContainer("blah-1", dummySparkConf), k8s.PluginState{})
	info, err := getEventInfoForSpark(context.TODO(), pluginContext, dummySparkApplication(sj.ApplicationStateRunning))
	assert.NoError(t, err)
	assert.Len(t, info.Logs, 6)
	assert.Equal(t, "https://spark-ui.flyte", info.CustomInfo.Fields[sparkDriverUI].GetStringValue())
	generatedLinks := make([]string, 0, len(info.Logs))
	for _, l := range info.Logs {
		generatedLinks = append(generatedLinks, l.Uri)
	}

	expectedLinks := []string{
		"k8s.com/#!/log/spark-namespace/spark-pod/pod?namespace=spark-namespace",
		"k8s.com/#!/log/spark-namespace/spark-pod/pod?namespace=spark-namespace",
		"https://console.aws.amazon.com/cloudwatch/home?region=us-east-1#logStream:group=/kubernetes/flyte;prefix=var.log.containers.spark-pod;streamFilter=typeLogStreamPrefix",
		"https://console.aws.amazon.com/cloudwatch/home?region=us-east-1#logStream:group=/kubernetes/flyte;prefix=system_log.var.log.containers.spark-app-name;streamFilter=typeLogStreamPrefix",
		"https://console.aws.amazon.com/cloudwatch/home?region=us-east-1#logStream:group=/kubernetes/flyte;prefix=var.log.containers.spark-app-name;streamFilter=typeLogStreamPrefix",
		"https://spark-ui.flyte",
	}

	assert.Equal(t, expectedLinks, generatedLinks)

	info, err = getEventInfoForSpark(context.TODO(), pluginContext, dummySparkApplication(sj.ApplicationStateSubmitted))
	generatedLinks = make([]string, 0, len(info.Logs))
	for _, l := range info.Logs {
		generatedLinks = append(generatedLinks, l.Uri)
	}
	assert.NoError(t, err)
	assert.Len(t, info.Logs, 5)
	assert.Equal(t, expectedLinks[:5], generatedLinks) // No Spark Driver UI for Submitted state
	assert.True(t, info.Logs[4].ShowWhilePending)      // All User Logs should be shown while pending
	generatedLinks = make([]string, 0, len(info.Logs))
	for _, l := range info.Logs {
		generatedLinks = append(generatedLinks, l.Uri)
	}
	assert.NoError(t, err)
	assert.Len(t, info.Logs, 5)
	assert.Equal(t, expectedLinks[:5], generatedLinks) // No Spark Driver UI for Submitted state
	assert.True(t, info.Logs[4].ShowWhilePending)      // All User Logs should be shown while pending

	assert.NoError(t, setSparkConfig(&Config{
		SparkHistoryServerURL: "spark-history.flyte",
		LogConfig: LogConfig{
			User: logs.LogConfig{
				IsCloudwatchEnabled:   true,
				CloudwatchTemplateURI: "https://console.aws.amazon.com/cloudwatch/home?region=us-east-1#logStream:group=/kubernetes/flyte;prefix=var.log.containers.{{ .podName }};streamFilter=typeLogStreamPrefix",
				IsKubernetesEnabled:   true,
				KubernetesURL:         "k8s.com",
			},
			System: logs.LogConfig{
				IsCloudwatchEnabled:   true,
				CloudwatchTemplateURI: "https://console.aws.amazon.com/cloudwatch/home?region=us-east-1#logStream:group=/kubernetes/flyte;prefix=system_log.var.log.containers.{{ .podName }};streamFilter=typeLogStreamPrefix",
			},
			AllUser: logs.LogConfig{
				IsCloudwatchEnabled:   true,
				CloudwatchTemplateURI: "https://console.aws.amazon.com/cloudwatch/home?region=us-east-1#logStream:group=/kubernetes/flyte;prefix=var.log.containers.{{ .podName }};streamFilter=typeLogStreamPrefix",
			},
		},
	}))

	info, err = getEventInfoForSpark(context.TODO(), pluginContext, dummySparkApplication(sj.ApplicationStateFailed))
	assert.NoError(t, err)
	assert.Len(t, info.Logs, 5)
	assert.Equal(t, "spark-history.flyte/history/app-id", info.CustomInfo.Fields[sparkHistoryUI].GetStringValue())
	generatedLinks = make([]string, 0, len(info.Logs))
	for _, l := range info.Logs {
		generatedLinks = append(generatedLinks, l.Uri)
	}

	expectedLinks = []string{
		"k8s.com/#!/log/spark-namespace/spark-pod/pod?namespace=spark-namespace",
		"https://console.aws.amazon.com/cloudwatch/home?region=us-east-1#logStream:group=/kubernetes/flyte;prefix=var.log.containers.spark-pod;streamFilter=typeLogStreamPrefix",
		"https://console.aws.amazon.com/cloudwatch/home?region=us-east-1#logStream:group=/kubernetes/flyte;prefix=system_log.var.log.containers.spark-app-name;streamFilter=typeLogStreamPrefix",
		"https://console.aws.amazon.com/cloudwatch/home?region=us-east-1#logStream:group=/kubernetes/flyte;prefix=var.log.containers.spark-app-name;streamFilter=typeLogStreamPrefix",
		"spark-history.flyte/history/app-id",
	}

	assert.Equal(t, expectedLinks, generatedLinks)
}

func TestGetTaskPhase(t *testing.T) {
	sparkResourceHandler := sparkResourceHandler{}
	expectedLogCtx := &core.LogContext{
		PrimaryPodName: "spark-pod",
		Pods: []*core.PodLogContext{
			{
				Namespace:            "spark-namespace",
				PodName:              "spark-pod",
				PrimaryContainerName: "spark-kubernetes-driver",
				Containers: []*core.ContainerContext{
					{
						ContainerName: "spark-kubernetes-driver",
					},
				},
			},
			{
				Namespace:            "spark-namespace",
				PodName:              "exec-pod-2",
				PrimaryContainerName: "spark-kubernetes-executor",
				Containers: []*core.ContainerContext{
					{
						ContainerName: "spark-kubernetes-executor",
					},
				},
			},
		},
	}

	ctx := context.TODO()
	pluginCtx := dummySparkPluginContext(dummySparkTaskTemplateContainer("", dummySparkConf), k8s.PluginState{})
	taskPhase, err := sparkResourceHandler.GetTaskPhase(ctx, pluginCtx, dummySparkApplication(sj.ApplicationStateNew))
	assert.NoError(t, err)
	assert.Equal(t, taskPhase.Phase(), pluginsCore.PhaseQueued)
	assert.NotNil(t, taskPhase.Info())
	assert.NotNil(t, taskPhase.Info().LogContext)
	assert.Nil(t, err)

	taskPhase, err = sparkResourceHandler.GetTaskPhase(ctx, pluginCtx, dummySparkApplication(sj.ApplicationStateSubmitted))
	assert.NoError(t, err)
	assert.Equal(t, taskPhase.Phase(), pluginsCore.PhaseInitializing)
	assert.NotNil(t, taskPhase.Info())
	assert.NotNil(t, taskPhase.Info().LogContext)
	assert.Nil(t, err)

	taskPhase, err = sparkResourceHandler.GetTaskPhase(ctx, pluginCtx, dummySparkApplication(sj.ApplicationStateRunning))
	assert.NoError(t, err)
	assert.Equal(t, taskPhase.Phase(), pluginsCore.PhaseRunning)
	assert.NotNil(t, taskPhase.Info())
	assert.Equal(t, expectedLogCtx, taskPhase.Info().LogContext)
	assert.Nil(t, err)

	taskPhase, err = sparkResourceHandler.GetTaskPhase(ctx, pluginCtx, dummySparkApplication(sj.ApplicationStateCompleted))
	assert.NoError(t, err)
	assert.Equal(t, taskPhase.Phase(), pluginsCore.PhaseSuccess)
	assert.NotNil(t, taskPhase.Info())
	assert.Equal(t, expectedLogCtx, taskPhase.Info().LogContext)
	assert.Nil(t, err)

	taskPhase, err = sparkResourceHandler.GetTaskPhase(ctx, pluginCtx, dummySparkApplication(sj.ApplicationStateInvalidating))
	assert.NoError(t, err)
	assert.Equal(t, taskPhase.Phase(), pluginsCore.PhaseRunning)
	assert.NotNil(t, taskPhase.Info())
	assert.Equal(t, expectedLogCtx, taskPhase.Info().LogContext)
	assert.Nil(t, err)

	taskPhase, err = sparkResourceHandler.GetTaskPhase(ctx, pluginCtx, dummySparkApplication(sj.ApplicationStateFailing))
	assert.NoError(t, err)
	assert.Equal(t, taskPhase.Phase(), pluginsCore.PhaseRunning)
	assert.NotNil(t, taskPhase.Info())
	assert.Equal(t, expectedLogCtx, taskPhase.Info().LogContext)
	assert.Nil(t, err)

	taskPhase, err = sparkResourceHandler.GetTaskPhase(ctx, pluginCtx, dummySparkApplication(sj.ApplicationStatePendingRerun))
	assert.NoError(t, err)
	assert.Equal(t, taskPhase.Phase(), pluginsCore.PhaseRunning)
	assert.NotNil(t, taskPhase.Info())
	assert.Equal(t, expectedLogCtx, taskPhase.Info().LogContext)
	assert.Nil(t, err)

	taskPhase, err = sparkResourceHandler.GetTaskPhase(ctx, pluginCtx, dummySparkApplication(sj.ApplicationStateSucceeding))
	assert.NoError(t, err)
	assert.Equal(t, taskPhase.Phase(), pluginsCore.PhaseRunning)
	assert.NotNil(t, taskPhase.Info())
	assert.Equal(t, expectedLogCtx, taskPhase.Info().LogContext)
	assert.Nil(t, err)

	taskPhase, err = sparkResourceHandler.GetTaskPhase(ctx, pluginCtx, dummySparkApplication(sj.ApplicationStateFailedSubmission))
	assert.NoError(t, err)
	assert.Equal(t, taskPhase.Phase(), pluginsCore.PhaseRetryableFailure)
	assert.NotNil(t, taskPhase.Info())
	assert.Equal(t, expectedLogCtx, taskPhase.Info().LogContext)
	assert.Nil(t, err)

	taskPhase, err = sparkResourceHandler.GetTaskPhase(ctx, pluginCtx, dummySparkApplication(sj.ApplicationStateFailed))
	assert.NoError(t, err)
	assert.Equal(t, taskPhase.Phase(), pluginsCore.PhaseRetryableFailure)
	assert.NotNil(t, taskPhase.Info())
	assert.Equal(t, expectedLogCtx, taskPhase.Info().LogContext)
	assert.Nil(t, err)
}

func TestGetTaskPhaseIncreasePhaseVersion(t *testing.T) {
	sparkResourceHandler := sparkResourceHandler{}
	ctx := context.TODO()

	pluginState := k8s.PluginState{
		Phase:        pluginsCore.PhaseInitializing,
		PhaseVersion: pluginsCore.DefaultPhaseVersion,
		Reason:       "task submitted to K8s",
	}

	pluginCtx := dummySparkPluginContext(dummySparkTaskTemplateContainer("", dummySparkConf), pluginState)
	taskPhase, err := sparkResourceHandler.GetTaskPhase(ctx, pluginCtx, dummySparkApplication(sj.ApplicationStateSubmitted))

	assert.NoError(t, err)
	assert.Equal(t, taskPhase.Version(), pluginsCore.DefaultPhaseVersion+1)
}

func dummySparkApplication(state sj.ApplicationStateType) *sj.SparkApplication {

	return &sj.SparkApplication{
		ObjectMeta: v1.ObjectMeta{
			Name:      "spark-app-name",
			Namespace: "spark-namespace",
		},
		Status: sj.SparkApplicationStatus{
			SparkApplicationID: "app-id",
			AppState: sj.ApplicationState{
				State: state,
			},
			DriverInfo: sj.DriverInfo{
				PodName:             "spark-pod",
				WebUIIngressAddress: sparkUIAddress,
			},
			ExecutionAttempts: 1,
			ExecutorState: map[string]sparkOp.ExecutorState{
				"exec-pod-1": sparkOp.ExecutorStatePending,
				"exec-pod-2": sparkOp.ExecutorStateRunning,
			},
		},
	}
}

func dummySparkCustomObj(sparkConf map[string]string) *plugins.SparkJob {
	sparkJob := plugins.SparkJob{}

	sparkJob.MainClass = sparkMainClass
	sparkJob.MainApplicationFile = sparkApplicationFile
	sparkJob.SparkConf = sparkConf
	sparkJob.ApplicationType = plugins.SparkApplication_PYTHON
	return &sparkJob
}

func dummyPodSpec() *corev1.PodSpec {
	return &corev1.PodSpec{
		InitContainers: []corev1.Container{
			{
				Name:  "init",
				Image: testImage,
				Args:  testArgs,
			},
		},
		Containers: []corev1.Container{
			{
				Name:  "primary",
				Image: testImage,
				Args:  testArgs,
				Env:   dummyEnvVarsWithSecretRef,
			},
			{
				Name:  "secondary",
				Image: testImage,
				Args:  testArgs,
				Env:   flytek8s.ToK8sEnvVar(dummyEnvVars),
			},
		},
	}
}

func dummySparkTaskTemplateContainer(id string, sparkConf map[string]string) *core.TaskTemplate {
	sparkJob := dummySparkCustomObj(sparkConf)
	sparkJobJSON, err := utils.MarshalToString(sparkJob)
	if err != nil {
		panic(err)
	}

	structObj := structpb.Struct{}

	err = stdlibUtils.UnmarshalStringToPb(sparkJobJSON, &structObj)
	if err != nil {
		panic(err)
	}

	return &core.TaskTemplate{
		Id:   &core.Identifier{Name: id},
		Type: "container",
		Target: &core.TaskTemplate_Container{
			Container: &core.Container{
				Image: testImage,
				Args:  testArgs,
				Env:   dummyEnvVars,
			},
		},
		Custom: &structObj,
	}
}

func dummySparkTaskTemplatePod(id string, sparkConf map[string]string, podSpec *corev1.PodSpec) *core.TaskTemplate {
	sparkJob := dummySparkCustomObj(sparkConf)
	sparkJobJSON, err := utils.MarshalToString(sparkJob)
	if err != nil {
		panic(err)
	}

	structObj := structpb.Struct{}

	err = stdlibUtils.UnmarshalStringToPb(sparkJobJSON, &structObj)
	if err != nil {
		panic(err)
	}

	podSpecPb, err := utils.MarshalObjToStruct(podSpec)
	if err != nil {
		panic(err)
	}

	return &core.TaskTemplate{
		Id:   &core.Identifier{Name: id},
		Type: "k8s_pod",
		Target: &core.TaskTemplate_K8SPod{
			K8SPod: &core.K8SPod{
				PodSpec: podSpecPb,
			},
		},
		Config: map[string]string{
			flytek8s.PrimaryContainerKey: "primary",
		},
		Custom: &structObj,
	}
}

func dummySparkTaskContext(taskTemplate *core.TaskTemplate, interruptible bool) pluginsCore.TaskExecutionContext {
	return dummySparkTaskContextWithLabels(taskTemplate, interruptible, map[string]string{"label-1": "val1"})
}

func dummySparkTaskContextWithLabels(taskTemplate *core.TaskTemplate, interruptible bool, labels map[string]string) pluginsCore.TaskExecutionContext {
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
	tID.EXPECT().GetGeneratedName().Return("some-acceptable-name")
	tID.EXPECT().GetUniqueNodeID().Return("an-unique-id")

	overrides := &mocks.TaskOverrides{}
	overrides.EXPECT().GetResources().Return(&corev1.ResourceRequirements{})
	// No support for GPUs, and consequently, ExtendedResources on Spark plugin.
	overrides.EXPECT().GetExtendedResources().Return(nil)
	overrides.EXPECT().GetPodTemplate().Return(nil)
	overrides.EXPECT().GetContainerImage().Return("")

	taskExecutionMetadata := &mocks.TaskExecutionMetadata{}
	taskExecutionMetadata.EXPECT().GetTaskExecutionID().Return(tID)
	taskExecutionMetadata.EXPECT().GetNamespace().Return("test-namespace")
	taskExecutionMetadata.EXPECT().GetAnnotations().Return(map[string]string{"annotation-1": "val1"})
	taskExecutionMetadata.EXPECT().GetLabels().Return(labels)
	taskExecutionMetadata.EXPECT().GetOwnerReference().Return(v1.OwnerReference{
		Kind: "node",
		Name: "blah",
	})
	taskExecutionMetadata.EXPECT().GetSecurityContext().Return(&core.SecurityContext{
		RunAs: &core.Identity{K8SServiceAccount: "new-val"},
	})
	taskExecutionMetadata.EXPECT().IsInterruptible().Return(interruptible)
	taskExecutionMetadata.EXPECT().GetMaxAttempts().Return(uint32(1))
	taskExecutionMetadata.EXPECT().GetEnvironmentVariables().Return(nil)
	taskExecutionMetadata.EXPECT().GetPlatformResources().Return(nil)
	taskExecutionMetadata.EXPECT().GetOverrides().Return(overrides)
	taskExecutionMetadata.EXPECT().GetK8sServiceAccount().Return("new-val")
	taskExecutionMetadata.EXPECT().GetConsoleURL().Return("")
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

func dummySparkPluginContext(taskTemplate *core.TaskTemplate, pluginState k8s.PluginState) k8s.PluginContext {
	return dummySparkPluginContextWithPods(taskTemplate, pluginState)
}

func dummySparkPluginContextWithPods(taskTemplate *core.TaskTemplate, pluginState k8s.PluginState, pods ...client.Object) k8s.PluginContext {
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
	tID.EXPECT().GetGeneratedName().Return("some-acceptable-name")
	tID.EXPECT().GetUniqueNodeID().Return("an-unique-id")

	overrides := &mocks.TaskOverrides{}
	overrides.EXPECT().GetResources().Return(&corev1.ResourceRequirements{})
	// No support for GPUs, and consequently, ExtendedResources on Spark plugin.
	overrides.EXPECT().GetExtendedResources().Return(nil)
	overrides.EXPECT().GetContainerImage().Return("")

	taskExecutionMetadata := &mocks.TaskExecutionMetadata{}
	taskExecutionMetadata.EXPECT().GetTaskExecutionID().Return(tID)
	taskExecutionMetadata.EXPECT().GetNamespace().Return("test-namespace")
	taskExecutionMetadata.EXPECT().GetAnnotations().Return(map[string]string{"annotation-1": "val1"})
	taskExecutionMetadata.EXPECT().GetLabels().Return(map[string]string{"label-1": "val1"})
	taskExecutionMetadata.EXPECT().GetOwnerReference().Return(v1.OwnerReference{
		Kind: "node",
		Name: "blah",
	})
	taskExecutionMetadata.EXPECT().GetSecurityContext().Return(&core.SecurityContext{
		RunAs: &core.Identity{K8SServiceAccount: "new-val"},
	})
	taskExecutionMetadata.EXPECT().IsInterruptible().Return(false)
	taskExecutionMetadata.EXPECT().GetMaxAttempts().Return(uint32(1))
	taskExecutionMetadata.EXPECT().GetEnvironmentVariables().Return(nil)
	taskExecutionMetadata.EXPECT().GetPlatformResources().Return(nil)
	taskExecutionMetadata.EXPECT().GetOverrides().Return(overrides)
	taskExecutionMetadata.EXPECT().GetK8sServiceAccount().Return("new-val")
	taskExecutionMetadata.EXPECT().GetConsoleURL().Return("")
	pCtx.EXPECT().TaskExecutionMetadata().Return(taskExecutionMetadata)

	pluginStateReaderMock := mocks.PluginStateReader{}
	pluginStateReaderMock.EXPECT().Get(mock.AnythingOfType(reflect.TypeOf(&pluginState).String())).RunAndReturn(
		func(v interface{}) (uint8, error) {
			*(v.(*k8s.PluginState)) = pluginState
			return 0, nil
		})

	// Add K8sReader mock for pods
	objs := make([]client.Object, len(pods))
	copy(objs, pods)
	reader := fake.NewClientBuilder().WithObjects(objs...).Build()
	pCtx.EXPECT().K8sReader().Return(reader)

	pCtx.EXPECT().PluginStateReader().Return(&pluginStateReaderMock)
	return pCtx
}

func defaultPluginConfig() *config.K8sPluginConfig {
	// Set Interruptible Config
	runAsUser := int64(1000)
	dnsOptVal1 := "1"
	dnsOptVal2 := "1"
	dnsOptVal3 := "3"

	// Set scheduler
	schedulerName := "custom-scheduler"

	// Node selectors
	defaultNodeSelector := map[string]string{
		"x/default": "true",
	}
	interruptibleNodeSelector := map[string]string{
		"x/interruptible": "true",
	}

	defaultPodHostNetwork := true

	// Default env vars passed explicitly and default env vars derived from environment
	defaultEnvVars := make(map[string]string)
	defaultEnvVars["foo"] = "bar"

	defaultEnvVarsFromEnv := make(map[string]string)
	targetKeyFromEnv := "TEST_VAR_FROM_ENV_KEY"
	targetValueFromEnv := "TEST_VAR_FROM_ENV_VALUE"
	os.Setenv(targetKeyFromEnv, targetValueFromEnv)
	defer os.Unsetenv(targetKeyFromEnv)
	defaultEnvVarsFromEnv["fooEnv"] = targetKeyFromEnv

	// Default affinity/anti-affinity
	defaultAffinity := &corev1.Affinity{
		NodeAffinity: &corev1.NodeAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
				NodeSelectorTerms: []corev1.NodeSelectorTerm{
					{
						MatchExpressions: []corev1.NodeSelectorRequirement{
							{
								Key:      "x/default",
								Operator: corev1.NodeSelectorOpIn,
								Values:   []string{"true"},
							},
						},
					},
				},
			},
		},
	}

	// Interruptible/non-interruptible nodeselector requirement
	interruptibleNodeSelectorRequirement := &corev1.NodeSelectorRequirement{
		Key:      "x/interruptible",
		Operator: corev1.NodeSelectorOpIn,
		Values:   []string{"true"},
	}

	nonInterruptibleNodeSelectorRequirement := &corev1.NodeSelectorRequirement{
		Key:      "x/non-interruptible",
		Operator: corev1.NodeSelectorOpIn,
		Values:   []string{"true"},
	}

	config := &config.K8sPluginConfig{
		DefaultAffinity: defaultAffinity,
		DefaultPodSecurityContext: &corev1.PodSecurityContext{
			RunAsUser: &runAsUser,
		},
		DefaultPodDNSConfig: &corev1.PodDNSConfig{
			Nameservers: []string{"8.8.8.8", "8.8.4.4"},
			Options: []corev1.PodDNSConfigOption{
				{
					Name:  "ndots",
					Value: &dnsOptVal1,
				},
				{
					Name: "single-request-reopen",
				},
				{
					Name:  "timeout",
					Value: &dnsOptVal2,
				},
				{
					Name:  "attempts",
					Value: &dnsOptVal3,
				},
			},
			Searches: []string{"ns1.svc.cluster-domain.example", "my.dns.search.suffix"},
		},
		DefaultTolerations: []corev1.Toleration{
			{
				Key:      "x/flyte",
				Value:    "default",
				Operator: "Equal",
				Effect:   "NoSchedule",
			},
		},
		DefaultNodeSelector:       defaultNodeSelector,
		InterruptibleNodeSelector: interruptibleNodeSelector,
		InterruptibleTolerations: []corev1.Toleration{
			{
				Key:      "x/flyte",
				Value:    "interruptible",
				Operator: "Equal",
				Effect:   "NoSchedule",
			},
		},
		InterruptibleNodeSelectorRequirement:    interruptibleNodeSelectorRequirement,
		NonInterruptibleNodeSelectorRequirement: nonInterruptibleNodeSelectorRequirement,
		SchedulerName:                           schedulerName,
		EnableHostNetworkingPod:                 &defaultPodHostNetwork,
		DefaultEnvVars:                          defaultEnvVars,
		DefaultEnvVarsFromEnv:                   defaultEnvVarsFromEnv,
	}
	return config
}

func findEnvVarByName(envVars []corev1.EnvVar, name string) *corev1.EnvVar {
	for _, envVar := range envVars {
		if envVar.Name == name {
			return &envVar
		}
	}
	return nil
}

func TestBuildResourceContainer(t *testing.T) {
	sparkResourceHandler := sparkResourceHandler{}

	// Case1: Valid Spark Task-Template
	taskTemplate := dummySparkTaskTemplateContainer("blah-1", dummySparkConf)

	// Set spark custom feature config.
	assert.NoError(t, setSparkConfig(&Config{
		EnablePodTemplate: true,
		Features: []Feature{
			{
				Name:        "feature1",
				SparkConfig: map[string]string{"spark.hadoop.feature1": "true"},
			},
			{
				Name:        "feature2",
				SparkConfig: map[string]string{"spark.hadoop.feature2": "true"},
			},
		},
	}))

	defaultConfig := defaultPluginConfig()
	assert.NoError(t, config.SetK8sPluginConfig(defaultConfig))
	resource, err := sparkResourceHandler.BuildResource(context.TODO(), dummySparkTaskContext(taskTemplate, true))
	assert.Nil(t, err)

	assert.NotNil(t, resource)
	sparkApp, ok := resource.(*sj.SparkApplication)
	assert.True(t, ok)
	assert.Equal(t, sparkMainClass, *sparkApp.Spec.MainClass)
	assert.Equal(t, sparkApplicationFile, *sparkApp.Spec.MainApplicationFile)
	assert.Equal(t, sj.SparkApplicationTypePython, sparkApp.Spec.Type)
	assert.Equal(t, testArgs, sparkApp.Spec.Arguments)
	assert.Equal(t, testImage, *sparkApp.Spec.Image)
	assert.NotNil(t, sparkApp.Spec.Driver.PodSecurityContext)
	assert.Equal(t, *sparkApp.Spec.Driver.PodSecurityContext.RunAsUser, *defaultConfig.DefaultPodSecurityContext.RunAsUser)
	assert.NotNil(t, sparkApp.Spec.Driver.DNSConfig)
	assert.Equal(t, []string{"8.8.8.8", "8.8.4.4"}, sparkApp.Spec.Driver.DNSConfig.Nameservers)
	assert.ElementsMatch(t, defaultConfig.DefaultPodDNSConfig.Options, sparkApp.Spec.Driver.DNSConfig.Options)
	assert.Equal(t, []string{"ns1.svc.cluster-domain.example", "my.dns.search.suffix"}, sparkApp.Spec.Driver.DNSConfig.Searches)
	assert.NotNil(t, sparkApp.Spec.Executor.PodSecurityContext)
	assert.Equal(t, *sparkApp.Spec.Executor.PodSecurityContext.RunAsUser, *defaultConfig.DefaultPodSecurityContext.RunAsUser)
	assert.NotNil(t, sparkApp.Spec.Executor.DNSConfig)
	assert.NotNil(t, sparkApp.Spec.Executor.DNSConfig)
	assert.ElementsMatch(t, defaultConfig.DefaultPodDNSConfig.Options, sparkApp.Spec.Executor.DNSConfig.Options)
	assert.Equal(t, []string{"ns1.svc.cluster-domain.example", "my.dns.search.suffix"}, sparkApp.Spec.Executor.DNSConfig.Searches)

	//Validate Driver/Executor Spec.
	driverCores, _ := strconv.ParseInt(dummySparkConf["spark.driver.cores"], 10, 32)
	execCores, _ := strconv.ParseInt(dummySparkConf["spark.executor.cores"], 10, 32)
	execInstances, _ := strconv.ParseInt(dummySparkConf["spark.executor.instances"], 10, 32)

	assert.Equal(t, "new-val", *sparkApp.Spec.Executor.ServiceAccount)
	assert.Equal(t, int32(driverCores), *sparkApp.Spec.Driver.Cores)
	assert.Equal(t, int32(execCores), *sparkApp.Spec.Executor.Cores)
	assert.Equal(t, int32(execInstances), *sparkApp.Spec.Executor.Instances)
	assert.Equal(t, dummySparkConf["spark.driver.memory"], *sparkApp.Spec.Driver.Memory)
	assert.Equal(t, dummySparkConf["spark.executor.memory"], *sparkApp.Spec.Executor.Memory)
	assert.Equal(t, dummySparkConf["spark.batchScheduler"], *sparkApp.Spec.BatchScheduler)
	assert.Equal(t, defaultConfig.SchedulerName, *sparkApp.Spec.Executor.SchedulerName)
	assert.Equal(t, defaultConfig.SchedulerName, *sparkApp.Spec.Driver.SchedulerName)
	assert.Equal(t, *defaultConfig.EnableHostNetworkingPod, *sparkApp.Spec.Executor.HostNetwork)
	assert.Equal(t, *defaultConfig.EnableHostNetworkingPod, *sparkApp.Spec.Driver.HostNetwork)

	// Validate
	// * Default tolerations set for both Driver and Executor.
	// * Interruptible tolerations and node selector set for Executor but not Driver.
	// * Default node selector set for both Driver and Executor.
	// * Interruptible node selector requirements set for Executor Affinity, non-interruptiblefir Driver Affinity.
	assert.Equal(t, 1, len(sparkApp.Spec.Driver.Tolerations))
	assert.Equal(t, 1, len(sparkApp.Spec.Driver.NodeSelector))
	assert.Equal(t, defaultConfig.DefaultNodeSelector, sparkApp.Spec.Driver.NodeSelector)
	tolDriverDefault := sparkApp.Spec.Driver.Tolerations[0]
	assert.Equal(t, tolDriverDefault.Key, "x/flyte")
	assert.Equal(t, tolDriverDefault.Value, "default")
	assert.Equal(t, tolDriverDefault.Operator, corev1.TolerationOperator("Equal"))
	assert.Equal(t, tolDriverDefault.Effect, corev1.TaintEffect("NoSchedule"))

	assert.Equal(t, 2, len(sparkApp.Spec.Executor.Tolerations))
	assert.Equal(t, 2, len(sparkApp.Spec.Executor.NodeSelector))
	assert.Equal(t, map[string]string{
		"x/default":       "true",
		"x/interruptible": "true",
	}, sparkApp.Spec.Executor.NodeSelector)

	tolExecInterrupt := sparkApp.Spec.Executor.Tolerations[0]
	assert.Equal(t, tolExecInterrupt.Key, "x/flyte")
	assert.Equal(t, tolExecInterrupt.Value, "interruptible")
	assert.Equal(t, tolExecInterrupt.Operator, corev1.TolerationOperator("Equal"))
	assert.Equal(t, tolExecInterrupt.Effect, corev1.TaintEffect("NoSchedule"))

	tolExecDefault := sparkApp.Spec.Executor.Tolerations[1]
	assert.Equal(t, tolExecDefault.Key, "x/flyte")
	assert.Equal(t, tolExecDefault.Value, "default")
	assert.Equal(t, tolExecDefault.Operator, corev1.TolerationOperator("Equal"))
	assert.Equal(t, tolExecDefault.Effect, corev1.TaintEffect("NoSchedule"))

	for confKey, confVal := range dummySparkConf {
		exists := false

		if featureRegex.MatchString(confKey) && confKey != "spark.flyteorg.feature3.enabled" {
			match := featureRegex.FindAllStringSubmatch(confKey, -1)
			feature := match[0][len(match[0])-1]
			assert.True(t, feature == "feature1" || feature == "feature2")
			for k, v := range sparkApp.Spec.SparkConf {
				key := "spark.hadoop." + feature
				if k == key {
					assert.Equal(t, v, "true")
					exists = true
				}
			}
		} else {
			for k, v := range sparkApp.Spec.SparkConf {

				if k == confKey {
					assert.Equal(t, v, confVal)
					exists = true
				}
			}
		}
		assert.True(t, exists)
	}

	assert.Equal(t, dummySparkConf["spark.driver.cores"], sparkApp.Spec.SparkConf["spark.kubernetes.driver.limit.cores"])
	assert.Equal(t, dummySparkConf["spark.executor.cores"], sparkApp.Spec.SparkConf["spark.kubernetes.executor.limit.cores"])
	assert.Greater(t, len(sparkApp.Spec.SparkConf["spark.kubernetes.driverEnv.FLYTE_START_TIME"]), 1)
	assert.Equal(t, dummySparkConf["spark.flyteorg.feature3.enabled"], sparkApp.Spec.SparkConf["spark.flyteorg.feature3.enabled"])

	assert.Equal(t, len(findEnvVarByName(sparkApp.Spec.Driver.Env, "FLYTE_MAX_ATTEMPTS").Value), 1)
	assert.Equal(t, defaultConfig.DefaultEnvVars["foo"], findEnvVarByName(sparkApp.Spec.Driver.Env, "foo").Value)
	assert.Equal(t, defaultConfig.DefaultEnvVars["foo"], findEnvVarByName(sparkApp.Spec.Executor.Env, "foo").Value)
	assert.Equal(t, defaultConfig.DefaultEnvVars["fooEnv"], findEnvVarByName(sparkApp.Spec.Driver.Env, "fooEnv").Value)
	assert.Equal(t, defaultConfig.DefaultEnvVars["fooEnv"], findEnvVarByName(sparkApp.Spec.Executor.Env, "fooEnv").Value)

	assert.Equal(t, &corev1.NodeAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
			NodeSelectorTerms: []corev1.NodeSelectorTerm{
				{
					MatchExpressions: []corev1.NodeSelectorRequirement{
						defaultConfig.DefaultAffinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms[0].MatchExpressions[0],
						*defaultConfig.NonInterruptibleNodeSelectorRequirement,
					},
				},
			},
		},
	}, sparkApp.Spec.Driver.Affinity.NodeAffinity)

	assert.Equal(t, &corev1.NodeAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
			NodeSelectorTerms: []corev1.NodeSelectorTerm{
				{
					MatchExpressions: []corev1.NodeSelectorRequirement{
						defaultConfig.DefaultAffinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms[0].MatchExpressions[0],
						*defaultConfig.InterruptibleNodeSelectorRequirement,
					},
				},
			},
		},
	}, sparkApp.Spec.Executor.Affinity.NodeAffinity)

	// Case 2: Driver/Executor request cores set.
	dummyConfWithRequest := make(map[string]string)

	for k, v := range dummySparkConf {
		dummyConfWithRequest[k] = v
	}

	dummyConfWithRequest["spark.kubernetes.driver.request.cores"] = "3"
	dummyConfWithRequest["spark.kubernetes.executor.request.cores"] = "4"

	taskTemplate = dummySparkTaskTemplateContainer("blah-1", dummyConfWithRequest)
	resource, err = sparkResourceHandler.BuildResource(context.TODO(), dummySparkTaskContext(taskTemplate, false))
	assert.Nil(t, err)
	assert.NotNil(t, resource)
	sparkApp, ok = resource.(*sj.SparkApplication)
	assert.True(t, ok)

	assert.Equal(t, dummyConfWithRequest["spark.kubernetes.driver.request.cores"], sparkApp.Spec.SparkConf["spark.kubernetes.driver.limit.cores"])
	assert.Equal(t, dummyConfWithRequest["spark.kubernetes.executor.request.cores"], sparkApp.Spec.SparkConf["spark.kubernetes.executor.limit.cores"])

	// Case 3: Interruptible False
	resource, err = sparkResourceHandler.BuildResource(context.TODO(), dummySparkTaskContext(taskTemplate, false))
	assert.Nil(t, err)
	assert.NotNil(t, resource)
	sparkApp, ok = resource.(*sj.SparkApplication)
	assert.True(t, ok)

	// Validate Interruptible Toleration and NodeSelector not set  for both Driver and Executors.
	// Validate that the default Toleration and NodeSelector are set for both Driver and Executors.
	assert.Equal(t, 1, len(sparkApp.Spec.Driver.Tolerations))
	assert.Equal(t, 1, len(sparkApp.Spec.Driver.NodeSelector))
	assert.Equal(t, defaultConfig.DefaultNodeSelector, sparkApp.Spec.Driver.NodeSelector)
	assert.Equal(t, 1, len(sparkApp.Spec.Executor.Tolerations))
	assert.Equal(t, 1, len(sparkApp.Spec.Executor.NodeSelector))
	assert.Equal(t, defaultConfig.DefaultNodeSelector, sparkApp.Spec.Executor.NodeSelector)
	assert.Equal(t, sparkApp.Spec.Executor.Tolerations[0].Key, "x/flyte")
	assert.Equal(t, sparkApp.Spec.Executor.Tolerations[0].Value, "default")
	assert.Equal(t, sparkApp.Spec.Driver.Tolerations[0].Key, "x/flyte")
	assert.Equal(t, sparkApp.Spec.Driver.Tolerations[0].Value, "default")

	// Validate correct affinity and nodeselector requirements are set for both Driver and Executors.
	assert.Equal(t, &corev1.NodeAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
			NodeSelectorTerms: []corev1.NodeSelectorTerm{
				{
					MatchExpressions: []corev1.NodeSelectorRequirement{
						defaultConfig.DefaultAffinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms[0].MatchExpressions[0],
						*defaultConfig.NonInterruptibleNodeSelectorRequirement,
					},
				},
			},
		},
	}, sparkApp.Spec.Driver.Affinity.NodeAffinity)

	assert.Equal(t, &corev1.NodeAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
			NodeSelectorTerms: []corev1.NodeSelectorTerm{
				{
					MatchExpressions: []corev1.NodeSelectorRequirement{
						defaultConfig.DefaultAffinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms[0].MatchExpressions[0],
						*defaultConfig.NonInterruptibleNodeSelectorRequirement,
					},
				},
			},
		},
	}, sparkApp.Spec.Executor.Affinity.NodeAffinity)

	// Case 4: Invalid Spark Task-Template
	taskTemplate.Custom = nil
	resource, err = sparkResourceHandler.BuildResource(context.TODO(), dummySparkTaskContext(taskTemplate, false))
	assert.NotNil(t, err)
	assert.Nil(t, resource)
}

func TestBuildResourcePodTemplate(t *testing.T) {
	defaultConfig := defaultPluginConfig()
	assert.NoError(t, config.SetK8sPluginConfig(defaultConfig))
	extraToleration := corev1.Toleration{
		Key:      "x/flyte",
		Value:    "extra",
		Operator: "Equal",
	}
	podSpec := dummyPodSpec()
	podSpec.Tolerations = append(podSpec.Tolerations, extraToleration)
	podSpec.NodeSelector = map[string]string{"x/custom": "foo"}
	taskTemplate := dummySparkTaskTemplatePod("blah-1", dummySparkConf, podSpec)
	taskTemplate.GetK8SPod().Metadata = &core.K8SObjectMetadata{
		Annotations: map[string]string{"annotation-2": "val2"},
		Labels:      map[string]string{"label-2": "val2"},
	}
	sparkResourceHandler := sparkResourceHandler{}

	taskCtx := dummySparkTaskContext(taskTemplate, true)
	resource, err := sparkResourceHandler.BuildResource(context.TODO(), taskCtx)

	assert.Nil(t, err)
	assert.NotNil(t, resource)
	sparkApp, ok := resource.(*sj.SparkApplication)
	assert.True(t, ok)

	// Application
	assert.Equal(t, v1.TypeMeta{
		Kind:       KindSparkApplication,
		APIVersion: sparkOp.SchemeGroupVersion.String(),
	}, sparkApp.TypeMeta)

	// Application spec
	assert.Equal(t, flytek8s.GetServiceAccountNameFromTaskExecutionMetadata(taskCtx.TaskExecutionMetadata()), *sparkApp.Spec.Executor.ServiceAccount)
	assert.Equal(t, sparkOp.SparkApplicationTypePython, sparkApp.Spec.Type)
	assert.Equal(t, testImage, *sparkApp.Spec.Image)
	assert.Equal(t, testArgs, sparkApp.Spec.Arguments)
	assert.Equal(t, sparkOp.RestartPolicy{
		Type:                       sparkOp.RestartPolicyOnFailure,
		OnSubmissionFailureRetries: intPtr(int32(14)),
	}, sparkApp.Spec.RestartPolicy)
	assert.Equal(t, sparkMainClass, *sparkApp.Spec.MainClass)
	assert.Equal(t, sparkApplicationFile, *sparkApp.Spec.MainApplicationFile)

	// Driver
	assert.Equal(t, utils.UnionMaps(defaultConfig.DefaultAnnotations, map[string]string{"annotation-1": "val1", "annotation-2": "val2"}), sparkApp.Spec.Driver.Annotations)
	assert.Equal(t, utils.UnionMaps(defaultConfig.DefaultLabels, map[string]string{"label-1": "val1", "label-2": "val2"}), sparkApp.Spec.Driver.Labels)
	assert.Nil(t, sparkApp.Spec.Driver.PriorityClassName)
	assert.Equal(t, len(findEnvVarByName(sparkApp.Spec.Driver.Env, "FLYTE_MAX_ATTEMPTS").Value), 1)
	assert.Equal(t, defaultConfig.DefaultEnvVars["foo"], findEnvVarByName(sparkApp.Spec.Driver.Env, "foo").Value)
	assert.Equal(t, defaultConfig.DefaultEnvVars["fooEnv"], findEnvVarByName(sparkApp.Spec.Driver.Env, "fooEnv").Value)
	assert.Equal(t, findEnvVarByName(dummyEnvVarsWithSecretRef, "SECRET"), findEnvVarByName(sparkApp.Spec.Driver.Env, "SECRET"))
	assert.Equal(t, 10, len(sparkApp.Spec.Driver.Env))
	assert.Equal(t, testImage, *sparkApp.Spec.Driver.Image)
	assert.Equal(t, flytek8s.GetServiceAccountNameFromTaskExecutionMetadata(taskCtx.TaskExecutionMetadata()), *sparkApp.Spec.Driver.ServiceAccount)
	assert.Equal(t, defaultConfig.DefaultPodSecurityContext, sparkApp.Spec.Driver.PodSecurityContext)
	assert.Equal(t, defaultConfig.DefaultPodDNSConfig, sparkApp.Spec.Driver.DNSConfig)
	assert.Equal(t, defaultConfig.EnableHostNetworkingPod, sparkApp.Spec.Driver.HostNetwork)
	assert.Equal(t, defaultConfig.SchedulerName, *sparkApp.Spec.Driver.SchedulerName)
	assert.Equal(t, []corev1.Toleration{
		defaultConfig.DefaultTolerations[0],
		extraToleration,
	}, sparkApp.Spec.Driver.Tolerations)
	assert.Equal(t, map[string]string{
		"x/default": "true",
		"x/custom":  "foo",
	}, sparkApp.Spec.Driver.NodeSelector)
	assert.Equal(t, &corev1.NodeAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
			NodeSelectorTerms: []corev1.NodeSelectorTerm{
				{
					MatchExpressions: []corev1.NodeSelectorRequirement{
						defaultConfig.DefaultAffinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms[0].MatchExpressions[0],
						*defaultConfig.NonInterruptibleNodeSelectorRequirement,
					},
				},
			},
		},
	}, sparkApp.Spec.Driver.Affinity.NodeAffinity)
	cores, _ := strconv.ParseInt(dummySparkConf["spark.driver.cores"], 10, 32)
	assert.Equal(t, intPtr(int32(cores)), sparkApp.Spec.Driver.Cores)
	assert.Equal(t, dummySparkConf["spark.driver.memory"], *sparkApp.Spec.Driver.Memory)

	// Executor
	assert.Equal(t, utils.UnionMaps(defaultConfig.DefaultAnnotations, map[string]string{"annotation-1": "val1", "annotation-2": "val2"}), sparkApp.Spec.Executor.Annotations)
	assert.Equal(t, utils.UnionMaps(defaultConfig.DefaultLabels, map[string]string{"label-1": "val1", "label-2": "val2"}), sparkApp.Spec.Executor.Labels)
	assert.Nil(t, sparkApp.Spec.Executor.PriorityClassName)
	assert.Equal(t, defaultConfig.DefaultEnvVars["foo"], findEnvVarByName(sparkApp.Spec.Executor.Env, "foo").Value)
	assert.Equal(t, defaultConfig.DefaultEnvVars["fooEnv"], findEnvVarByName(sparkApp.Spec.Executor.Env, "fooEnv").Value)
	assert.Equal(t, findEnvVarByName(dummyEnvVarsWithSecretRef, "SECRET"), findEnvVarByName(sparkApp.Spec.Executor.Env, "SECRET"))
	assert.Equal(t, 10, len(sparkApp.Spec.Executor.Env))
	assert.Equal(t, testImage, *sparkApp.Spec.Executor.Image)
	assert.Equal(t, defaultConfig.DefaultPodSecurityContext, sparkApp.Spec.Executor.PodSecurityContext)
	assert.Equal(t, defaultConfig.DefaultPodDNSConfig, sparkApp.Spec.Executor.DNSConfig)
	assert.Equal(t, defaultConfig.EnableHostNetworkingPod, sparkApp.Spec.Executor.HostNetwork)
	assert.Equal(t, defaultConfig.SchedulerName, *sparkApp.Spec.Executor.SchedulerName)
	assert.ElementsMatch(t, []corev1.Toleration{
		defaultConfig.DefaultTolerations[0],
		extraToleration,
		defaultConfig.InterruptibleTolerations[0],
	}, sparkApp.Spec.Executor.Tolerations)
	assert.Equal(t, map[string]string{
		"x/default":       "true",
		"x/custom":        "foo",
		"x/interruptible": "true",
	}, sparkApp.Spec.Executor.NodeSelector)
	assert.Equal(t, &corev1.NodeAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
			NodeSelectorTerms: []corev1.NodeSelectorTerm{
				{
					MatchExpressions: []corev1.NodeSelectorRequirement{
						defaultConfig.DefaultAffinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms[0].MatchExpressions[0],
						*defaultConfig.InterruptibleNodeSelectorRequirement,
					},
				},
			},
		},
	}, sparkApp.Spec.Executor.Affinity.NodeAffinity)
	cores, _ = strconv.ParseInt(dummySparkConf["spark.executor.cores"], 10, 32)
	instances, _ := strconv.ParseInt(dummySparkConf["spark.executor.instances"], 10, 32)
	assert.Equal(t, intPtr(int32(instances)), sparkApp.Spec.Executor.Instances)
	assert.Equal(t, intPtr(int32(cores)), sparkApp.Spec.Executor.Cores)
	assert.Equal(t, dummySparkConf["spark.executor.memory"], *sparkApp.Spec.Executor.Memory)
}

// TestBuildResourceDefaultPodTemplateMetadata checks that the labels, annotations and priority
// class from the default pod template and the task's executor pod reach the explicit
// SparkPodSpec fields, with or without the pod template pass-through.
func TestBuildResourceDefaultPodTemplateMetadata(t *testing.T) {
	require.NoError(t, setSparkConfig(&Config{EnablePodTemplate: true}))
	k8sConfig := defaultPluginConfig()
	k8sConfig.DefaultPodTemplateName = "spark-default"
	require.NoError(t, config.SetK8sPluginConfig(k8sConfig))

	podTemplate := &corev1.PodTemplate{
		ObjectMeta: v1.ObjectMeta{Name: "spark-default", Namespace: "test-namespace"},
		Template: corev1.PodTemplateSpec{
			ObjectMeta: v1.ObjectMeta{
				Labels:      map[string]string{"azure.workload.identity/use": "true"},
				Annotations: map[string]string{"template-annotation": "val"},
			},
			Spec: corev1.PodSpec{PriorityClassName: "platform-default"},
		},
	}
	flytek8s.DefaultPodTemplateStore.Store(podTemplate)
	t.Cleanup(func() { flytek8s.DefaultPodTemplateStore.Delete(podTemplate) })

	executorPodSpecPb, err := utils.MarshalObjToStruct(&corev1.PodSpec{
		PriorityClassName: "user-executor",
		Containers:        []corev1.Container{{Name: "primary"}},
	})
	require.NoError(t, err)
	sparkJob := dummySparkCustomObj(dummySparkConf)
	sparkJob.ExecutorPod = &core.K8SPod{
		Metadata:             &core.K8SObjectMetadata{Labels: map[string]string{"executor-label": "val"}},
		PodSpec:              executorPodSpecPb,
		PrimaryContainerName: "primary",
	}
	sparkJobJSON, err := utils.MarshalToString(sparkJob)
	require.NoError(t, err)
	structObj := structpb.Struct{}
	require.NoError(t, stdlibUtils.UnmarshalStringToPb(sparkJobJSON, &structObj))
	taskTemplate := &core.TaskTemplate{
		Id:     &core.Identifier{Name: "spark-default-pod-template"},
		Type:   "container",
		Target: &core.TaskTemplate_Container{Container: &core.Container{Image: testImage, Args: testArgs, Env: dummyEnvVars}},
		Custom: &structObj,
	}

	expectedLabels := utils.UnionMaps(k8sConfig.DefaultLabels, map[string]string{"azure.workload.identity/use": "true", "label-1": "val1"})
	expectedAnnotations := utils.UnionMaps(k8sConfig.DefaultAnnotations, map[string]string{"template-annotation": "val", "annotation-1": "val1"})

	defer setPodTemplateSupportedForTest(true)
	for _, templateSupported := range []bool{true, false} {
		setPodTemplateSupportedForTest(templateSupported)
		res, err := sparkResourceHandler{}.BuildResource(context.TODO(), dummySparkTaskContext(taskTemplate, false))
		require.NoError(t, err)
		sparkApp := res.(*sj.SparkApplication)

		assert.Equal(t, expectedLabels, sparkApp.Spec.Driver.Labels)
		assert.Equal(t, expectedAnnotations, sparkApp.Spec.Driver.Annotations)
		assert.Equal(t, strPtr("platform-default"), sparkApp.Spec.Driver.PriorityClassName)

		assert.Equal(t, utils.UnionMaps(expectedLabels, map[string]string{"executor-label": "val"}), sparkApp.Spec.Executor.Labels)
		assert.Equal(t, expectedAnnotations, sparkApp.Spec.Executor.Annotations)
		assert.Equal(t, strPtr("user-executor"), sparkApp.Spec.Executor.PriorityClassName)
	}
}

// TestBuildResourcePreservedLabelsNotOverridable verifies that a custom driver/executor pod
// label can't take the pods out of the executor's pod cache or overwrite the identity they
// are looked up and attributed by, while other custom labels still apply.
func TestBuildResourcePreservedLabelsNotOverridable(t *testing.T) {
	require.NoError(t, config.SetK8sPluginConfig(defaultPluginConfig()))

	executionLabels := map[string]string{
		"label-1":                "val1",
		flytek8s.ManagedLabelKey: flytek8s.ManagedLabelValue,
		flytek8s.RunLabel:        "run-1",
		flytek8s.ActionLabel:     "action-1",
		flytek8s.AttemptLabel:    "0",
		flytek8s.TaskNameLabel:   "task-1",
	}
	customPod := &core.K8SPod{Metadata: &core.K8SObjectMetadata{Labels: map[string]string{
		"user-label":             "val",
		flytek8s.ManagedLabelKey: "false",
		flytek8s.RunLabel:        "other-run",
		flytek8s.ActionLabel:     "other-action",
		flytek8s.AttemptLabel:    "9",
		flytek8s.TaskNameLabel:   "other-task",
	}}}
	sparkJob := dummySparkCustomObj(dummySparkConf)
	sparkJob.DriverPod = customPod
	sparkJob.ExecutorPod = customPod
	sparkJobJSON, err := utils.MarshalToString(sparkJob)
	require.NoError(t, err)
	structObj := structpb.Struct{}
	require.NoError(t, stdlibUtils.UnmarshalStringToPb(sparkJobJSON, &structObj))
	taskTemplate := &core.TaskTemplate{
		Id:     &core.Identifier{Name: "spark-preserved-labels"},
		Type:   "container",
		Target: &core.TaskTemplate_Container{Container: &core.Container{Image: testImage, Args: testArgs, Env: dummyEnvVars}},
		Custom: &structObj,
	}

	res, err := sparkResourceHandler{}.BuildResource(context.TODO(), dummySparkTaskContextWithLabels(taskTemplate, false, executionLabels))
	require.NoError(t, err)
	sparkApp := res.(*sj.SparkApplication)

	expected := utils.UnionMaps(defaultPluginConfig().DefaultLabels, executionLabels, map[string]string{"user-label": "val"})
	assert.Equal(t, expected, sparkApp.Spec.Driver.Labels)
	assert.Equal(t, expected, sparkApp.Spec.Executor.Labels)
}

// The driver and executors keep the registered PodSpecMutators' changes only
// where they are built from a pod template.
func TestGetPropertiesSpark(t *testing.T) {
	t.Cleanup(func() { setPodTemplateSupportedForTest(true) })
	for _, tc := range []struct {
		enabled, supported, keeps bool
	}{{true, true, true}, {true, false, false}, {false, true, false}} {
		require.NoError(t, setSparkConfig(&Config{EnablePodTemplate: tc.enabled}))
		setPodTemplateSupportedForTest(tc.supported)
		assert.Equal(t, k8s.PluginProperties{KeepsPodSpecMutations: tc.keeps}, sparkResourceHandler{}.GetProperties(), "%+v", tc)
	}
}

const mutatorProbeEnv = "SPARK_TEST_MUTATOR_PROBE"

var registerProbeMutator sync.Once

// A registered PodSpecMutator reaches a driver or executor template that has a custom pod spec
// overlaid on it, whatever the custom container is called, including the containers only the
// custom pod spec has.
func TestBuildResourceCustomPodSpecMutators(t *testing.T) {
	registerProbeMutator.Do(func() {
		flytek8s.RegisterPodSpecMutator(func(spec *corev1.PodSpec, _ string) error {
			for i := range spec.Containers {
				for _, e := range spec.Containers[i].Env {
					if e.Name == mutatorProbeEnv {
						if !slices.ContainsFunc(spec.Volumes, func(v corev1.Volume) bool { return v.Name == "probe" }) {
							spec.Volumes = append(spec.Volumes, corev1.Volume{Name: "probe"})
						}
						for j := range spec.Containers {
							if !slices.ContainsFunc(spec.Containers[j].VolumeMounts, func(m corev1.VolumeMount) bool { return m.Name == "probe" }) {
								spec.Containers[j].VolumeMounts = append(spec.Containers[j].VolumeMounts, corev1.VolumeMount{Name: "probe", MountPath: "/probe"})
							}
						}
						return nil
					}
				}
			}
			return nil
		})
	})
	require.NoError(t, setSparkConfig(&Config{EnablePodTemplate: true}))
	require.NoError(t, config.SetK8sPluginConfig(defaultPluginConfig()))
	setPodTemplateSupportedForTest(true)

	custom := func(containerName string) *structpb.Struct {
		pb, err := utils.MarshalObjToStruct(&corev1.PodSpec{Containers: []corev1.Container{{
			Name: containerName, Env: []corev1.EnvVar{{Name: "USER", Value: "keep"}},
		}, {Name: "sidecar", Image: "sidecar-image"}}})
		require.NoError(t, err)
		return pb
	}
	sparkJob := dummySparkCustomObj(dummySparkConf)
	sparkJob.DriverPod = &core.K8SPod{PodSpec: custom(defaultDriverPrimaryContainerName), PrimaryContainerName: defaultDriverPrimaryContainerName}
	sparkJob.ExecutorPod = &core.K8SPod{PodSpec: custom("primary"), PrimaryContainerName: "primary"}
	sparkJobJSON, err := utils.MarshalToString(sparkJob)
	require.NoError(t, err)
	structObj := structpb.Struct{}
	require.NoError(t, stdlibUtils.UnmarshalStringToPb(sparkJobJSON, &structObj))
	taskTemplate := &core.TaskTemplate{
		Id:   &core.Identifier{Name: "spark-custom-mutators"},
		Type: "container",
		Target: &core.TaskTemplate_Container{Container: &core.Container{Image: testImage, Args: testArgs,
			Env: append(dummyEnvVars, &core.KeyValuePair{Key: mutatorProbeEnv, Value: "1"})}},
		Custom: &structObj,
	}

	res, err := sparkResourceHandler{}.BuildResource(context.TODO(), dummySparkTaskContext(taskTemplate, false))
	require.NoError(t, err)
	app := res.(*sj.SparkApplication)

	for _, spec := range []corev1.PodSpec{app.Spec.Driver.Template.Spec, app.Spec.Executor.Template.Spec} {
		assert.Contains(t, spec.Volumes, corev1.Volume{Name: "probe"})
		require.Len(t, spec.Containers, 2)
		assert.Contains(t, spec.Containers[0].Env, corev1.EnvVar{Name: "USER", Value: "keep"})
		for _, c := range spec.Containers {
			assert.Equal(t, []corev1.VolumeMount{{Name: "probe", MountPath: "/probe"}}, c.VolumeMounts, c.Name)
		}
	}
}

func TestGetTaskPhaseWithNamespaceInLogContext(t *testing.T) {
	sparkResourceHandler := sparkResourceHandler{}
	ctx := context.TODO()

	pluginCtx := dummySparkPluginContext(dummySparkTaskTemplateContainer("", dummySparkConf), k8s.PluginState{})
	taskPhase, err := sparkResourceHandler.GetTaskPhase(ctx, pluginCtx, dummySparkApplication(sj.ApplicationStateRunning))
	assert.NoError(t, err)
	assert.NotNil(t, taskPhase.Info())
	assert.NotNil(t, taskPhase.Info().LogContext)
	assert.Equal(t, 2, len(taskPhase.Info().LogContext.Pods))

	// Verify namespace is set in the driver pod log context
	driverPodLogContext := taskPhase.Info().LogContext.Pods[0]
	assert.Equal(t, "spark-namespace", driverPodLogContext.Namespace)
	assert.Equal(t, "spark-pod", driverPodLogContext.PodName)
	assert.Equal(t, defaultDriverPrimaryContainerName, driverPodLogContext.PrimaryContainerName)
}

func TestGetTaskPhaseWithFailedPod(t *testing.T) {
	sparkResourceHandler := sparkResourceHandler{}
	ctx := context.TODO()

	// Create a failed driver pod
	pod := &corev1.Pod{
		ObjectMeta: v1.ObjectMeta{
			Name:      "spark-pod",
			Namespace: "spark-namespace",
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodFailed,
			ContainerStatuses: []corev1.ContainerStatus{
				{
					Name: defaultDriverPrimaryContainerName,
					State: corev1.ContainerState{
						Terminated: &corev1.ContainerStateTerminated{
							ExitCode: 1,
							Reason:   "Error",
							Message:  "Container failed",
						},
					},
				},
			},
		},
	}

	pluginCtx := dummySparkPluginContextWithPods(dummySparkTaskTemplateContainer("", dummySparkConf), k8s.PluginState{}, pod)

	// Even though SparkApplication status is running, should return failure due to pod status
	taskPhase, err := sparkResourceHandler.GetTaskPhase(ctx, pluginCtx, dummySparkApplication(sj.ApplicationStateRunning))
	assert.NoError(t, err)
	assert.True(t, taskPhase.Phase().IsFailure())
}

func TestGetTaskPhaseWithPendingPodInvalidImage(t *testing.T) {
	sparkResourceHandler := sparkResourceHandler{}
	ctx := context.TODO()

	// Create a pending driver pod with InvalidImageName - this should fail immediately
	pod := &corev1.Pod{
		ObjectMeta: v1.ObjectMeta{
			Name:      "spark-pod",
			Namespace: "spark-namespace",
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodPending,
			Conditions: []corev1.PodCondition{
				{
					Type:               corev1.PodReady,
					Status:             corev1.ConditionFalse,
					LastTransitionTime: v1.Time{Time: time.Now()},
					Reason:             "ContainersNotReady",
					Message:            "containers with unready status: [spark-kubernetes-driver]",
				},
			},
			ContainerStatuses: []corev1.ContainerStatus{
				{
					Name:  defaultDriverPrimaryContainerName,
					Ready: false,
					State: corev1.ContainerState{
						Waiting: &corev1.ContainerStateWaiting{
							Reason:  "InvalidImageName",
							Message: "Invalid image name",
						},
					},
				},
			},
		},
	}

	pluginCtx := dummySparkPluginContextWithPods(dummySparkTaskTemplateContainer("", dummySparkConf), k8s.PluginState{}, pod)

	taskPhase, err := sparkResourceHandler.GetTaskPhase(ctx, pluginCtx, dummySparkApplication(sj.ApplicationStateSubmitted))
	assert.NoError(t, err)
	// Should detect the InvalidImageName and return a failure phase
	assert.True(t, taskPhase.Phase().IsFailure())
}

func TestGetTaskPhaseContainerNameConstant(t *testing.T) {
	sparkResourceHandler := sparkResourceHandler{}
	ctx := context.TODO()

	pluginCtx := dummySparkPluginContext(dummySparkTaskTemplateContainer("", dummySparkConf), k8s.PluginState{})

	taskPhase, err := sparkResourceHandler.GetTaskPhase(ctx, pluginCtx, dummySparkApplication(sj.ApplicationStateCompleted))
	assert.NoError(t, err)
	assert.NotNil(t, taskPhase.Info())
	assert.NotNil(t, taskPhase.Info().LogContext)

	// Verify the constant is used for driver container names
	driverPodLogContext := taskPhase.Info().LogContext.Pods[0]
	assert.Equal(t, defaultDriverPrimaryContainerName, driverPodLogContext.PrimaryContainerName)
	assert.Equal(t, 1, len(driverPodLogContext.Containers))
	assert.Equal(t, defaultDriverPrimaryContainerName, driverPodLogContext.Containers[0].ContainerName)
}

func TestIsTerminal(t *testing.T) {
	sparkResourceHandler := sparkResourceHandler{}
	ctx := context.Background()

	tests := []struct {
		name           string
		state          sj.ApplicationStateType
		expectedResult bool
	}{
		{"Completed", sj.ApplicationStateCompleted, true},
		{"Failed", sj.ApplicationStateFailed, true},
		{"FailedSubmission", sj.ApplicationStateFailedSubmission, true},
		{"New", sj.ApplicationStateNew, false},
		{"Submitted", sj.ApplicationStateSubmitted, false},
		{"Running", sj.ApplicationStateRunning, false},
		{"PendingRerun", sj.ApplicationStatePendingRerun, false},
		{"Invalidating", sj.ApplicationStateInvalidating, false},
		{"Succeeding", sj.ApplicationStateSucceeding, false},
		{"Failing", sj.ApplicationStateFailing, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app := dummySparkApplication(tt.state)
			result, err := sparkResourceHandler.IsTerminal(ctx, app)
			assert.NoError(t, err)
			assert.Equal(t, tt.expectedResult, result)
		})
	}
}

func TestIsTerminal_WrongResourceType(t *testing.T) {
	sparkResourceHandler := sparkResourceHandler{}
	ctx := context.Background()

	var wrongResource client.Object = &corev1.ConfigMap{}
	result, err := sparkResourceHandler.IsTerminal(ctx, wrongResource)
	assert.Error(t, err)
	assert.False(t, result)
	assert.Contains(t, err.Error(), "unexpected resource type")
}

func TestGetCompletionTime(t *testing.T) {
	sparkResourceHandler := sparkResourceHandler{}

	now := time.Now().Truncate(time.Second)
	earlier := now.Add(-1 * time.Hour)
	evenEarlier := now.Add(-2 * time.Hour)

	tests := []struct {
		name         string
		app          *sj.SparkApplication
		expectedTime time.Time
	}{
		{
			name: "uses TerminationTime",
			app: &sj.SparkApplication{
				ObjectMeta: v1.ObjectMeta{
					CreationTimestamp: v1.NewTime(evenEarlier),
				},
				Status: sj.SparkApplicationStatus{
					TerminationTime:           v1.NewTime(now),
					LastSubmissionAttemptTime: v1.NewTime(earlier),
				},
			},
			expectedTime: now,
		},
		{
			name: "falls back to LastSubmissionAttemptTime",
			app: &sj.SparkApplication{
				ObjectMeta: v1.ObjectMeta{
					CreationTimestamp: v1.NewTime(evenEarlier),
				},
				Status: sj.SparkApplicationStatus{
					LastSubmissionAttemptTime: v1.NewTime(now),
				},
			},
			expectedTime: now,
		},
		{
			name: "falls back to CreationTimestamp",
			app: &sj.SparkApplication{
				ObjectMeta: v1.ObjectMeta{
					CreationTimestamp: v1.NewTime(now),
				},
				Status: sj.SparkApplicationStatus{},
			},
			expectedTime: now,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := sparkResourceHandler.GetCompletionTime(tt.app)
			assert.NoError(t, err)
			assert.Equal(t, tt.expectedTime.Unix(), result.Unix())
		})
	}
}

func TestGetCompletionTime_WrongResourceType(t *testing.T) {
	sparkResourceHandler := sparkResourceHandler{}

	var wrongResource client.Object = &corev1.ConfigMap{}
	result, err := sparkResourceHandler.GetCompletionTime(wrongResource)
	assert.Error(t, err)
	assert.True(t, result.IsZero())
	assert.Contains(t, err.Error(), "unexpected resource type")
}

// TestBuildResourceSparkExecutorAffinityDilution probes whether the non-interruptible
// node-selector requirement (interruptible=false) survives on a Spark executor whose
// custom executorPod carries its own node-affinity term. The custom pod spec is only overlaid
// on the pod template, so it can't dilute the platform requirements on the explicit
// SparkPodSpec fields, which the operator treats as overrides of the template. The template
// carries them on every term too.
func TestBuildResourceSparkExecutorAffinityDilution(t *testing.T) {
	sparkResourceHandler := sparkResourceHandler{}
	defaultConfig := defaultPluginConfig()
	require.NoError(t, config.SetK8sPluginConfig(defaultConfig))

	executorPodSpec := &corev1.PodSpec{
		Affinity: &corev1.Affinity{
			NodeAffinity: &corev1.NodeAffinity{
				RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
					NodeSelectorTerms: []corev1.NodeSelectorTerm{
						{MatchExpressions: []corev1.NodeSelectorRequirement{
							{Key: "zone", Operator: corev1.NodeSelectorOpIn, Values: []string{"us-east-1a"}},
						}},
					},
				},
			},
		},
	}
	podSpecPb, err := utils.MarshalObjToStruct(executorPodSpec)
	require.NoError(t, err)

	sparkJob := dummySparkCustomObj(dummySparkConf)
	sparkJob.ExecutorPod = &core.K8SPod{PodSpec: podSpecPb}

	sparkJobJSON, err := utils.MarshalToString(sparkJob)
	require.NoError(t, err)
	structObj := structpb.Struct{}
	require.NoError(t, stdlibUtils.UnmarshalStringToPb(sparkJobJSON, &structObj))
	taskTemplate := &core.TaskTemplate{
		Id:     &core.Identifier{Name: "spark-exec-affinity"},
		Type:   "container",
		Target: &core.TaskTemplate_Container{Container: &core.Container{Image: testImage, Args: testArgs, Env: dummyEnvVars}},
		Custom: &structObj,
	}

	resource, err := sparkResourceHandler.BuildResource(context.TODO(), dummySparkTaskContext(taskTemplate, false))
	require.NoError(t, err)
	sparkApp, ok := resource.(*sj.SparkApplication)
	require.True(t, ok)

	require.NotNil(t, sparkApp.Spec.Executor.Affinity)
	require.NotNil(t, sparkApp.Spec.Executor.Affinity.NodeAffinity)
	require.NotNil(t, sparkApp.Spec.Executor.Template)
	templateAffinity := sparkApp.Spec.Executor.Template.Spec.Affinity
	require.NotNil(t, templateAffinity)
	for name, affinity := range map[string]*corev1.Affinity{"explicit": sparkApp.Spec.Executor.Affinity, "template": templateAffinity} {
		terms := affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
		require.NotEmpty(t, terms)
		for i, term := range terms {
			assert.Containsf(t, term.MatchExpressions, *defaultConfig.NonInterruptibleNodeSelectorRequirement,
				"%s executor node selector term %d is missing the non-interruptible requirement", name, i)
		}
	}
	assert.True(t, slices.ContainsFunc(templateAffinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms,
		func(term corev1.NodeSelectorTerm) bool {
			return slices.ContainsFunc(term.MatchExpressions, func(e corev1.NodeSelectorRequirement) bool { return e.Key == "zone" })
		}), "the custom term is kept on the template")
}

// TestBuildResourceCustomPodSpecContainerName covers which custom container is merged onto the
// task container. The name Flyte generates for it comes from the task execution ID, so users
// name theirs after the operator's `spark-kubernetes-{driver,executor}`, or anything else that
// `primary_container_name` points to. Neither may be dropped or fail the task.
func TestBuildResourceCustomPodSpecContainerName(t *testing.T) {
	require.NoError(t, setSparkConfig(&Config{EnablePodTemplate: true}))
	require.NoError(t, config.SetK8sPluginConfig(defaultPluginConfig()))
	setPodTemplateSupportedForTest(true)

	customPodSpec := func(containerName string) *corev1.PodSpec {
		return &corev1.PodSpec{
			Containers: []corev1.Container{{
				Name: containerName,
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceEphemeralStorage: resource.MustParse("9Gi")},
				},
			}},
		}
	}
	driverPodSpec := customPodSpec("spark-kubernetes-driver")
	executorPodSpec := customPodSpec("primary")

	driverPodSpecPb, err := utils.MarshalObjToStruct(driverPodSpec)
	require.NoError(t, err)
	executorPodSpecPb, err := utils.MarshalObjToStruct(executorPodSpec)
	require.NoError(t, err)

	sparkJob := dummySparkCustomObj(dummySparkConf)
	sparkJob.DriverPod = &core.K8SPod{PodSpec: driverPodSpecPb, PrimaryContainerName: "spark-kubernetes-driver"}
	sparkJob.ExecutorPod = &core.K8SPod{PodSpec: executorPodSpecPb, PrimaryContainerName: "primary"}

	sparkJobJSON, err := utils.MarshalToString(sparkJob)
	require.NoError(t, err)
	structObj := structpb.Struct{}
	require.NoError(t, stdlibUtils.UnmarshalStringToPb(sparkJobJSON, &structObj))
	taskTemplate := &core.TaskTemplate{
		Id:     &core.Identifier{Name: "spark-custom-pod"},
		Type:   "container",
		Target: &core.TaskTemplate_Container{Container: &core.Container{Image: testImage, Args: testArgs, Env: dummyEnvVars}},
		Custom: &structObj,
	}

	res, err := sparkResourceHandler{}.BuildResource(context.TODO(), dummySparkTaskContext(taskTemplate, false))
	require.NoError(t, err, "a primary_container_name that does not name a Flyte-generated container must not fail the task")
	sparkApp, ok := res.(*sj.SparkApplication)
	require.True(t, ok)

	require.NotNil(t, sparkApp.Spec.Driver.Template)
	require.NotNil(t, sparkApp.Spec.Executor.Template)
	for name, template := range map[string]*corev1.PodTemplateSpec{
		defaultDriverPrimaryContainerName:   sparkApp.Spec.Driver.Template,
		defaultExecutorPrimaryContainerName: sparkApp.Spec.Executor.Template,
	} {
		require.Len(t, template.Spec.Containers, 1)
		assert.Equal(t, name, template.Spec.Containers[0].Name)
		assert.Equal(t, testImage, template.Spec.Containers[0].Image)
		assert.Equal(t, "9Gi", template.Spec.Containers[0].Resources.Requests.StorageEphemeral().String())
	}

	// The explicit fields still come from the pod spec Flyte builds, not from the template.
	assert.Equal(t, testImage, *sparkApp.Spec.Driver.Image)
	assert.Equal(t, testImage, *sparkApp.Spec.Executor.Image)
}

// TestBuildResourceCustomPodSpecDroppedWithoutTemplateSupport pins the accepted tradeoff:
// the template is the only path a custom driver/executor pod spec travels, so on a cluster
// whose SparkApplication CRD predates `spec.driver.template` it does not apply at all.
func TestBuildResourceCustomPodSpecDroppedWithoutTemplateSupport(t *testing.T) {
	require.NoError(t, setSparkConfig(&Config{EnablePodTemplate: true}))
	require.NoError(t, config.SetK8sPluginConfig(defaultPluginConfig()))
	setPodTemplateSupportedForTest(false)
	defer setPodTemplateSupportedForTest(true)

	executorPodSpec := &corev1.PodSpec{
		NodeSelector: map[string]string{"custom": "true"},
		Containers: []corev1.Container{{
			Name: "primary",
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceEphemeralStorage: resource.MustParse("9Gi")},
			},
		}},
	}
	podSpecPb, err := utils.MarshalObjToStruct(executorPodSpec)
	require.NoError(t, err)

	sparkJob := dummySparkCustomObj(dummySparkConf)
	sparkJob.ExecutorPod = &core.K8SPod{PodSpec: podSpecPb, PrimaryContainerName: "primary"}

	sparkJobJSON, err := utils.MarshalToString(sparkJob)
	require.NoError(t, err)
	structObj := structpb.Struct{}
	require.NoError(t, stdlibUtils.UnmarshalStringToPb(sparkJobJSON, &structObj))
	taskTemplate := &core.TaskTemplate{
		Id:     &core.Identifier{Name: "spark-custom-pod-legacy-crd"},
		Type:   "container",
		Target: &core.TaskTemplate_Container{Container: &core.Container{Image: testImage, Args: testArgs, Env: dummyEnvVars}},
		Custom: &structObj,
	}

	res, err := sparkResourceHandler{}.BuildResource(context.TODO(), dummySparkTaskContext(taskTemplate, false))
	require.NoError(t, err)
	sparkApp, ok := res.(*sj.SparkApplication)
	require.True(t, ok)

	assert.Nil(t, sparkApp.Spec.Executor.Template)
	assert.NotContains(t, sparkApp.Spec.Executor.NodeSelector, "custom")
}

// setPodTemplateSupportedForTest overrides the once-per-process CRD capability probe.
func setPodTemplateSupportedForTest(supported bool) {
	podTemplateCapability.once.Do(func() {})
	podTemplateCapability.supported = supported
}

func init() {
	// Unit tests run without a cluster; default to the capability-on path so the
	// pod-template assertions in the tests above exercise it. Tests toggle as needed.
	setPodTemplateSupportedForTest(true)
}

func TestBuildResourcePodTemplateGating(t *testing.T) {
	assert.NoError(t, setSparkConfig(&Config{EnablePodTemplate: true}))
	assert.NoError(t, config.SetK8sPluginConfig(defaultPluginConfig()))
	taskTemplate := dummySparkTaskTemplateContainer("gating", dummySparkConf)
	taskCtx := dummySparkTaskContext(taskTemplate, true)
	handler := sparkResourceHandler{}

	setPodTemplateSupportedForTest(true)
	resource, err := handler.BuildResource(context.TODO(), taskCtx)
	assert.NoError(t, err)
	withTemplate := resource.(*sj.SparkApplication)

	setPodTemplateSupportedForTest(false)
	resource, err = handler.BuildResource(context.TODO(), taskCtx)
	assert.NoError(t, err)
	withoutTemplate := resource.(*sj.SparkApplication)
	setPodTemplateSupportedForTest(true)

	// Capability on: the full pod spec rides along as the template and the service
	// account is set on both driver and executor.
	assert.NotNil(t, withTemplate.Spec.Driver.Template)
	assert.NotNil(t, withTemplate.Spec.Executor.Template)
	assert.NotEmpty(t, withTemplate.Spec.Driver.Template.Spec.Containers)
	assert.Equal(t, *withTemplate.Spec.Driver.ServiceAccount, withTemplate.Spec.Driver.Template.Spec.ServiceAccountName)
	assert.NotNil(t, withTemplate.Spec.Executor.ServiceAccount)

	// Capability off: today's wire shape exactly — no template, no executor service account.
	assert.Nil(t, withoutTemplate.Spec.Driver.Template)
	assert.Nil(t, withoutTemplate.Spec.Executor.Template)
	assert.Nil(t, withoutTemplate.Spec.Executor.ServiceAccount)
	assert.NotNil(t, withoutTemplate.Spec.Driver.ServiceAccount)

	// sparkVersion is declared only alongside a template, since that is the only thing the
	// operator gates on it. Without a template the field stays empty, as it has always been.
	assert.Equal(t, minPodTemplateSparkVersion, withTemplate.Spec.SparkVersion)
	assert.Empty(t, withoutTemplate.Spec.SparkVersion)

	// The template is strictly additive: with it stripped, the objects are identical.
	normalized := withTemplate.DeepCopy()
	normalized.Spec.Driver.Template = nil
	normalized.Spec.Executor.Template = nil
	normalized.Spec.Executor.ServiceAccount = nil
	normalized.Spec.SparkVersion = ""
	expected := withoutTemplate.DeepCopy()
	delete(normalized.Spec.SparkConf, "spark.kubernetes.driverEnv.FLYTE_START_TIME")
	delete(expected.Spec.SparkConf, "spark.kubernetes.driverEnv.FLYTE_START_TIME")
	// Template-only: they name the container Spark should adopt from the template.
	assert.Equal(t, defaultDriverPrimaryContainerName,
		normalized.Spec.SparkConf[sparkOpCommon.SparkKubernetesDriverPodTemplateContainerName])
	assert.Equal(t, defaultExecutorPrimaryContainerName,
		normalized.Spec.SparkConf[sparkOpCommon.SparkKubernetesExecutorPodTemplateContainerName])
	assert.NotContains(t, expected.Spec.SparkConf, sparkOpCommon.SparkKubernetesDriverPodTemplateContainerName)
	delete(normalized.Spec.SparkConf, sparkOpCommon.SparkKubernetesDriverPodTemplateContainerName)
	delete(normalized.Spec.SparkConf, sparkOpCommon.SparkKubernetesExecutorPodTemplateContainerName)
	assert.Equal(t, expected, normalized)
}

// TestDefaultSparkVersionSatisfiesOperator pins the declared version to the operator's own rule
// rather than to the string "3.0.0": the validating webhook rejects a SparkApplication carrying
// a pod template whose spec.sparkVersion compares below 3.0.0, using exactly this comparison
// (internal/webhook/sparkapplication_validator.go). Leaving it unset is the bug this guards --
// it parses as invalid semver and loses the comparison.
func TestDefaultSparkVersionSatisfiesOperator(t *testing.T) {
	assert.GreaterOrEqual(t, sparkOpUtil.CompareSemanticVersion(minPodTemplateSparkVersion, "3.0.0"), 0,
		"declared spark version %q is rejected by the operator's pod template validation", minPodTemplateSparkVersion)
	assert.Less(t, sparkOpUtil.CompareSemanticVersion("", "3.0.0"), 0,
		"an unset spark-version is expected to lose the comparison; the default exists to avoid it")
}

// TestBuildResourcePodTemplateRenamesTaskContainer covers two things the operator and Spark
// require of the template's task container.
//
// The name: the operator's mutating webhook patches the container it finds by name and leaves
// the pod alone when none matches (findContainer in internal/webhook/sparkpod_defaulter.go), and
// the plugin's own log links and pod demystification look for the same driver name. Under the
// task's container name all of that misses.
//
// The entrypoint: Spark writes its own arguments onto this container but leaves command alone,
// expecting the image entrypoint to consume them. With the task entrypoint still there the
// kubelet runs `a0 <task args> driver --properties-file ...` and the task CLI fails with
// "No such option '--properties-file'". The task arguments must survive on spec.arguments,
// which is how spark-submit passes them to the application.
func TestBuildResourcePodTemplateRenamesTaskContainer(t *testing.T) {
	assert.NoError(t, setSparkConfig(&Config{EnablePodTemplate: true}))
	assert.NoError(t, config.SetK8sPluginConfig(defaultPluginConfig()))
	setPodTemplateSupportedForTest(true)

	podSpec := dummyPodSpec()
	primary := &podSpec.Containers[0] // "primary"; dummyPodSpec's "init" is an init container
	primary.Command = []string{"a0"}
	require.NotEmpty(t, primary.Args, "fixture must carry args for this test to mean anything")

	taskTemplate := dummySparkTaskTemplatePod("entrypoint", dummySparkConf, podSpec)
	taskCtx := dummySparkTaskContext(taskTemplate, false)
	resource, err := sparkResourceHandler{}.BuildResource(context.TODO(), taskCtx)
	require.NoError(t, err)
	sparkApp := resource.(*sj.SparkApplication)

	for _, tc := range []struct {
		role     string
		expected string
		template *corev1.PodTemplateSpec
	}{
		{"driver", defaultDriverPrimaryContainerName, sparkApp.Spec.Driver.Template},
		{"executor", defaultExecutorPrimaryContainerName, sparkApp.Spec.Executor.Template},
	} {
		require.NotNil(t, tc.template, "%s template missing", tc.role)

		taskContainer, err := flytek8s.GetContainer(&tc.template.Spec, tc.expected)
		require.NoErrorf(t, err, "%s template has no %q container", tc.role, tc.expected)
		assert.Nil(t, taskContainer.Command, "%s template must not carry the task entrypoint", tc.role)
		assert.Nil(t, taskContainer.Args, "%s template must not carry the task args", tc.role)

		_, err = flytek8s.GetContainer(&tc.template.Spec, primary.Name)
		assert.Errorf(t, err, "%s template still carries the task container name", tc.role)

		// Sidecars are left alone: only the container Spark adopts is rewritten.
		sidecar, err := flytek8s.GetContainer(&tc.template.Spec, "secondary")
		require.NoError(t, err)
		assert.NotEmpty(t, sidecar.Args, "%s template dropped a sidecar's args", tc.role)
	}

	assert.Equal(t, testArgs, sparkApp.Spec.Arguments, "task args must still reach spark-submit")

	// Spark picks the first container in the template unless told which one to adopt, so a pod
	// template that orders a sidecar first would otherwise have it run as the driver.
	assert.Equal(t, defaultDriverPrimaryContainerName,
		sparkApp.Spec.SparkConf[sparkOpCommon.SparkKubernetesDriverPodTemplateContainerName])
	assert.Equal(t, defaultExecutorPrimaryContainerName,
		sparkApp.Spec.SparkConf[sparkOpCommon.SparkKubernetesExecutorPodTemplateContainerName])
}

// TestBuildResourcePodTemplateCustomPodSpec pins the other half of the contract: the entrypoint
// strip applies only to Flyte's own command and args, so the ones a user sets on the task
// container of a driver/executor pod spec are kept.
func TestBuildResourcePodTemplateCustomPodSpec(t *testing.T) {
	assert.NoError(t, setSparkConfig(&Config{EnablePodTemplate: true}))
	assert.NoError(t, config.SetK8sPluginConfig(defaultPluginConfig()))
	setPodTemplateSupportedForTest(true)

	customPodSpec := func(name string) *corev1.PodSpec {
		return &corev1.PodSpec{Containers: []corev1.Container{{
			Name:    name,
			Image:   testImage,
			Command: []string{"user-entrypoint"},
			Args:    []string{"--user-flag"},
		}}}
	}
	driverPodSpec := customPodSpec(defaultDriverPrimaryContainerName)
	executorPodSpec := customPodSpec(defaultExecutorPrimaryContainerName)

	driverPodSpecPb, err := utils.MarshalObjToStruct(driverPodSpec)
	require.NoError(t, err)
	executorPodSpecPb, err := utils.MarshalObjToStruct(executorPodSpec)
	require.NoError(t, err)

	sparkJob := dummySparkCustomObj(dummySparkConf)
	sparkJob.DriverPod = &core.K8SPod{PodSpec: driverPodSpecPb, PrimaryContainerName: defaultDriverPrimaryContainerName}
	sparkJob.ExecutorPod = &core.K8SPod{PodSpec: executorPodSpecPb, PrimaryContainerName: defaultExecutorPrimaryContainerName}

	sparkJobJSON, err := utils.MarshalToString(sparkJob)
	require.NoError(t, err)
	structObj := structpb.Struct{}
	require.NoError(t, stdlibUtils.UnmarshalStringToPb(sparkJobJSON, &structObj))
	taskTemplate := &core.TaskTemplate{
		Id:     &core.Identifier{Name: "spark-custom-pod-template"},
		Type:   "container",
		Target: &core.TaskTemplate_Container{Container: &core.Container{Image: testImage, Args: testArgs, Env: dummyEnvVars}},
		Custom: &structObj,
	}

	resource, err := sparkResourceHandler{}.BuildResource(context.TODO(), dummySparkTaskContext(taskTemplate, false))
	require.NoError(t, err)
	sparkApp := resource.(*sj.SparkApplication)

	for _, tc := range []struct {
		role     string
		expected *corev1.PodSpec
		template *corev1.PodTemplateSpec
	}{
		{"driver", driverPodSpec, sparkApp.Spec.Driver.Template},
		{"executor", executorPodSpec, sparkApp.Spec.Executor.Template},
	} {
		require.NotNil(t, tc.template, "%s template missing", tc.role)
		require.Len(t, tc.template.Spec.Containers, 1, "%s template was rewritten", tc.role)
		assert.Equal(t, tc.expected.Containers[0].Name, tc.template.Spec.Containers[0].Name)
		assert.Equal(t, tc.expected.Containers[0].Command, tc.template.Spec.Containers[0].Command,
			"%s template must keep the user's command", tc.role)
		assert.Equal(t, tc.expected.Containers[0].Args, tc.template.Spec.Containers[0].Args)
	}

	// The container Spark adopts is named the same way whoever wrote the template.
	assert.Equal(t, defaultDriverPrimaryContainerName,
		sparkApp.Spec.SparkConf[sparkOpCommon.SparkKubernetesDriverPodTemplateContainerName])
	assert.Equal(t, defaultExecutorPrimaryContainerName,
		sparkApp.Spec.SparkConf[sparkOpCommon.SparkKubernetesExecutorPodTemplateContainerName])
}

// buildSparkAppWithExecutorPod builds the SparkApplication of a task whose executors have the
// given custom pod spec, with "primary" as the primary container name.
func buildSparkAppWithExecutorPod(t *testing.T, executorPodSpec *corev1.PodSpec) *sj.SparkApplication {
	podSpecPb, err := utils.MarshalObjToStruct(executorPodSpec)
	require.NoError(t, err)
	sparkJob := dummySparkCustomObj(dummySparkConf)
	sparkJob.ExecutorPod = &core.K8SPod{PodSpec: podSpecPb, PrimaryContainerName: "primary"}
	sparkJobJSON, err := utils.MarshalToString(sparkJob)
	require.NoError(t, err)
	structObj := structpb.Struct{}
	require.NoError(t, stdlibUtils.UnmarshalStringToPb(sparkJobJSON, &structObj))
	res, err := sparkResourceHandler{}.BuildResource(context.TODO(), dummySparkTaskContext(&core.TaskTemplate{
		Id:     &core.Identifier{Name: "spark-executor-pod"},
		Type:   "container",
		Target: &core.TaskTemplate_Container{Container: &core.Container{Image: testImage, Args: testArgs, Env: dummyEnvVars}},
		Custom: &structObj,
	}, false))
	require.NoError(t, err)
	return res.(*sj.SparkApplication)
}

// TestBuildResourceCustomPodSpecOverlaysPodTemplate checks that a custom executor pod spec adds
// to what the platform's default pod template sets up, instead of replacing it.
func TestBuildResourceCustomPodSpecOverlaysPodTemplate(t *testing.T) {
	require.NoError(t, setSparkConfig(&Config{EnablePodTemplate: true}))
	k8sConfig := defaultPluginConfig()
	k8sConfig.DefaultPodTemplateName = "spark-overlay"
	require.NoError(t, config.SetK8sPluginConfig(k8sConfig))
	setPodTemplateSupportedForTest(true)

	enabled, disabled := true, false
	shm := corev1.Volume{Name: "shm", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}}}
	shmMount := corev1.VolumeMount{Name: "shm", MountPath: "/dev/shm"}
	envFrom := []corev1.EnvFromSource{{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "platform-env"}}}}
	pullSecrets := []corev1.LocalObjectReference{{Name: "platform-registry"}}
	podTemplate := &corev1.PodTemplate{
		ObjectMeta: v1.ObjectMeta{Name: "spark-overlay", Namespace: "test-namespace"},
		Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			Volumes:            []corev1.Volume{shm},
			ImagePullSecrets:   pullSecrets,
			EnableServiceLinks: &enabled,
			Containers: []corev1.Container{{
				Name:         "primary",
				VolumeMounts: []corev1.VolumeMount{shmMount},
				EnvFrom:      envFrom,
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceEphemeralStorage: resource.MustParse("1Gi")},
					Limits:   corev1.ResourceList{corev1.ResourceEphemeralStorage: resource.MustParse("2Gi")},
				},
			}},
		}},
	}
	flytek8s.DefaultPodTemplateStore.Store(podTemplate)
	t.Cleanup(func() { flytek8s.DefaultPodTemplateStore.Delete(podTemplate) })

	scratch := corev1.Volume{Name: "scratch"}
	scratchMount := corev1.VolumeMount{Name: "scratch", MountPath: "/scratch"}
	sidecar := corev1.Container{Name: "sidecar", Image: "sidecar-image", Args: []string{"run"}}
	initContainer := corev1.Container{Name: "setup", Image: "setup-image"}
	sparkApp := buildSparkAppWithExecutorPod(t, &corev1.PodSpec{
		Volumes:            []corev1.Volume{scratch},
		EnableServiceLinks: &disabled,
		InitContainers:     []corev1.Container{initContainer},
		Containers: []corev1.Container{sidecar, {
			Name:         "primary",
			VolumeMounts: []corev1.VolumeMount{scratchMount},
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceEphemeralStorage: resource.MustParse("9Gi")},
			},
		}},
	})

	spec := sparkApp.Spec.Executor.Template.Spec
	assert.Equal(t, []corev1.Volume{shm, scratch}, spec.Volumes)
	assert.Equal(t, pullSecrets, spec.ImagePullSecrets)
	assert.Equal(t, &disabled, spec.EnableServiceLinks)
	assert.Equal(t, []corev1.Container{initContainer}, spec.InitContainers)

	require.Len(t, spec.Containers, 2)
	assert.Equal(t, sidecar, spec.Containers[1])
	primary := spec.Containers[0]
	assert.Equal(t, defaultExecutorPrimaryContainerName, primary.Name)
	assert.Equal(t, []corev1.VolumeMount{shmMount, scratchMount}, primary.VolumeMounts)
	assert.Equal(t, envFrom, primary.EnvFrom)
	assert.Nil(t, primary.Args, "the task args must not come back with the overlay")
	assert.Equal(t, "9Gi", primary.Resources.Requests.StorageEphemeral().String())
	assert.Equal(t, "9Gi", primary.Resources.Limits.StorageEphemeral().String(), "the inherited 2Gi limit would make the pod invalid")
}

// TestBuildResourceCustomPodSpecSparkContainer checks that the template has exactly one container
// for Spark to adopt when the custom containers don't line up with primary_container_name.
func TestBuildResourceCustomPodSpecSparkContainer(t *testing.T) {
	require.NoError(t, setSparkConfig(&Config{EnablePodTemplate: true}))
	require.NoError(t, config.SetK8sPluginConfig(defaultPluginConfig()))
	setPodTemplateSupportedForTest(true)

	for name, tc := range map[string]struct {
		custom   []corev1.Container
		expected []string
	}{
		"sidecar only": {
			custom:   []corev1.Container{{Name: "sidecar", Image: "sidecar-image"}},
			expected: []string{defaultExecutorPrimaryContainerName, "sidecar"},
		},
		"spark container and primary": {
			custom:   []corev1.Container{{Name: "primary", Image: "other-image"}, {Name: defaultExecutorPrimaryContainerName}},
			expected: []string{defaultExecutorPrimaryContainerName, "primary"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			sparkApp := buildSparkAppWithExecutorPod(t, &corev1.PodSpec{Containers: tc.custom})
			var names []string
			for _, c := range sparkApp.Spec.Executor.Template.Spec.Containers {
				names = append(names, c.Name)
			}
			assert.Equal(t, tc.expected, names)
			assert.Equal(t, testImage, sparkApp.Spec.Executor.Template.Spec.Containers[0].Image)
		})
	}
}

func TestReconcileResources(t *testing.T) {
	storage := func(size string) corev1.ResourceList {
		if size == "" {
			return nil
		}
		return corev1.ResourceList{corev1.ResourceEphemeralStorage: resource.MustParse(size)}
	}
	for name, tc := range map[string]struct {
		mergedRequest, mergedLimit, customRequest, customLimit string
		request, limit                                         string
	}{
		"custom request raises inherited limit":  {"9Gi", "2Gi", "9Gi", "", "9Gi", "9Gi"},
		"custom limit lowers inherited request":  {"4Gi", "2Gi", "", "2Gi", "2Gi", "2Gi"},
		"compatible values are kept":             {"1Gi", "2Gi", "1Gi", "", "1Gi", "2Gi"},
		"a conflict set by the user is not ours": {"9Gi", "2Gi", "9Gi", "2Gi", "9Gi", "2Gi"},
	} {
		t.Run(name, func(t *testing.T) {
			merged := corev1.ResourceRequirements{Requests: storage(tc.mergedRequest), Limits: storage(tc.mergedLimit)}
			reconcileResources(&merged, corev1.ResourceRequirements{Requests: storage(tc.customRequest), Limits: storage(tc.customLimit)})
			assert.Equal(t, tc.request, merged.Requests.StorageEphemeral().String())
			assert.Equal(t, tc.limit, merged.Limits.StorageEphemeral().String())
		})
	}
}

func TestBuildResourceSparkPodTemplateMetadataOnCR(t *testing.T) {
	assert.NoError(t, config.SetK8sPluginConfig(defaultPluginConfig()))

	const crPodTemplateName = "spark-cr-pod-template"
	crPodTemplateLabels := map[string]string{"pod-template-label": "pod-template-label-value"}
	crPodTemplateAnnotations := map[string]string{"pod-template-annotation": "pod-template-annotation-value"}

	crPodTemplate := &corev1.PodTemplate{
		ObjectMeta: v1.ObjectMeta{
			Name: crPodTemplateName,
		},
		Template: corev1.PodTemplateSpec{
			ObjectMeta: v1.ObjectMeta{
				Labels:      crPodTemplateLabels,
				Annotations: crPodTemplateAnnotations,
			},
		},
	}
	flytek8s.DefaultPodTemplateStore.Store(crPodTemplate)
	t.Cleanup(func() { flytek8s.DefaultPodTemplateStore.Delete(crPodTemplate) })

	taskTemplate := dummySparkTaskTemplatePod("spark-cr-pod-template", dummySparkConf, dummyPodSpec())
	taskTemplate.Metadata = &core.TaskMetadata{PodTemplateName: crPodTemplateName}

	res, err := sparkResourceHandler{}.BuildResource(context.TODO(), dummySparkTaskContext(taskTemplate, false))
	require.NoError(t, err)

	sparkApp, ok := res.(*sj.SparkApplication)
	require.True(t, ok)

	// The pod metadata must land on the SparkApplication itself, not only on the driver and executor pods.
	for k, v := range crPodTemplateLabels {
		assert.Equal(t, v, sparkApp.Labels[k])
		assert.Equal(t, v, sparkApp.Spec.Driver.Labels[k])
		assert.Equal(t, v, sparkApp.Spec.Executor.Labels[k])
	}
	for k, v := range crPodTemplateAnnotations {
		assert.Equal(t, v, sparkApp.Annotations[k])
		assert.Equal(t, v, sparkApp.Spec.Driver.Annotations[k])
		assert.Equal(t, v, sparkApp.Spec.Executor.Annotations[k])
	}
}
