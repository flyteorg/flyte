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

	"github.com/flyteorg/flyte/v2/flytestdlib/sentryutils"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/common"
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
	path, handler := taskconnect.NewTaskServiceHandler(svc, connect.WithInterceptors(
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

// The interceptors must never change what the caller sees.
func TestDeployTaskInterceptorsArePassThrough(t *testing.T) {
	bindMockTransport(t)
	client := newTestClient(t, &stubTaskService{})

	resp, err := client.DeployTask(context.Background(), connect.NewRequest(&taskpb.DeployTaskRequest{
		Triggers: []*taskpb.TaskTrigger{{Name: "nightly"}, {Name: "on-merge"}},
	}))
	require.NoError(t, err)
	assert.NotNil(t, resp)
}

func TestDeployTaskNeverReportsErrors(t *testing.T) {
	for name, code := range map[string]connect.Code{
		"internal":         connect.CodeInternal,
		"unknown":          connect.CodeUnknown,
		"data loss":        connect.CodeDataLoss,
		"invalid argument": connect.CodeInvalidArgument,
	} {
		t.Run(name, func(t *testing.T) {
			transport := bindMockTransport(t)
			client := newTestClient(t, &stubTaskService{
				err: connect.NewError(code, errors.New("boom")),
			})

			_, err := client.DeployTask(context.Background(), connect.NewRequest(&taskpb.DeployTaskRequest{}))
			require.Error(t, err)
			assert.Empty(t, transport.Events())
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
