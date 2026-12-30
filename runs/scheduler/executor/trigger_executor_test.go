package executor

import (
	"context"
	"errors"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/common"
	taskpb "github.com/flyteorg/flyte/v2/gen/go/flyteidl2/task"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/workflow"
	workflowMocks "github.com/flyteorg/flyte/v2/gen/go/flyteidl2/workflow/workflowconnect/mocks"
	"github.com/flyteorg/flyte/v2/runs/repository/models"
)

func TestExecuteCallsInjectedRunService(t *testing.T) {
	ctx := t.Context()
	runs := workflowMocks.NewRunServiceHandler(t)
	trigger := &models.Trigger{Project: "p", Domain: "d", TaskName: "job", Name: "nightly"}
	fireTime := time.Date(2026, 11, 17, 0, 0, 0, 0, time.UTC)
	runs.EXPECT().CreateRun(ctx, mock.Anything).
		Run(func(_ context.Context, req *connect.Request[workflow.CreateRunRequest]) {
			require.Equal(t, runName(trigger, fireTime), req.Msg.GetRunId().GetName())
			require.Equal(t, trigger.Name, req.Msg.GetTriggerName().GetName())
			require.Equal(t, workflow.RunSource_RUN_SOURCE_SCHEDULE_TRIGGER, req.Msg.GetSource())
			require.Equal(t, fireTime, req.Msg.GetRunStartTime().AsTime())
		}).Return(connect.NewResponse(&workflow.CreateRunResponse{}), nil).Once()

	require.NoError(t, NewTriggerExecutor(runs, 1, 1).Execute(ctx, trigger, fireTime))
}

func triggerWithConcurrencyLimit(t *testing.T, limit uint32) *models.Trigger {
	spec, err := proto.Marshal(&taskpb.TriggerAutomationSpec{
		Type:              taskpb.TriggerAutomationSpecType_TYPE_SCHEDULE,
		Automation:        &taskpb.TriggerAutomationSpec_Schedule{Schedule: &taskpb.Schedule{Expression: &taskpb.Schedule_Rate{Rate: &taskpb.FixedRate{Value: 1, Unit: taskpb.FixedRateUnit_FIXED_RATE_UNIT_MINUTE}}}},
		ConcurrencyPolicy: &taskpb.ConcurrencyPolicy{Max: limit, Behavior: taskpb.ConcurrencyLimitBehavior_CONCURRENCY_LIMIT_BEHAVIOR_SKIP},
	})
	require.NoError(t, err)
	return &models.Trigger{Project: "p", Domain: "d", TaskName: "job", Name: "nightly", AutomationSpec: spec}
}

func expectActiveRuns(t *testing.T, runs *workflowMocks.RunServiceHandler, trigger *models.Trigger, limit uint32, active int) {
	runs.EXPECT().ListRuns(mock.Anything, mock.Anything).
		RunAndReturn(func(_ context.Context, req *connect.Request[workflow.ListRunsRequest]) (*connect.Response[workflow.ListRunsResponse], error) {
			require.NoError(t, req.Msg.Validate())
			require.True(t, proto.Equal(&common.TriggerName{
				Project: trigger.Project, Domain: trigger.Domain, TaskName: trigger.TaskName, Name: trigger.Name,
			}, req.Msg.GetTriggerName()))
			require.Equal(t, limit, req.Msg.GetRequest().GetLimit())
			require.Len(t, req.Msg.GetRequest().GetFilters(), 1)
			filter := req.Msg.GetRequest().GetFilters()[0]
			require.Equal(t, common.Filter_VALUE_IN, filter.GetFunction())
			require.Equal(t, "phase", filter.GetField())
			require.ElementsMatch(t, []string{"0", "1", "2", "3", "4", "9"}, filter.GetValues())
			resp := &workflow.ListRunsResponse{}
			for i := 0; i < active; i++ {
				resp.Runs = append(resp.Runs, &workflow.Run{})
			}
			return connect.NewResponse(resp), nil
		}).Once()
}

func TestExecuteSkipsWhenConcurrencyLimitReached(t *testing.T) {
	runs := workflowMocks.NewRunServiceHandler(t)
	trigger := triggerWithConcurrencyLimit(t, 2)
	expectActiveRuns(t, runs, trigger, 2, 2)

	// No CreateRun expectation: the mock fails the test if a run is created.
	require.NoError(t, NewTriggerExecutor(runs, 1, 1).Execute(t.Context(), trigger, time.Now()))
}

func TestExecuteFiresWhenBelowConcurrencyLimit(t *testing.T) {
	runs := workflowMocks.NewRunServiceHandler(t)
	trigger := triggerWithConcurrencyLimit(t, 2)
	expectActiveRuns(t, runs, trigger, 2, 1)
	runs.EXPECT().CreateRun(mock.Anything, mock.Anything).
		Return(connect.NewResponse(&workflow.CreateRunResponse{}), nil).Once()

	require.NoError(t, NewTriggerExecutor(runs, 1, 1).Execute(t.Context(), trigger, time.Now()))
}

func TestExecuteWithoutConcurrencyLimitDoesNotListRuns(t *testing.T) {
	runs := workflowMocks.NewRunServiceHandler(t)
	trigger := triggerWithConcurrencyLimit(t, 0)
	runs.EXPECT().CreateRun(mock.Anything, mock.Anything).
		Return(connect.NewResponse(&workflow.CreateRunResponse{}), nil).Once()

	require.NoError(t, NewTriggerExecutor(runs, 1, 1).Execute(t.Context(), trigger, time.Now()))
}

func TestExecuteReturnsErrorWhenActiveRunsCannotBeCounted(t *testing.T) {
	runs := workflowMocks.NewRunServiceHandler(t)
	trigger := triggerWithConcurrencyLimit(t, 1)
	runs.EXPECT().ListRuns(mock.Anything, mock.Anything).
		Return(nil, connect.NewError(connect.CodeUnavailable, errors.New("db down"))).Once()

	err := NewTriggerExecutor(runs, 1, 1).Execute(t.Context(), trigger, time.Now())
	require.ErrorContains(t, err, "db down")
}
