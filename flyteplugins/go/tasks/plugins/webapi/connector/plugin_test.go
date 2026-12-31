package connector

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"golang.org/x/exp/maps"
	"google.golang.org/protobuf/types/known/structpb"

	connectorPb "github.com/flyteorg/flyte/v2/gen/go/flyteidl2/connector"

	pluginsCore "github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/core"
	pluginCoreMocks "github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/core/mocks"
	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/flytek8s"
	webapiPlugin "github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/webapi/mocks"
	"github.com/flyteorg/flyte/v2/flytestdlib/config"
	connectorMocks "github.com/flyteorg/flyte/v2/gen/go/flyteidl2/connector/mocks"
	flyteIdlCore "github.com/flyteorg/flyte/v2/gen/go/flyteidl2/core"
)

const defaultConnectorEndpoint = "localhost:8000"

func TestPlugin(t *testing.T) {
	cfg := defaultConfig
	cfg.WebAPI.Caching.Workers = 1
	cfg.WebAPI.Caching.ResyncInterval.Duration = 5 * time.Second
	cfg.DefaultConnector = Deployment{Endpoint: "test-connector.flyte.svc.cluster.local:80"}
	cfg.ConnectorDeployments = map[string]*Deployment{"spark_connector": {Endpoint: "localhost:80"}}
	cfg.ConnectorForTaskTypes = map[string]string{"spark": "spark_connector", "bar": "bar_connector"}

	sparkConnector := &Connector{ConnectorDeployment: &Deployment{Endpoint: "localhost:80"}}
	sparkKey := RegistryKey{domain: "", taskTypeName: "spark", taskTypeVersion: defaultTaskTypeVersion}
	rayConnector := &Connector{ConnectorDeployment: &Deployment{Endpoint: "localhost:8080"}}
	rayKey := RegistryKey{domain: "production", taskTypeName: "ray", taskTypeVersion: defaultTaskTypeVersion}
	connectorRegistry := Registry{sparkKey: sparkConnector, rayKey: rayConnector}
	plugin := Plugin{
		cfg:      GetConfig(),
		registry: connectorRegistry,
	}
	t.Run("get config", func(t *testing.T) {
		err := SetConfig(&cfg)
		assert.NoError(t, err)
		assert.Equal(t, cfg.WebAPI, plugin.GetConfig())
	})
	t.Run("get ResourceRequirements", func(t *testing.T) {
		namespace, constraints, err := plugin.ResourceRequirements(context.TODO(), nil)
		assert.NoError(t, err)
		assert.Equal(t, pluginsCore.ResourceNamespace("default"), namespace)
		assert.Equal(t, plugin.cfg.ResourceConstraints, constraints)
	})

	t.Run("test newConnectorPlugin", func(t *testing.T) {
		p := newMockAsyncConnectorPlugin()
		assert.NotNil(t, p)
		assert.Equal(t, "connector-service", p.ID)
		assert.NotNil(t, p.PluginLoader)
	})

	t.Run("test getFinalConnector", func(t *testing.T) {
		spark := &connectorPb.TaskCategory{Name: "spark", Version: defaultTaskTypeVersion}
		ray := &connectorPb.TaskCategory{Name: "ray", Version: defaultTaskTypeVersion}
		foo := &connectorPb.TaskCategory{Name: "foo", Version: defaultTaskTypeVersion}
		bar := &connectorPb.TaskCategory{Name: "bar", Version: defaultTaskTypeVersion}
		connector, err := plugin.getFinalConnector(spark, &cfg, "", "")
		assert.NoError(t, err)
		assert.Equal(t, connector.ConnectorDeployment.Endpoint, "localhost:80")
		connector, err = plugin.getFinalConnector(foo, &cfg, "", "")
		assert.NoError(t, err)
		assert.Equal(t, connector.ConnectorDeployment.Endpoint, cfg.DefaultConnector.Endpoint)
		connector, err = plugin.getFinalConnector(bar, &cfg, "", "")
		assert.NoError(t, err)
		assert.Equal(t, connector.ConnectorDeployment.Endpoint, cfg.DefaultConnector.Endpoint)
		connector, err = plugin.getFinalConnector(ray, &cfg, "", "production")
		assert.NoError(t, err)
		assert.Equal(t, connector.ConnectorDeployment.Endpoint, rayConnector.ConnectorDeployment.Endpoint)
	})

	t.Run("test getFinalTimeout", func(t *testing.T) {
		timeout := getFinalTimeout("CreateTask", &Deployment{Endpoint: "localhost:8080", Timeouts: map[string]config.Duration{"CreateTask": {Duration: 1 * time.Millisecond}}})
		assert.Equal(t, 1*time.Millisecond, timeout.Duration)
		timeout = getFinalTimeout("GetTask", &Deployment{Endpoint: "localhost:8080", Timeouts: map[string]config.Duration{"GetTask": {Duration: 1 * time.Millisecond}}})
		assert.Equal(t, 1*time.Millisecond, timeout.Duration)
		timeout = getFinalTimeout("DeleteTask", &Deployment{Endpoint: "localhost:8080", DefaultTimeout: config.Duration{Duration: 10 * time.Second}})
		assert.Equal(t, 10*time.Second, timeout.Duration)
		timeout = getFinalTimeout("ExecuteTaskSync", &Deployment{Endpoint: "localhost:8080", Timeouts: map[string]config.Duration{"ExecuteTaskSync": {Duration: 1 * time.Millisecond}}})
		assert.Equal(t, 1*time.Millisecond, timeout.Duration)
	})

	t.Run("test getFinalContext", func(t *testing.T) {

		ctx, _ := getFinalContext(context.TODO(), "CreateTask", &Deployment{Endpoint: "localhost:8080", Timeouts: map[string]config.Duration{"CreateTask": {Duration: 1 * time.Millisecond}}})
		assert.NotEqual(t, context.TODO(), ctx)

		ctx, _ = getFinalContext(context.TODO(), "GetTask", &Deployment{Endpoint: "localhost:8080", Timeouts: map[string]config.Duration{"GetTask": {Duration: 1 * time.Millisecond}}})
		assert.NotEqual(t, context.TODO(), ctx)

		ctx, _ = getFinalContext(context.TODO(), "DeleteTask", &Deployment{})
		assert.Equal(t, context.TODO(), ctx)

		ctx, _ = getFinalContext(context.TODO(), "ExecuteTaskSync", &Deployment{Endpoint: "localhost:8080", Timeouts: map[string]config.Duration{"ExecuteTaskSync": {Duration: 10 * time.Second}}})
		assert.NotEqual(t, context.TODO(), ctx)
	})

	t.Run("test TaskExecution_UNDEFINED Status", func(t *testing.T) {
		taskContext := new(webapiPlugin.StatusContext)
		taskContext.On("Resource").Return(ResourceWrapper{
			Phase:    flyteIdlCore.TaskExecution_UNDEFINED,
			Outputs:  nil,
			Message:  "",
			LogLinks: []*flyteIdlCore.TaskLog{{Uri: "http://localhost:3000/log", Name: "Log Link"}},
		})

		mockTaskMetadata := &pluginCoreMocks.TaskExecutionMetadata{}
		mockTaskMetadata.On("GetTaskExecutionID").Return(&pluginCoreMocks.TaskExecutionID{})
		taskContext.On("TaskExecutionMetadata").Return(mockTaskMetadata)

		phase, err := plugin.Status(context.Background(), taskContext)
		assert.NotNil(t, err)
		assert.Equal(t, pluginsCore.PhaseUndefined, phase.Phase())
	})

	t.Run("test TaskExecution_QUEUED Status", func(t *testing.T) {
		taskContext := new(webapiPlugin.StatusContext)
		taskContext.On("Resource").Return(ResourceWrapper{
			Phase:    flyteIdlCore.TaskExecution_QUEUED,
			Outputs:  nil,
			Message:  "",
			LogLinks: []*flyteIdlCore.TaskLog{{Uri: "http://localhost:3000/log", Name: "Log Link"}},
		})

		mockTaskMetadata := &pluginCoreMocks.TaskExecutionMetadata{}
		mockTaskMetadata.On("GetTaskExecutionID").Return(&pluginCoreMocks.TaskExecutionID{})
		taskContext.On("TaskExecutionMetadata").Return(mockTaskMetadata)

		phase, err := plugin.Status(context.Background(), taskContext)
		assert.NoError(t, err)
		assert.Equal(t, pluginsCore.PhaseQueued, phase.Phase())
	})

	t.Run("test TaskExecution_WAITING_FOR_RESOURCES Status", func(t *testing.T) {
		taskContext := new(webapiPlugin.StatusContext)
		taskContext.On("Resource").Return(ResourceWrapper{
			Phase:    flyteIdlCore.TaskExecution_WAITING_FOR_RESOURCES,
			Outputs:  nil,
			Message:  "",
			LogLinks: []*flyteIdlCore.TaskLog{{Uri: "http://localhost:3000/log", Name: "Log Link"}},
		})

		mockTaskMetadata := &pluginCoreMocks.TaskExecutionMetadata{}
		mockTaskMetadata.On("GetTaskExecutionID").Return(&pluginCoreMocks.TaskExecutionID{})
		taskContext.On("TaskExecutionMetadata").Return(mockTaskMetadata)

		phase, err := plugin.Status(context.Background(), taskContext)
		assert.NoError(t, err)
		assert.Equal(t, pluginsCore.PhaseWaitingForResources, phase.Phase())
	})

	t.Run("test TaskExecution_INITIALIZING Status", func(t *testing.T) {
		taskContext := new(webapiPlugin.StatusContext)
		taskContext.On("Resource").Return(ResourceWrapper{
			Phase:    flyteIdlCore.TaskExecution_INITIALIZING,
			Outputs:  nil,
			Message:  "",
			LogLinks: []*flyteIdlCore.TaskLog{{Uri: "http://localhost:3000/log", Name: "Log Link"}},
		})

		mockTaskMetadata := &pluginCoreMocks.TaskExecutionMetadata{}
		mockTaskMetadata.On("GetTaskExecutionID").Return(&pluginCoreMocks.TaskExecutionID{})
		taskContext.On("TaskExecutionMetadata").Return(mockTaskMetadata)

		phase, err := plugin.Status(context.Background(), taskContext)
		assert.NoError(t, err)
		assert.Equal(t, pluginsCore.PhaseInitializing, phase.Phase())
	})

	t.Run("test TaskExecution_RUNNING Status", func(t *testing.T) {
		taskContext := new(webapiPlugin.StatusContext)
		taskContext.On("Resource").Return(ResourceWrapper{
			Phase:    flyteIdlCore.TaskExecution_RUNNING,
			Outputs:  nil,
			Message:  "",
			LogLinks: []*flyteIdlCore.TaskLog{{Uri: "http://localhost:3000/log", Name: "Log Link"}},
		})

		mockTaskMetadata := &pluginCoreMocks.TaskExecutionMetadata{}
		mockTaskMetadata.On("GetTaskExecutionID").Return(&pluginCoreMocks.TaskExecutionID{})
		taskContext.On("TaskExecutionMetadata").Return(mockTaskMetadata)

		phase, err := plugin.Status(context.Background(), taskContext)
		assert.NoError(t, err)
		assert.Equal(t, pluginsCore.PhaseRunning, phase.Phase())
	})

	t.Run("test TaskExecution_ABORTED Status", func(t *testing.T) {
		taskContext := new(webapiPlugin.StatusContext)
		taskContext.On("Resource").Return(ResourceWrapper{
			Phase:    flyteIdlCore.TaskExecution_ABORTED,
			Outputs:  nil,
			Message:  "",
			LogLinks: []*flyteIdlCore.TaskLog{{Uri: "http://localhost:3000/log", Name: "Log Link"}},
		})

		mockTaskMetadata := &pluginCoreMocks.TaskExecutionMetadata{}
		mockTaskMetadata.On("GetTaskExecutionID").Return(&pluginCoreMocks.TaskExecutionID{})
		taskContext.On("TaskExecutionMetadata").Return(mockTaskMetadata)

		phase, err := plugin.Status(context.Background(), taskContext)
		assert.NoError(t, err)
		assert.Equal(t, pluginsCore.PhasePermanentFailure, phase.Phase())
	})

	t.Run("test TaskExecution_FAILED Status", func(t *testing.T) {
		taskContext := new(webapiPlugin.StatusContext)
		taskContext.On("Resource").Return(ResourceWrapper{
			Phase:    flyteIdlCore.TaskExecution_FAILED,
			Outputs:  nil,
			Message:  "boom",
			LogLinks: []*flyteIdlCore.TaskLog{{Uri: "http://localhost:3000/log", Name: "Log Link"}},
		})

		mockTaskMetadata := &pluginCoreMocks.TaskExecutionMetadata{}
		mockTaskMetadata.On("GetTaskExecutionID").Return(&pluginCoreMocks.TaskExecutionID{})
		taskContext.On("TaskExecutionMetadata").Return(mockTaskMetadata)

		phase, err := plugin.Status(context.Background(), taskContext)
		assert.NoError(t, err)
		assert.Equal(t, pluginsCore.PhasePermanentFailure, phase.Phase())
		assert.Equal(t, "failed to run the job: boom", phase.Err().GetMessage())
	})

	t.Run("test TaskExecution_FAILED Status Without Connector Error", func(t *testing.T) {
		taskContext := new(webapiPlugin.StatusContext)
		taskContext.On("Resource").Return(ResourceWrapper{
			Phase:    flyteIdlCore.TaskExecution_FAILED,
			Outputs:  nil,
			Message:  "",
			LogLinks: []*flyteIdlCore.TaskLog{{Uri: "http://localhost:3000/log", Name: "Log Link"}},
		})

		mockTaskMetadata := &pluginCoreMocks.TaskExecutionMetadata{}
		mockTaskMetadata.On("GetTaskExecutionID").Return(&pluginCoreMocks.TaskExecutionID{})
		taskContext.On("TaskExecutionMetadata").Return(mockTaskMetadata)

		phase, err := plugin.Status(context.Background(), taskContext)
		assert.NoError(t, err)
		assert.Equal(t, pluginsCore.PhasePermanentFailure, phase.Phase())
	})

	t.Run("test TaskExecution_RETRYABLE_FAILED Status", func(t *testing.T) {
		taskContext := new(webapiPlugin.StatusContext)
		taskContext.On("Resource").Return(ResourceWrapper{
			Phase:    flyteIdlCore.TaskExecution_RETRYABLE_FAILED,
			Outputs:  nil,
			Message:  "transient",
			LogLinks: []*flyteIdlCore.TaskLog{{Uri: "http://localhost:3000/log", Name: "Log Link"}},
		})

		mockTaskMetadata := &pluginCoreMocks.TaskExecutionMetadata{}
		mockTaskMetadata.On("GetTaskExecutionID").Return(&pluginCoreMocks.TaskExecutionID{})
		taskContext.On("TaskExecutionMetadata").Return(mockTaskMetadata)

		phase, err := plugin.Status(context.Background(), taskContext)
		assert.NoError(t, err)
		assert.Equal(t, pluginsCore.PhaseRetryableFailure, phase.Phase())
		assert.Equal(t, "failed to run the job: transient", phase.Err().GetMessage())
	})

	// Verifies that when the connector plugin recorded an endpoint on the
	// ResourceWrapper, Status surfaces it through TaskInfo.LogContext.Connector
	// so downstream consumers (action events → dataproxy log streaming) can
	// reach the connector directly. See PR flyteorg/flyte#7317.
	t.Run("Status records connector endpoint on LogContext when present", func(t *testing.T) {
		taskContext := new(webapiPlugin.StatusContext)
		taskContext.On("Resource").Return(ResourceWrapper{
			Phase:             flyteIdlCore.TaskExecution_RUNNING,
			LogLinks:          []*flyteIdlCore.TaskLog{{Uri: "http://localhost:3000/log", Name: "Log Link"}},
			ConnectorEndpoint: "batch-job-connector.flytesnacks-development.svc.cluster.local:80",
		})

		mockTaskMetadata := &pluginCoreMocks.TaskExecutionMetadata{}
		mockTaskMetadata.On("GetTaskExecutionID").Return(&pluginCoreMocks.TaskExecutionID{})
		taskContext.On("TaskExecutionMetadata").Return(mockTaskMetadata)

		phase, err := plugin.Status(context.Background(), taskContext)
		assert.NoError(t, err)
		assert.Equal(t, pluginsCore.PhaseRunning, phase.Phase())

		info := phase.Info()
		assert.NotNil(t, info)
		assert.NotNil(t, info.LogContext)
		assert.NotNil(t, info.LogContext.GetConnector())
		assert.Equal(t,
			"batch-job-connector.flytesnacks-development.svc.cluster.local:80",
			info.LogContext.GetConnector().GetEndpoint())
	})

	// Pod-backed tasks (no connector endpoint) must not get a synthetic
	// connector LogContext — the executor's pod-event flow owns LogContext for
	// those.
	t.Run("Status leaves LogContext unset when no connector endpoint", func(t *testing.T) {
		taskContext := new(webapiPlugin.StatusContext)
		taskContext.On("Resource").Return(ResourceWrapper{
			Phase:    flyteIdlCore.TaskExecution_RUNNING,
			LogLinks: []*flyteIdlCore.TaskLog{{Uri: "http://localhost:3000/log", Name: "Log Link"}},
			// ConnectorEndpoint intentionally empty.
		})

		mockTaskMetadata := &pluginCoreMocks.TaskExecutionMetadata{}
		mockTaskMetadata.On("GetTaskExecutionID").Return(&pluginCoreMocks.TaskExecutionID{})
		taskContext.On("TaskExecutionMetadata").Return(mockTaskMetadata)

		phase, err := plugin.Status(context.Background(), taskContext)
		assert.NoError(t, err)
		info := phase.Info()
		assert.NotNil(t, info)
		assert.Nil(t, info.LogContext)
	})
}

