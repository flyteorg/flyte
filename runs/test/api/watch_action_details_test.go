package api

import (
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/common"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/core"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/task"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/workflow"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/workflow/workflowconnect"
)

// createTestAction sets up a run and action in the DB via the InternalRunService API.
func createTestAction(
	t *testing.T,
	ctx context.Context,
	internalClient workflowconnect.InternalRunServiceClient,
	runID *common.RunIdentifier,
	actionName string,
	taskSpec *task.TaskSpec,
) {
	t.Helper()
	actionID := &common.ActionIdentifier{Run: runID, Name: actionName}

	_, err := internalClient.RecordAction(ctx, connect.NewRequest(&workflow.RecordActionRequest{
		ActionId: actionID,
		Spec: &workflow.RecordActionRequest_Task{
			Task: &workflow.TaskAction{
				Spec: taskSpec,
			},
		},
	}))
	require.NoError(t, err)
}

// recordActionEvent records a single action event via the InternalRunService API.
func recordActionEvent(
	t *testing.T,
	ctx context.Context,
	internalClient workflowconnect.InternalRunServiceClient,
	event *workflow.ActionEvent,
) {
	t.Helper()
	_, err := internalClient.RecordActionEvents(ctx, connect.NewRequest(&workflow.RecordActionEventsRequest{
		Events: []*workflow.ActionEvent{event},
	}))
	require.NoError(t, err)
}

func TestWatchActionDetails_StreamedUpdateIncludesFullDetails(t *testing.T) {
	t.Cleanup(func() { cleanupTestDB(t) })

	ctx := context.Background()
	httpClient := newClient()
	runClient := workflowconnect.NewRunServiceClient(httpClient, endpoint)
	internalClient := workflowconnect.NewInternalRunServiceClient(httpClient, endpoint)

	runID := &common.RunIdentifier{
		Org:     testOrg,
		Project: testProject,
		Domain:  testDomain,
		Name:    "r" + uniqueString(),
	}
	actionName := "action-1"
	actionID := &common.ActionIdentifier{Run: runID, Name: actionName}

	taskSpecProto := &task.TaskSpec{
		TaskTemplate: &core.TaskTemplate{
			Type: "python",
		},
	}
	createTestAction(t, ctx, internalClient, runID, actionName, taskSpecProto)

	// Record a RUNNING event
	now := time.Now()
	recordActionEvent(t, ctx, internalClient, &workflow.ActionEvent{
		Id:          actionID,
		Attempt:     0,
		Phase:       common.ActionPhase_ACTION_PHASE_RUNNING,
		Version:     0,
		UpdatedTime: timestamppb.New(now),
		LogInfo: []*core.TaskLog{
			{Name: "log-1", Uri: "s3://logs/1"},
		},
	})

	// Start watching
	watchCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	stream, err := runClient.WatchActionDetails(watchCtx, connect.NewRequest(&workflow.WatchActionDetailsRequest{
		ActionId: actionID,
	}))
	require.NoError(t, err)
	defer stream.Close()

	// First message: initial state
	require.True(t, stream.Receive())
	initial := stream.Msg().Details
	require.NotNil(t, initial)

	// Verify initial includes task spec
	assert.NotNil(t, initial.GetTask(), "initial should include task spec")
	assert.Equal(t, "python", initial.GetTask().GetTaskTemplate().GetType())

	// Verify initial includes attempts
	assert.NotEmpty(t, initial.Attempts, "initial should include attempts")
	assert.Equal(t, common.ActionPhase_ACTION_PHASE_RUNNING, initial.Attempts[0].Phase)
}

func TestWatchActionDetails_StreamedUpdateIncludesErrorInfo(t *testing.T) {
	t.Cleanup(func() { cleanupTestDB(t) })

	ctx := context.Background()
	httpClient := newClient()
	runClient := workflowconnect.NewRunServiceClient(httpClient, endpoint)
	internalClient := workflowconnect.NewInternalRunServiceClient(httpClient, endpoint)

	runID := &common.RunIdentifier{
		Org:     testOrg,
		Project: testProject,
		Domain:  testDomain,
		Name:    "r" + uniqueString(),
	}
	actionName := "action-1"
	actionID := &common.ActionIdentifier{Run: runID, Name: actionName}

	createTestAction(t, ctx, internalClient, runID, actionName, nil)

	// Update action status to FAILED
	_, err := internalClient.UpdateActionStatus(ctx, connect.NewRequest(&workflow.UpdateActionStatusRequest{
		ActionId: actionID,
		Status: &workflow.ActionStatus{
			Phase:    common.ActionPhase_ACTION_PHASE_FAILED,
			Attempts: 1,
		},
	}))
	require.NoError(t, err)

	// Record a FAILED event with error info (attempt is 1-indexed to match status.Attempts)
	now := time.Now()
	recordActionEvent(t, ctx, internalClient, &workflow.ActionEvent{
		Id:      actionID,
		Attempt: 1,
		Phase:   common.ActionPhase_ACTION_PHASE_FAILED,
		Version: 0,
		ErrorInfo: &workflow.ErrorInfo{
			Message: "task failed with OOM",
			Kind:    workflow.ErrorInfo_KIND_SYSTEM,
		},
		UpdatedTime: timestamppb.New(now),
	})

	// Start watching
	watchCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	stream, err := runClient.WatchActionDetails(watchCtx, connect.NewRequest(&workflow.WatchActionDetailsRequest{
		ActionId: actionID,
	}))
	require.NoError(t, err)
	defer stream.Close()

	// First message: initial state should include error info
	require.True(t, stream.Receive())
	initial := stream.Msg().Details
	require.NotNil(t, initial)
	assert.NotNil(t, initial.GetErrorInfo())
	assert.Equal(t, "task failed with OOM", initial.GetErrorInfo().GetMessage())
}

