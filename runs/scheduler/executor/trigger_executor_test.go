package executor

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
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

// expectOwnRunLookup expects a firing at the limit to look for its own run, and answers with found.
func expectOwnRunLookup(t *testing.T, runs *workflowMocks.RunServiceHandler, name string, found ...*workflow.Run) {
	runs.EXPECT().ListRuns(mock.Anything, mock.MatchedBy(isRunLookup)).
		RunAndReturn(func(_ context.Context, req *connect.Request[workflow.ListRunsRequest]) (*connect.Response[workflow.ListRunsResponse], error) {
			require.NoError(t, req.Msg.Validate())
			require.NotNil(t, req.Msg.GetTriggerName())
			filters := req.Msg.GetRequest().GetFilters()
			require.Len(t, filters, 2)
			require.Equal(t, []string{name}, filters[0].GetValues())
			require.Equal(t, "phase", filters[1].GetField())
			require.Equal(t, []string{"1"}, filters[1].GetValues())
			return connect.NewResponse(&workflow.ListRunsResponse{Runs: found}), nil
		}).Once()
}

func isRunLookup(req *connect.Request[workflow.ListRunsRequest]) bool {
	return req.Msg.GetRequest().GetFilters()[0].GetField() == "run_name"
}

func isActiveRunCount(req *connect.Request[workflow.ListRunsRequest]) bool { return !isRunLookup(req) }