func getMockMetadataServiceClient() *connectorMocks.ConnectorMetadataServiceClient {
	mockMetadataServiceClient := new(connectorMocks.ConnectorMetadataServiceClient)
	mockRequest := &connectorPb.ListConnectorsRequest{}
	supportedTaskCategories := make([]*connectorPb.TaskCategory, 3)
	supportedTaskCategories[0] = &connectorPb.TaskCategory{Name: "task1", Version: defaultTaskTypeVersion}
	supportedTaskCategories[1] = &connectorPb.TaskCategory{Name: "task2", Version: defaultTaskTypeVersion}
	supportedTaskCategories[2] = &connectorPb.TaskCategory{Name: "task3", Version: defaultTaskTypeVersion}
	mockResponse := &connectorPb.ListConnectorsResponse{
		Connectors: []*connectorPb.Connector{
			{
				Name:                    "test-agent",
				SupportedTaskCategories: supportedTaskCategories,
			},
		},
	}

	mockMetadataServiceClient.On("ListConnectors", mock.Anything, mockRequest).Return(mockResponse, nil)
	return mockMetadataServiceClient
}

func TestConnectorEnvironment(t *testing.T) {
	request := map[string]string{"REQUEST": "request"}
	defaults := map[string]string{"REQUEST": "default", "TASK": "default", "OTHER": "default"}
	want := map[string]string{"REQUEST": "request", "OTHER": "default"}

	podSpec, err := structpb.NewStruct(map[string]any{"containers": []any{
		map[string]any{"name": "sidecar", "env": []any{map[string]any{"name": "OTHER", "value": "sidecar"}}},
		map[string]any{"name": "primary", "env": []any{map[string]any{"name": "TASK", "value": "task"}}},
	}})
	assert.NoError(t, err)

	for name, tt := range map[string]struct {
		defaults map[string]string
		tmpl     *flyteIdlCore.TaskTemplate
		want     map[string]string
	}{
		"container": {defaults, &flyteIdlCore.TaskTemplate{Target: &flyteIdlCore.TaskTemplate_Container{
			Container: &flyteIdlCore.Container{Env: []*flyteIdlCore.KeyValuePair{{Key: "TASK", Value: "task"}}},
		}}, want},
		"pod": {defaults, &flyteIdlCore.TaskTemplate{
			Target: &flyteIdlCore.TaskTemplate_K8SPod{K8SPod: &flyteIdlCore.K8SPod{PodSpec: podSpec}},
			Config: map[string]string{flytek8s.PrimaryContainerKey: "primary"},
		}, want},
		"no container": {defaults, &flyteIdlCore.TaskTemplate{}, map[string]string{
			"REQUEST": "request", "TASK": "default", "OTHER": "default",
		}},
		"no defaults": {nil, &flyteIdlCore.TaskTemplate{}, request},
	} {
		t.Run(name, func(t *testing.T) {
			meta := pluginCoreMocks.NewTaskExecutionMetadata(t)
			meta.EXPECT().GetEnvironmentVariables().Return(request)
			meta.EXPECT().GetDefaultEnvironmentVariables().Return(tt.defaults)

			assert.Equal(t, tt.want, connectorEnvironment(meta, tt.tmpl))
			assert.Equal(t, map[string]string{"REQUEST": "request"}, request)
			assert.Len(t, defaults, 3)
		})
	}
}