func TestWatchActionDetails_GetActionNotFound(t *testing.T) {
	t.Cleanup(func() { cleanupTestDB(t) })

	ctx := context.Background()
	httpClient := newClient()
	runClient := workflowconnect.NewRunServiceClient(httpClient, endpoint)

	// Request details for an action that doesn't exist
	watchCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	stream, err := runClient.WatchActionDetails(watchCtx, connect.NewRequest(&workflow.WatchActionDetailsRequest{
		ActionId: &common.ActionIdentifier{
			Run: &common.RunIdentifier{
				Org:     testOrg,
				Project: testProject,
				Domain:  testDomain,
				Name:    "nonexistent-run",
			},
			Name: "nonexistent-action",
		},
	}))
	require.NoError(t, err)
	defer stream.Close()

	// Should fail on first receive since action doesn't exist
	assert.False(t, stream.Receive())
	assert.Error(t, stream.Err())
}

// TestWatchActionDetails_StaysOpenAcrossTimeoutRetry covers the #7910 review
// finding: a timed-out attempt emits a terminal TIMED_OUT event for attempt N
// before the action restarts as attempt N+1, and the stream must survive that
// window. Writes below follow the executor's ordering exactly — terminal event
// first, actions row second — and the stream must only close on the terminal
// attempt that is also the action's current attempt.
func TestWatchActionDetails_StaysOpenAcrossTimeoutRetry(t *testing.T) {
	t.Cleanup(func() { cleanupTestDB(t) })

	ctx := context.Background()
	httpClient := newClient()
	runClient := workflowconnect.NewRunServiceClient(httpClient, endpoint)
	internalClient := workflowconnect.NewInternalRunServiceClient(httpClient, endpoint)

	runID := &common.RunIdentifier{
		Org:     testOrg,
		Project: testProject,
		Domain:  testDomain,
		Name:    "r" + uniqueString(),
	}
	actionName := "action-1"
	actionID := &common.ActionIdentifier{Run: runID, Name: actionName}

	createTestAction(t, ctx, internalClient, runID, actionName, nil)

	updateStatus := func(phase common.ActionPhase, attempts uint32) {
		t.Helper()
		_, err := internalClient.UpdateActionStatus(ctx, connect.NewRequest(&workflow.UpdateActionStatusRequest{
			ActionId: actionID,
			Status: &workflow.ActionStatus{
				Phase:    phase,
				Attempts: attempts,
			},
		}))
		require.NoError(t, err)
	}

	event := func(attempt uint32, phase common.ActionPhase) {
		t.Helper()
		recordActionEvent(t, ctx, internalClient, &workflow.ActionEvent{
			Id:          actionID,
			Attempt:     attempt,
			Phase:       phase,
			Version:     0,
			UpdatedTime: timestamppb.New(time.Now()),
		})
	}

	// Attempt 1 is running.
	updateStatus(common.ActionPhase_ACTION_PHASE_RUNNING, 1)
	event(1, common.ActionPhase_ACTION_PHASE_RUNNING)

	watchCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	stream, err := runClient.WatchActionDetails(watchCtx, connect.NewRequest(&workflow.WatchActionDetailsRequest{
		ActionId: actionID,
	}))
	require.NoError(t, err)
	defer stream.Close()

	require.True(t, stream.Receive(), "initial state: %v", stream.Err())

	// Attempt 1 times out and the action retries — event first, row second, the
	// executor's ordering. The terminal TIMED_OUT event for attempt 1 lands while
	// the row still says RUNNING/1; the old attempt-only predicate closed here.
	event(1, common.ActionPhase_ACTION_PHASE_TIMED_OUT)
	updateStatus(common.ActionPhase_ACTION_PHASE_QUEUED, 2)
	event(2, common.ActionPhase_ACTION_PHASE_QUEUED)

	// Attempt 2 exhausts retries: terminal for the attempt AND the action.
	event(2, common.ActionPhase_ACTION_PHASE_TIMED_OUT)
	updateStatus(common.ActionPhase_ACTION_PHASE_TIMED_OUT, 2)

	// Drain until the server closes the stream. Notifications may coalesce, so
	// assert on what must be true of the whole: the stream survived past the
	// mid-retry terminal event (we observe attempt 2 at all), and the final
	// message is the terminal attempt 2.
	var last *workflow.ActionDetails
	sawAttempt2 := false
	for stream.Receive() {
		last = stream.Msg().Details
		for _, a := range last.GetAttempts() {
			if a.GetAttempt() == 2 {
				sawAttempt2 = true
			}
		}
	}
	require.NoError(t, stream.Err(), "stream must close cleanly, not on ctx timeout")
	require.NotNil(t, last, "expected at least one update after the mid-retry timeout")
	assert.True(t, sawAttempt2, "stream closed before the retry attempt was ever delivered")
	assert.Equal(t, common.ActionPhase_ACTION_PHASE_TIMED_OUT, last.GetStatus().GetPhase())
	assert.Equal(t, uint32(2), last.GetStatus().GetAttempts())
}