func expectActiveRuns(t *testing.T, runs *workflowMocks.RunServiceHandler, trigger *models.Trigger, limit uint32, active int) {
	runs.EXPECT().ListRuns(mock.Anything, mock.MatchedBy(isActiveRunCount)).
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
	fireTime := time.Now()
	expectActiveRuns(t, runs, trigger, 2, 2)
	expectOwnRunLookup(t, runs, runName(trigger, fireTime))

	// No CreateRun expectation: the mock fails the test if a run is created.
	require.NoError(t, NewTriggerExecutor(runs, 1, 1).Execute(t.Context(), trigger, fireTime))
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

func activeRun(name string, phase common.ActionPhase) *workflow.Run {
	return &workflow.Run{Action: &workflow.Action{
		Id:     &common.ActionIdentifier{Run: &common.RunIdentifier{Project: "p", Domain: "d", Name: name}},
		Status: &workflow.ActionStatus{Phase: phase},
	}}
}

func expectListRuns(runs *workflowMocks.RunServiceHandler, active ...*workflow.Run) {
	runs.EXPECT().ListRuns(mock.Anything, mock.MatchedBy(isActiveRunCount)).
		Return(connect.NewResponse(&workflow.ListRunsResponse{Runs: active}), nil).Once()
}

// ListRuns rejects pages above 200, so a limit above that must be counted page by page instead of
// failing every firing.
func TestExecuteCountsActiveRunsPastMaxPageSize(t *testing.T) {
	runs := workflowMocks.NewRunServiceHandler(t)
	trigger := triggerWithConcurrencyLimit(t, 250)
	var pages []*common.ListRequest
	runs.EXPECT().ListRuns(mock.Anything, mock.Anything).
		RunAndReturn(func(_ context.Context, req *connect.Request[workflow.ListRunsRequest]) (*connect.Response[workflow.ListRunsResponse], error) {
			page := req.Msg.GetRequest()
			if page.GetLimit() > 200 {
				return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid limit: exceeds maximum of 200"))
			}
			pages = append(pages, page)
			resp := &workflow.ListRunsResponse{}
			if page.GetToken() == "" {
				for i := 0; i < 200; i++ {
					resp.Runs = append(resp.Runs, &workflow.Run{})
				}
				resp.Token = "200"
				return connect.NewResponse(resp), nil
			}
			for i := 0; i < 49; i++ {
				resp.Runs = append(resp.Runs, &workflow.Run{})
			}
			return connect.NewResponse(resp), nil
		}).Times(2)
	runs.EXPECT().CreateRun(mock.Anything, mock.Anything).
		Return(connect.NewResponse(&workflow.CreateRunResponse{}), nil).Once()

	require.NoError(t, NewTriggerExecutor(runs, 1, 1).Execute(t.Context(), trigger, time.Now()))
	require.Len(t, pages, 2)
	require.Equal(t, uint32(200), pages[0].GetLimit())
	require.Equal(t, uint32(50), pages[1].GetLimit())
	require.Equal(t, "200", pages[1].GetToken())
}

// A retry of a firing whose run was stored but never enqueued must reach CreateRun, which resumes
// it; its own run must not count against it and make it skip.
func TestExecuteRetryOfExistingRunIsNotSkipped(t *testing.T) {
	runs := workflowMocks.NewRunServiceHandler(t)
	trigger := triggerWithConcurrencyLimit(t, 1)
	fireTime := time.Date(2026, 11, 17, 0, 0, 0, 0, time.UTC)
	expectListRuns(runs, activeRun(runName(trigger, fireTime), common.ActionPhase_ACTION_PHASE_QUEUED))
	runs.EXPECT().CreateRun(mock.Anything, mock.Anything).
		RunAndReturn(func(_ context.Context, req *connect.Request[workflow.CreateRunRequest]) (*connect.Response[workflow.CreateRunResponse], error) {
			require.Equal(t, runName(trigger, fireTime), req.Msg.GetRunId().GetName())
			return nil, connect.NewError(connect.CodeAlreadyExists, errors.New("run already exists"))
		}).Once()

	require.NoError(t, NewTriggerExecutor(runs, 1, 1).Execute(t.Context(), trigger, fireTime))
}

// A run left QUEUED by an interrupted CreateRun would hold its slot forever and block every later
// firing; a skipped firing asks the run service to resume it. Runs already past QUEUED are left alone.
func TestExecuteSkipResumesQueuedRunsHoldingTheLimit(t *testing.T) {
	runs := workflowMocks.NewRunServiceHandler(t)
	trigger := triggerWithConcurrencyLimit(t, 2)
	fireTime := time.Now()
	expectListRuns(runs,
		activeRun("rstuck", common.ActionPhase_ACTION_PHASE_QUEUED),
		activeRun("rrunning", common.ActionPhase_ACTION_PHASE_RUNNING))
	expectOwnRunLookup(t, runs, runName(trigger, fireTime))
	runs.EXPECT().CreateRun(mock.Anything, mock.Anything).
		RunAndReturn(func(_ context.Context, req *connect.Request[workflow.CreateRunRequest]) (*connect.Response[workflow.CreateRunResponse], error) {
			require.Equal(t, "rstuck", req.Msg.GetRunId().GetName())
			return nil, connect.NewError(connect.CodeAlreadyExists, errors.New("run already exists"))
		}).Once()

	require.NoError(t, NewTriggerExecutor(runs, 1, 1).Execute(t.Context(), trigger, fireTime))
}

// Lowering a limit can leave more runs active than are listed, so the firing's own QUEUED run may be
// missing from the list. The retry must still resume it, and not be skipped.
func TestExecuteRetryFindsItsRunBeyondALoweredLimit(t *testing.T) {
	runs := workflowMocks.NewRunServiceHandler(t)
	trigger := triggerWithConcurrencyLimit(t, 1)
	fireTime := time.Date(2026, 11, 17, 0, 0, 0, 0, time.UTC)
	own := runName(trigger, fireTime)
	expectListRuns(runs, activeRun("rother", common.ActionPhase_ACTION_PHASE_RUNNING))
	expectOwnRunLookup(t, runs, own, activeRun(own, common.ActionPhase_ACTION_PHASE_QUEUED))
	runs.EXPECT().CreateRun(mock.Anything, mock.MatchedBy(func(req *connect.Request[workflow.CreateRunRequest]) bool {
		return req.Msg.GetRunId().GetName() == own
	})).Return(nil, connect.NewError(connect.CodeAlreadyExists, errors.New("run already exists"))).Once()

	require.NoError(t, NewTriggerExecutor(runs, 1, 1).Execute(t.Context(), trigger, fireTime))
}

// A firing that cannot tell whether its run exists must fail, not be skipped as if it did not.
func TestExecuteReturnsErrorWhenItsRunCannotBeLookedUp(t *testing.T) {
	runs := workflowMocks.NewRunServiceHandler(t)
	trigger := triggerWithConcurrencyLimit(t, 1)
	expectListRuns(runs, activeRun("rother", common.ActionPhase_ACTION_PHASE_RUNNING))
	runs.EXPECT().ListRuns(mock.Anything, mock.MatchedBy(isRunLookup)).
		Return(nil, connect.NewError(connect.CodeUnavailable, errors.New("db down"))).Once()

	err := NewTriggerExecutor(runs, 1, 1).Execute(t.Context(), trigger, time.Now())
	require.ErrorContains(t, err, "db down")
}

// A live tick and a catch-up firing of the same trigger must not both see a free slot: counting
// and creating run under one lock per trigger, so max = 1 yields one run.
func TestExecuteSerializesFiringsOfTheSameTrigger(t *testing.T) {
	runs := workflowMocks.NewRunServiceHandler(t)
	trigger := triggerWithConcurrencyLimit(t, 1)

	var created, inFlight atomic.Int32
	bothListing := make(chan struct{})
	var closeOnce sync.Once
	runs.EXPECT().ListRuns(mock.Anything, mock.MatchedBy(isRunLookup)).
		Return(connect.NewResponse(&workflow.ListRunsResponse{}), nil).Once()
	runs.EXPECT().ListRuns(mock.Anything, mock.MatchedBy(isActiveRunCount)).
		RunAndReturn(func(context.Context, *connect.Request[workflow.ListRunsRequest]) (*connect.Response[workflow.ListRunsResponse], error) {
			// Read before the barrier opens, so without the lock both callers see the free slot.
			seen := created.Load()
			if inFlight.Add(1) == 2 {
				closeOnce.Do(func() { close(bothListing) })
			}
			defer inFlight.Add(-1)
			// Hold the first caller until a concurrent one arrives, or give up if none can.
			select {
			case <-bothListing:
			case <-time.After(200 * time.Millisecond):
			}
			resp := &workflow.ListRunsResponse{}
			for i := int32(0); i < seen; i++ {
				resp.Runs = append(resp.Runs, &workflow.Run{})
			}
			return connect.NewResponse(resp), nil
		})
	runs.EXPECT().CreateRun(mock.Anything, mock.Anything).
		RunAndReturn(func(context.Context, *connect.Request[workflow.CreateRunRequest]) (*connect.Response[workflow.CreateRunResponse], error) {
			created.Add(1)
			return connect.NewResponse(&workflow.CreateRunResponse{}), nil
		})

	exec := NewTriggerExecutor(runs, 100, 2)
	base := time.Date(2026, 11, 17, 0, 0, 0, 0, time.UTC)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(fireTime time.Time) {
			defer wg.Done()
			assert.NoError(t, exec.Execute(t.Context(), trigger, fireTime))
		}(base.Add(time.Duration(i) * time.Minute))
	}
	wg.Wait()
	require.Equal(t, int32(1), created.Load())
}