func TestInitializeConnectorRegistry(t *testing.T) {
	connectorClients := make(map[string]connectorPb.AsyncConnectorServiceClient)
	connectorMetadataClients := make(map[string]connectorPb.ConnectorMetadataServiceClient)
	client := &connectorMocks.AsyncConnectorServiceClient{}
	connectorClients[defaultConnectorEndpoint] = client
	connectorMetadataClients[defaultConnectorEndpoint] = getMockMetadataServiceClient()

	cs := &ClientSet{
		asyncConnectorClients:    connectorClients,
		connectorMetadataClients: connectorMetadataClients,
	}

	cfg := defaultConfig
	cfg.ConnectorDeployments = map[string]*Deployment{"custom_connector": {Endpoint: defaultConnectorEndpoint}}
	cfg.ConnectorForTaskTypes = map[string]string{"task1": "connector-deployment-1", "task2": "connector-deployment-2"}
	err := SetConfig(&cfg)
	assert.NoError(t, err)

	connectorRegistry := getConnectorRegistry(context.Background(), cs)
	connectorRegistryKeys := maps.Keys(connectorRegistry)
	supportTaskTypes := []string{"task1", "task2", "task3", "task_type_3", "task_type_4"}
	var expectedKeys []RegistryKey
	for _, taskType := range supportTaskTypes {
		expectedKeys = append(expectedKeys, RegistryKey{taskTypeName: taskType, taskTypeVersion: defaultTaskTypeVersion})
	}

	for _, key := range expectedKeys {
		assert.Contains(t, connectorRegistryKeys, key)
	}
}