// A pod that waits for resources gets a new event every time the scheduler's message changes, so the
// QUEUED phase of one attempt can hold hundreds of events. The phases after it must still be reported.
func TestWatchActionDetails_ManyQueuedEventsKeepLaterPhases(t *testing.T) {
	t.Cleanup(func() { cleanupTestDB(t) })

	ctx := context.Background()
	httpClient := newClient()
	runClient := workflowconnect.NewRunServiceClient(httpClient, endpoint)
	internalClient := workflowconnect.NewInternalRunServiceClient(httpClient, endpoint)

	runID := &common.RunIdentifier{
		Org:     testOrg,
		Project: testProject,
		Domain:  testDomain,
		Name:    "r" + uniqueString(),
	}
	actionName := "action-1"
	actionID := &common.ActionIdentifier{Run: runID, Name: actionName}

	createTestAction(t, ctx, internalClient, runID, actionName, nil)

	queuedAt := time.Now().Add(-2 * time.Hour).Truncate(time.Microsecond)
	runningAt := queuedAt.Add(time.Hour)
	failedAt := runningAt.Add(time.Minute)

	const queuedEvents = 600
	events := make([]*workflow.ActionEvent, 0, queuedEvents+2)
	for i := range queuedEvents {
		events = append(events, &workflow.ActionEvent{
			Id:           actionID,
			Attempt:      1,
			Phase:        common.ActionPhase_ACTION_PHASE_QUEUED,
			Version:      uint32(i),
			UpdatedTime:  timestamppb.New(queuedAt),
			ReportedTime: timestamppb.New(queuedAt.Add(time.Duration(i) * time.Second)),
		})
	}
	events = append(events,
		&workflow.ActionEvent{
			Id:           actionID,
			Attempt:      1,
			Phase:        common.ActionPhase_ACTION_PHASE_RUNNING,
			UpdatedTime:  timestamppb.New(runningAt),
			ReportedTime: timestamppb.New(runningAt),
			LogInfo:      []*core.TaskLog{{Name: "log-1", Uri: "s3://logs/1"}},
		},
		&workflow.ActionEvent{
			Id:           actionID,
			Attempt:      1,
			Phase:        common.ActionPhase_ACTION_PHASE_FAILED,
			UpdatedTime:  timestamppb.New(failedAt),
			ReportedTime: timestamppb.New(failedAt),
			ErrorInfo: &workflow.ErrorInfo{
				Message: "task failed with OOM",
				Kind:    workflow.ErrorInfo_KIND_USER,
			},
		},
	)
	_, err := internalClient.RecordActionEvents(ctx, connect.NewRequest(&workflow.RecordActionEventsRequest{
		Events: events,
	}))
	require.NoError(t, err)
	_, err = internalClient.UpdateActionStatus(ctx, connect.NewRequest(&workflow.UpdateActionStatusRequest{
		ActionId: actionID,
		Status: &workflow.ActionStatus{
			Phase:    common.ActionPhase_ACTION_PHASE_FAILED,
			Attempts: 1,
		},
	}))
	require.NoError(t, err)

	watchCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	stream, err := runClient.WatchActionDetails(watchCtx, connect.NewRequest(&workflow.WatchActionDetailsRequest{
		ActionId: actionID,
	}))
	require.NoError(t, err)
	defer stream.Close()

	require.True(t, stream.Receive(), "initial state: %v", stream.Err())
	details := stream.Msg().Details
	assert.Equal(t, "task failed with OOM", details.GetErrorInfo().GetMessage())
	require.Len(t, details.GetAttempts(), 1)
	attempt := details.GetAttempts()[0]
	assert.Equal(t, common.ActionPhase_ACTION_PHASE_FAILED, attempt.GetPhase())
	assert.Equal(t, queuedAt.UnixMicro(), attempt.GetStartTime().AsTime().UnixMicro())
	assert.Equal(t, failedAt.UnixMicro(), attempt.GetEndTime().AsTime().UnixMicro())
	assert.Len(t, attempt.GetPhaseTransitions(), 3)
	require.Len(t, attempt.GetLogInfo(), 1)
	assert.Equal(t, "s3://logs/1", attempt.GetLogInfo()[0].GetUri())

	// The action is finished and its events say so, so the server ends the stream.
	assert.False(t, stream.Receive())
	assert.NoError(t, stream.Err(), "stream must close cleanly, not on ctx timeout")
}