// Deploying a limit while a firing of the unlimited trigger is still creating its run: the first
// limited firing must wait for that run to exist, or it would count a free slot and start another.
func TestExecuteLimitWaitsForInFlightUnlimitedFiring(t *testing.T) {
	runs := workflowMocks.NewRunServiceHandler(t)
	base := time.Date(2026, 11, 17, 0, 0, 0, 0, time.UTC)
	creating, finish := make(chan struct{}), make(chan struct{})
	var created atomic.Int32
	runs.EXPECT().CreateRun(mock.Anything, mock.Anything).
		RunAndReturn(func(context.Context, *connect.Request[workflow.CreateRunRequest]) (*connect.Response[workflow.CreateRunResponse], error) {
			close(creating)
			<-finish
			created.Add(1)
			return connect.NewResponse(&workflow.CreateRunResponse{}), nil
		}).Once()
	runs.EXPECT().ListRuns(mock.Anything, mock.MatchedBy(isRunLookup)).
		Return(connect.NewResponse(&workflow.ListRunsResponse{}), nil).Once()
	runs.EXPECT().ListRuns(mock.Anything, mock.MatchedBy(isActiveRunCount)).
		RunAndReturn(func(context.Context, *connect.Request[workflow.ListRunsRequest]) (*connect.Response[workflow.ListRunsResponse], error) {
			resp := &workflow.ListRunsResponse{}
			for i := int32(0); i < created.Load(); i++ {
				resp.Runs = append(resp.Runs, &workflow.Run{})
			}
			return connect.NewResponse(resp), nil
		}).Once()

	exec := NewTriggerExecutor(runs, 100, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		assert.NoError(t, exec.Execute(t.Context(), triggerWithConcurrencyLimit(t, 0), base))
	}()
	<-creating
	go func() {
		defer wg.Done()
		assert.NoError(t, exec.Execute(t.Context(), triggerWithConcurrencyLimit(t, 1), base.Add(time.Minute)))
	}()
	time.Sleep(100 * time.Millisecond)
	close(finish)
	wg.Wait()
	require.Equal(t, int32(1), created.Load())
}