func TestResourceWrapper_IsTerminal(t *testing.T) {
	cases := []struct {
		phase    flyteIdlCore.TaskExecution_Phase
		terminal bool
	}{
		{flyteIdlCore.TaskExecution_UNDEFINED, false},
		{flyteIdlCore.TaskExecution_QUEUED, false},
		{flyteIdlCore.TaskExecution_RUNNING, false},
		{flyteIdlCore.TaskExecution_SUCCEEDED, true},
		{flyteIdlCore.TaskExecution_FAILED, true},
		{flyteIdlCore.TaskExecution_RETRYABLE_FAILED, true},
		{flyteIdlCore.TaskExecution_ABORTED, true},
		{flyteIdlCore.TaskExecution_INITIALIZING, false},
		{flyteIdlCore.TaskExecution_WAITING_FOR_RESOURCES, false},
	}

	for _, tc := range cases {
		t.Run(tc.phase.String(), func(t *testing.T) {
			r := ResourceWrapper{Phase: tc.phase}
			assert.Equal(t, tc.terminal, r.IsTerminal())
		})
	}
}

func TestSetSupportedTaskType(t *testing.T) {
	ctx := context.TODO()
	svc := &ConnectorService{}

	svc.SetSupportedTaskType(ctx, []string{"snowflake", "bigquery", "snowflake"})
	assert.True(t, svc.ContainTaskType("snowflake"))
	assert.True(t, svc.ContainTaskType("bigquery"))
	assert.False(t, svc.ContainTaskType("databricks"))
	assert.Equal(t, []string{"bigquery", "snowflake"}, svc.supportedTaskTypes)

	// same set in a different order with duplicates normalizes to the same value
	svc.SetSupportedTaskType(ctx, []string{"bigquery", "snowflake", "bigquery"})
	assert.Equal(t, []string{"bigquery", "snowflake"}, svc.supportedTaskTypes)

	svc.SetSupportedTaskType(ctx, []string{"bigquery"})
	assert.False(t, svc.ContainTaskType("snowflake"))
	assert.True(t, svc.ContainTaskType("bigquery"))

	svc.SetSupportedTaskType(ctx, nil)
	assert.False(t, svc.ContainTaskType("bigquery"))
}
