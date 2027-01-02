package connector

import (
	"bytes"
	"context"
	"encoding/gob"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"golang.org/x/exp/maps"

	connectorPb "github.com/flyteorg/flyte/v2/gen/go/flyteidl2/connector"

	pluginsCore "github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/core"
	pluginCoreMocks "github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/core/mocks"
	ioMocks "github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/io/mocks"
	"github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/secret"
	webapiPlugin "github.com/flyteorg/flyte/v2/flyteplugins/go/tasks/pluginmachinery/webapi/mocks"
	"github.com/flyteorg/flyte/v2/flytestdlib/config"
	"github.com/flyteorg/flyte/v2/flytestdlib/storage"
	"github.com/flyteorg/flyte/v2/flytestdlib/utils"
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

// The connector needs the secret values on every call, but the resource meta is saved in the TaskAction status and
// logged, so it may only hold the secrets' IDs.
func TestConnectionSecrets(t *testing.T) {
	ctx := context.Background()
	const secretValue = "s3cr3t-value"
	secretID := secret.EncodeSecretName("flyte", "development", "p1", "snowflake-key")
	secretManager := &pluginCoreMocks.SecretManager{}
	secretManager.On("Get", mock.Anything, secretID).Return(secretValue, nil)

	custom, err := utils.MarshalPbToStruct(&flyteIdlCore.Connection{
		Secrets: map[string]string{"private_key": "snowflake-key"},
		Configs: map[string]string{"account": "acme"},
	})
	require.NoError(t, err)
	taskReader := &pluginCoreMocks.TaskReader{}
	taskReader.On("Read", mock.Anything).Return(&flyteIdlCore.TaskTemplate{Type: "spark", Custom: custom}, nil)
	inputReader := &ioMocks.InputReader{}
	inputReader.On("Get", mock.Anything).Return(nil, nil)
	outputWriter := &ioMocks.OutputWriter{}
	outputWriter.On("GetOutputPrefixPath").Return(storage.DataReference("s3://bucket/out"))
	taskMetadata := &pluginCoreMocks.TaskExecutionMetadata{}
	taskMetadata.On("GetLabels").Return(map[string]string{
		secret.OrganizationLabel: "flyte", secret.DomainLabel: "development", secret.ProjectLabel: "p1"})
	taskMetadata.On("GetTaskExecutionID").Return(func() pluginsCore.TaskExecutionID {
		id := &pluginCoreMocks.TaskExecutionID{}
		id.On("GetID").Return(&flyteIdlCore.TaskExecutionIdentifier{})
		return id
	}())
	taskMetadata.On("GetNamespace").Return("ns")
	taskMetadata.On("GetAnnotations").Return(map[string]string{})
	taskMetadata.On("GetK8sServiceAccount").Return("")
	taskMetadata.On("GetEnvironmentVariables").Return(map[string]string{})
	taskMetadata.On("GetSecurityContext").Return(&flyteIdlCore.SecurityContext{})
	taskCtx := &webapiPlugin.TaskExecutionContextReader{}
	taskCtx.On("TaskReader").Return(taskReader)
	taskCtx.On("InputReader").Return(inputReader)
	taskCtx.On("OutputWriter").Return(outputWriter)
	taskCtx.On("TaskExecutionMetadata").Return(taskMetadata)
	taskCtx.On("SecretManager").Return(secretManager)

	wantConnection := func(c *flyteIdlCore.Connection) bool {
		return c.GetSecrets()["private_key"] == secretValue && c.GetConfigs()["account"] == "acme"
	}
	client := connectorMocks.NewAsyncConnectorServiceClient(t)
	client.On("CreateTask", mock.Anything, mock.MatchedBy(func(r *connectorPb.CreateTaskRequest) bool { return wantConnection(r.GetConnection()) })).
		Return(&connectorPb.CreateTaskResponse{ResourceMeta: []byte("job-1")}, nil)
	client.On("GetTask", mock.Anything, mock.MatchedBy(func(r *connectorPb.GetTaskRequest) bool { return wantConnection(r.GetConnection()) })).
		Return(&connectorPb.GetTaskResponse{Resource: &connectorPb.Resource{Phase: flyteIdlCore.TaskExecution_RUNNING}}, nil)
	client.On("DeleteTask", mock.Anything, mock.MatchedBy(func(r *connectorPb.DeleteTaskRequest) bool { return wantConnection(r.GetConnection()) })).
		Return(&connectorPb.DeleteTaskResponse{}, nil)

	cfg := defaultConfig
	plugin := &Plugin{
		cfg:           &cfg,
		cs:            &ClientSet{asyncConnectorClients: map[string]connectorPb.AsyncConnectorServiceClient{defaultConnectorEndpoint: client}},
		registry:      Registry{{taskTypeName: "spark", taskTypeVersion: defaultTaskTypeVersion}: {ConnectorDeployment: &Deployment{Endpoint: defaultConnectorEndpoint}}},
		secretManager: secretManager,
	}

	meta, _, err := plugin.Create(ctx, taskCtx)
	require.NoError(t, err)

	var state bytes.Buffer
	require.NoError(t, gob.NewEncoder(&state).Encode(meta))
	assert.NotContains(t, state.String(), secretValue, "saved in the TaskAction status")
	assert.NotContains(t, fmt.Sprintf("%v", meta), secretValue, "logged by the webapi launcher")

	// Get and Delete run with the meta read back from the saved state.
	var saved ResourceMetaWrapper
	require.NoError(t, gob.NewDecoder(&state).Decode(&saved))
	getCtx := &webapiPlugin.GetContext{}
	getCtx.On("ResourceMeta").Return(saved)
	_, err = plugin.Get(ctx, getCtx)
	require.NoError(t, err)
	deleteCtx := &webapiPlugin.DeleteContext{}
	deleteCtx.On("ResourceMeta").Return(saved)
	require.NoError(t, plugin.Delete(ctx, deleteCtx))
}
