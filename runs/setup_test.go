package runs

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"connectrpc.com/connect"
	"github.com/getsentry/sentry-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/flyteorg/flyte/v2/flytestdlib/app"
	"github.com/flyteorg/flyte/v2/flytestdlib/sentryutils"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/common"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/core"
	taskpb "github.com/flyteorg/flyte/v2/gen/go/flyteidl2/task"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/task/taskconnect"
	"github.com/flyteorg/flyte/v2/runs/repository/interfaces"
)

type stubTaskService struct {
	taskconnect.UnimplementedTaskServiceHandler
	err error
}

func (s *stubTaskService) DeployTask(context.Context, *connect.Request[taskpb.DeployTaskRequest]) (*connect.Response[taskpb.DeployTaskResponse], error) {
	if s.err != nil {
		return nil, s.err
	}
	return connect.NewResponse(&taskpb.DeployTaskResponse{}), nil
}

// newTestClient serves svc behind the same interceptor chain Setup installs.
func newTestClient(t *testing.T, svc taskconnect.TaskServiceHandler) taskconnect.TaskServiceClient {
	t.Helper()
	mux := http.NewServeMux()
	path, handler := taskconnect.NewTaskServiceHandler(svc, app.ConnectHandlerOptions(
		sentryutils.Interceptor(sentryOperations),
		deployTriggerInterceptor(),
	))
	mux.Handle(path, handler)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return taskconnect.NewTaskServiceClient(srv.Client(), srv.URL)
}

// bindMockTransport swaps in a Sentry client whose events the test can read.
func bindMockTransport(t *testing.T) *sentry.MockTransport {
	t.Helper()
	transport := &sentry.MockTransport{}
	client, err := sentry.NewClient(sentry.ClientOptions{
		Dsn:       "https://key@example.invalid/1",
		Transport: transport,
	})
	require.NoError(t, err)
	hub := sentry.CurrentHub()
	previous := hub.Client()
	hub.BindClient(client)
	t.Cleanup(func() { hub.BindClient(previous) })
	return transport
}

func validDeployTaskRequest() *taskpb.DeployTaskRequest {
	return &taskpb.DeployTaskRequest{
		TaskId: &taskpb.TaskIdentifier{Org: "org", Project: "project", Domain: "dev", Name: "task", Version: "v1"},
		Spec:   &taskpb.TaskSpec{TaskTemplate: &core.TaskTemplate{}},
		Triggers: []*taskpb.TaskTrigger{
			{Name: "nightly", Spec: &taskpb.TaskTriggerSpec{}},
			{Name: "on-merge", Spec: &taskpb.TaskTriggerSpec{}},
		},
	}
}

func TestDeployTaskRejectsInvalidRequest(t *testing.T) {
	transport := bindMockTransport(t)
	client := newTestClient(t, &stubTaskService{})
	req := validDeployTaskRequest()
	req.TaskId.Project = ""

	_, err := client.DeployTask(context.Background(), connect.NewRequest(req))
	var rpcErr *connect.Error
	require.ErrorAs(t, err, &rpcErr)
	assert.Equal(t, connect.CodeInvalidArgument, rpcErr.Code())
	require.NotEmpty(t, rpcErr.Details())
	assert.Equal(t, "buf.validate.Violations", rpcErr.Details()[0].Type())
	assert.Empty(t, transport.Events())
}

// The interceptors must never change what the caller sees.
func TestDeployTaskInterceptorsArePassThrough(t *testing.T) {
	bindMockTransport(t)
	client := newTestClient(t, &stubTaskService{})

	resp, err := client.DeployTask(context.Background(), connect.NewRequest(validDeployTaskRequest()))
	require.NoError(t, err)
	assert.NotNil(t, resp)
}

// A server-side failure is worth an exception; a client-caused one is not.
func TestDeployTaskReportsOnlyServerSideFailures(t *testing.T) {
	for name, tc := range map[string]struct {
		code       connect.Code
		wantEvents int
	}{
		"internal":         {connect.CodeInternal, 1},
		"unknown":          {connect.CodeUnknown, 1},
		"invalid argument": {connect.CodeInvalidArgument, 0},
		"not found":        {connect.CodeNotFound, 0},
	} {
		t.Run(name, func(t *testing.T) {
			transport := bindMockTransport(t)
			client := newTestClient(t, &stubTaskService{
				err: connect.NewError(tc.code, errors.New("boom")),
			})

			_, err := client.DeployTask(context.Background(), connect.NewRequest(validDeployTaskRequest()))
			require.Error(t, err)
			assert.Len(t, transport.Events(), tc.wantEvents)
		})
	}
}

// The operation names have to match the ones flyte-sdk emits, or the two
// sides of the same counter do not line up.
func TestSentryOperationNamesMatchSDK(t *testing.T) {
	assert.Equal(t, map[string]string{
		"/flyteidl2.workflow.RunService/CreateRun":        "create_run",
		"/flyteidl2.task.TaskService/DeployTask":          "deploy_task",
		"/flyteidl2.trigger.TriggerService/DeployTrigger": "deploy_trigger",
	}, sentryOperations)
}

func TestActiveGauges(t *testing.T) {
	key := func(phase common.ActionPhase, isRoot bool) interfaces.PhaseKey {
		return interfaces.PhaseKey{Phase: int32(phase), IsRoot: isRoot}
	}

	for _, tc := range []struct {
		desc   string
		counts map[interfaces.PhaseKey]int64
		want   map[string]float64
	}{
		{
			desc: "runs are root actions, actions are all of them",
			counts: map[interfaces.PhaseKey]int64{
				key(common.ActionPhase_ACTION_PHASE_RUNNING, true):  2,
				key(common.ActionPhase_ACTION_PHASE_PAUSED, true):   1,
				key(common.ActionPhase_ACTION_PHASE_QUEUED, false):  3,
				key(common.ActionPhase_ACTION_PHASE_RUNNING, false): 4,
			},
			want: map[string]float64{activeRunsGauge: 3, activeActionsGauge: 10},
		},
		{
			desc: "only child actions",
			counts: map[interfaces.PhaseKey]int64{
				key(common.ActionPhase_ACTION_PHASE_QUEUED, false): 5,
			},
			want: map[string]float64{activeRunsGauge: 0, activeActionsGauge: 5},
		},
		{
			desc:   "empty counts report explicit zeros",
			counts: map[interfaces.PhaseKey]int64{},
			want:   map[string]float64{activeRunsGauge: 0, activeActionsGauge: 0},
		},
		{
			desc:   "nil counts report explicit zeros",
			counts: nil,
			want:   map[string]float64{activeRunsGauge: 0, activeActionsGauge: 0},
		},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			assert.Equal(t, tc.want, activeGauges(tc.counts))
		})
	}
}