// A firing of the old, unlimited revision that was held up until the new one had fired must respect
// the new limit, or it would start a second run.
func TestExecuteOlderRevisionRespectsTheNewLimit(t *testing.T) {
	runs := workflowMocks.NewRunServiceHandler(t)
	older, newer := triggerWithConcurrencyLimit(t, 0), triggerWithConcurrencyLimit(t, 1)
	older.LatestRevision, newer.LatestRevision = 1, 2
	base := time.Date(2026, 11, 17, 0, 0, 0, 0, time.UTC)
	exec := NewTriggerExecutor(runs, 100, 2)

	expectListRuns(runs)
	runs.EXPECT().CreateRun(mock.Anything, mock.Anything).
		Return(connect.NewResponse(&workflow.CreateRunResponse{}), nil).Once()
	require.NoError(t, exec.Execute(t.Context(), newer, base.Add(time.Minute)))

	expectListRuns(runs, activeRun(runName(newer, base.Add(time.Minute)), common.ActionPhase_ACTION_PHASE_RUNNING))
	expectOwnRunLookup(t, runs, runName(older, base))
	require.NoError(t, exec.Execute(t.Context(), older, base))
}

// skippedFirings runs n firings of a trigger whose slots are all held by the given queued runs, and
// returns the runs it was asked to resume.
func skippedFirings(t *testing.T, exec func(runs *workflowMocks.RunServiceHandler) *TriggerExecutor, n int, queued ...string) []string {
	runs := workflowMocks.NewRunServiceHandler(t)
	trigger := triggerWithConcurrencyLimit(t, uint32(len(queued)))
	var active []*workflow.Run
	for _, name := range queued {
		active = append(active, activeRun(name, common.ActionPhase_ACTION_PHASE_QUEUED))
	}
	runs.EXPECT().ListRuns(mock.Anything, mock.MatchedBy(isRunLookup)).
		Return(connect.NewResponse(&workflow.ListRunsResponse{}), nil).Times(n)
	runs.EXPECT().ListRuns(mock.Anything, mock.MatchedBy(isActiveRunCount)).
		Return(connect.NewResponse(&workflow.ListRunsResponse{Runs: active}), nil).Times(n)
	var resumed []string
	runs.EXPECT().CreateRun(mock.Anything, mock.Anything).
		RunAndReturn(func(_ context.Context, req *connect.Request[workflow.CreateRunRequest]) (*connect.Response[workflow.CreateRunResponse], error) {
			resumed = append(resumed, req.Msg.GetRunId().GetName())
			return nil, connect.NewError(connect.CodeAlreadyExists, errors.New("run already exists"))
		}).Maybe()

	e := exec(runs)
	for i := 0; i < n; i++ {
		require.NoError(t, e.Execute(t.Context(), trigger, time.Now()))
	}
	return resumed
}

// A skipped firing holds the trigger's lock and one rate-limit token, so it resumes one run however
// many are queued. With no second token available, a further call would block past the deadline.
func TestExecuteResumesOneQueuedRunPerFiring(t *testing.T) {
	resumed := skippedFirings(t, func(runs *workflowMocks.RunServiceHandler) *TriggerExecutor {
		return NewTriggerExecutor(runs, 0.001, 1)
	}, 1, "r1", "r2", "r3")
	require.Equal(t, []string{"r1"}, resumed)
}

// Later firings resume the other queued runs, and none again within the interval: most queued runs
// are only waiting to start.
func TestExecuteResumesEachQueuedRunOncePerInterval(t *testing.T) {
	resumed := skippedFirings(t, func(runs *workflowMocks.RunServiceHandler) *TriggerExecutor {
		return NewTriggerExecutor(runs, 100, 5)
	}, 5, "r1", "r2", "r3")
	require.Equal(t, []string{"r1", "r2", "r3"}, resumed)
}

// With more queued runs than firings per interval, those never resumed must go before the ones due
// again, or the last ones would wait forever.
func TestNextToResumeGivesEveryRunItsTurn(t *testing.T) {
	state := &triggerState{}
	now := time.Date(2026, 11, 17, 0, 0, 0, 0, time.UTC)
	queued := []string{"r1", "r2", "r3"}
	var order []string
	for i := 0; i < 5; i++ {
		order = append(order, state.nextToResume(queued, now))
		now = now.Add(resumeInterval)
	}
	require.Equal(t, []string{"r1", "r2", "r3", "r1", "r2"}, order)

	// A run that no longer holds a slot is forgotten.
	state.nextToResume([]string{"r3"}, now)
	require.Len(t, state.resumed, 1)
}
