package service

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/common"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/core"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/project"
	projectMocks "github.com/flyteorg/flyte/v2/gen/go/flyteidl2/project/projectconnect/mocks"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/task"
	triggerpb "github.com/flyteorg/flyte/v2/gen/go/flyteidl2/trigger"
	runsmigrations "github.com/flyteorg/flyte/v2/runs/migrations"
	"github.com/flyteorg/flyte/v2/runs/repository/impl"
	"github.com/flyteorg/flyte/v2/runs/repository/interfaces"
	mocks "github.com/flyteorg/flyte/v2/runs/repository/mocks"
	"github.com/flyteorg/flyte/v2/runs/repository/models"
)

func cronAutomation(kickoffArg string) *task.TriggerAutomationSpec {
	return &task.TriggerAutomationSpec{
		Automation: &task.TriggerAutomationSpec_Schedule{
			Schedule: &task.Schedule{
				Expression:          &task.Schedule_Cron{Cron: &task.Cron{Expression: "0 0 * * *"}},
				KickoffTimeInputArg: kickoffArg,
			},
		},
	}
}

func TestValidateCronExpression(t *testing.T) {
	tests := []struct {
		name     string
		schedule *task.Schedule
		wantErr  bool
	}{
		{
			name: "structured cron with timezone",
			schedule: &task.Schedule{
				Expression: &task.Schedule_Cron{Cron: &task.Cron{
					Expression: "0 9 * * *",
					Timezone:   "America/Los_Angeles",
				}},
			},
		},
		{
			name: "invalid structured cron",
			schedule: &task.Schedule{
				Expression: &task.Schedule_Cron{Cron: &task.Cron{Expression: "invalid"}},
			},
			wantErr: true,
		},
		{
			name: "legacy cron",
			schedule: &task.Schedule{
				Expression: &task.Schedule_CronExpression{CronExpression: "0 9 * * *"},
			},
		},
		{
			name: "invalid legacy cron",
			schedule: &task.Schedule{
				Expression: &task.Schedule_CronExpression{CronExpression: "invalid"},
			},
			wantErr: true,
		},
		{
			name: "empty structured cron",
			schedule: &task.Schedule{
				Expression: &task.Schedule_Cron{Cron: &task.Cron{}},
			},
			wantErr: true,
		},
		{
			name: "fixed rate",
			schedule: &task.Schedule{
				Expression: &task.Schedule_Rate{Rate: &task.FixedRate{Value: 7, Unit: task.FixedRateUnit_FIXED_RATE_UNIT_DAY}},
			},
		},
		{
			name: "fixed rate overflowing duration",
			schedule: &task.Schedule{
				Expression: &task.Schedule_Rate{Rate: &task.FixedRate{Value: 200000, Unit: task.FixedRateUnit_FIXED_RATE_UNIT_DAY}},
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := &task.TriggerAutomationSpec{
				Automation: &task.TriggerAutomationSpec_Schedule{
					Schedule: tt.schedule,
				},
			}
			err := validateCronExpression("trigger", spec)
			if tt.wantErr {
				require.Error(t, err)
				assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
				return
			}
			require.NoError(t, err)
		})
	}
}

// buildTriggerModels maps an offloaded embedded trigger's inputs into the TriggerSpec input_wrapper.
func TestBuildTriggerModels_OffloadedInputs(t *testing.T) {
	taskId := &task.TaskIdentifier{Project: "p", Domain: "d", Name: "t", Version: "v1"}
	offloaded := &common.OffloadedInputData{Uri: "offloaded-inputs/hash123", InputsHash: "hash123"}
	tts := []*task.TaskTrigger{{
		Name:           "trig",
		Spec:           &task.TaskTriggerSpec{InputWrapper: &task.TaskTriggerSpec_OffloadedInputData{OffloadedInputData: offloaded}},
		AutomationSpec: cronAutomation(""),
	}}

	triggerModels, err := buildTriggerModels(context.Background(), taskId, tts)
	require.NoError(t, err)
	require.Len(t, triggerModels, 1)

	var spec triggerpb.TriggerSpec
	require.NoError(t, proto.Unmarshal(triggerModels[0].Spec, &spec))
	assert.Equal(t, "offloaded-inputs/hash123", spec.GetOffloadedInputData().GetUri())
	assert.Nil(t, spec.GetInputs())
}

func TestDeployTask(t *testing.T) {
	ctx := context.Background()
	mockRepo := mocks.NewRepository(t)
	mockTaskRepo := mocks.NewTaskRepo(t)
	mockProjectClient := projectMocks.NewProjectServiceClient(t)

	mockRepo.EXPECT().TaskRepo().Return(mockTaskRepo)
	mockTaskRepo.EXPECT().CreateTask(ctx, mock.AnythingOfType("*models.Task"), mock.Anything).Return(nil)
	mockProjectClient.EXPECT().GetProject(ctx, mock.MatchedBy(func(req *connect.Request[project.GetProjectRequest]) bool {
		return req.Msg.GetId() == "test-project"
	})).Return(connect.NewResponse(&project.GetProjectResponse{}), nil)

	service := NewTaskService(mockRepo, mockProjectClient)

	req := &task.DeployTaskRequest{
		TaskId: &task.TaskIdentifier{
			Org:     "test-org",
			Project: "test-project",
			Domain:  "test-domain",
			Name:    "test-task",
			Version: "v1",
		},
		Spec: &task.TaskSpec{
			Environment: &task.Environment{
				Name: "prod",
			},
		},
	}

	resp, err := service.DeployTask(ctx, connect.NewRequest(req))
	require.NoError(t, err)
	assert.NotNil(t, resp)
}

func TestGetTaskDetails(t *testing.T) {
	ctx := context.Background()
	mockRepo := mocks.NewRepository(t)
	mockTaskRepo := mocks.NewTaskRepo(t)

	spec := &task.TaskSpec{
		Environment: &task.Environment{Name: "prod"},
	}
	specBytes, _ := proto.Marshal(spec)

	taskModel := &models.Task{
		TaskKey: models.TaskKey{
			Project: "test-project",
			Domain:  "test-domain",
			Name:    "test-task",
			Version: "v1",
		},
		Environment:  "prod",
		FunctionName: "test_func",
		TaskSpec:     specBytes,
		CreatedAt:    time.Now(),
	}

	mockRepo.EXPECT().TaskRepo().Return(mockTaskRepo)
	mockTaskRepo.EXPECT().GetTask(ctx, mock.AnythingOfType("models.TaskKey")).Return(taskModel, nil)

	service := NewTaskService(mockRepo, nil)

	req := &task.GetTaskDetailsRequest{
		TaskId: &task.TaskIdentifier{
			Org:     "test-org",
			Project: "test-project",
			Domain:  "test-domain",
			Name:    "test-task",
			Version: "v1",
		},
	}

	resp, err := service.GetTaskDetails(ctx, connect.NewRequest(req))
	require.NoError(t, err)
	assert.NotNil(t, resp)
	assert.NotNil(t, resp.Msg.Details)
	assert.Equal(t, "", resp.Msg.Details.TaskId.Org)
}

func TestListTasks(t *testing.T) {
	ctx := context.Background()
	mockRepo := mocks.NewRepository(t)
	mockTaskRepo := mocks.NewTaskRepo(t)

	taskModels := []*models.Task{
		{
			TaskKey: models.TaskKey{
				Project: "test-project",
				Domain:  "test-domain",
				Name:    "task1",
				Version: "v1",
			},
			FunctionName: "func1",
			CreatedAt:    time.Now(),
		},
	}

	result := &models.TaskListResult{
		Tasks:         taskModels,
		Total:         1,
		FilteredTotal: 1,
	}

	mockRepo.EXPECT().TaskRepo().Return(mockTaskRepo)
	mockTaskRepo.EXPECT().ListTasks(ctx, mock.AnythingOfType("interfaces.ListResourceInput")).Return(result, nil)

	service := NewTaskService(mockRepo, nil)

	req := &task.ListTasksRequest{
		ScopeBy: &task.ListTasksRequest_Org{
			Org: "test-org",
		},
		Request: &common.ListRequest{
			Limit: 10,
		},
	}

	resp, err := service.ListTasks(ctx, connect.NewRequest(req))
	require.NoError(t, err)
	assert.NotNil(t, resp)
	assert.Len(t, resp.Msg.Tasks, 1)
	assert.NotNil(t, resp.Msg.Metadata)
	assert.Equal(t, uint32(1), resp.Msg.Metadata.Total)
}

func TestListTasks_IsEntrypointKnownFilter(t *testing.T) {
	ctx := context.Background()
	t.Cleanup(func() { testDB.Exec("DELETE FROM tasks") })

	mockRepo := mocks.NewRepository(t)
	mockRepo.EXPECT().TaskRepo().Return(impl.NewTaskRepo(testDB))
	mockProjectClient := projectMocks.NewProjectServiceClient(t)
	mockProjectClient.EXPECT().GetProject(ctx, mock.Anything).Return(connect.NewResponse(&project.GetProjectResponse{}), nil)
	service := NewTaskService(mockRepo, mockProjectClient)

	deploy := func(name, version string, isEntrypoint bool) {
		_, err := service.DeployTask(ctx, connect.NewRequest(&task.DeployTaskRequest{
			TaskId: &task.TaskIdentifier{Project: "p", Domain: "d", Name: name, Version: version},
			Spec: &task.TaskSpec{TaskTemplate: &core.TaskTemplate{
				Metadata: &core.TaskMetadata{IsEntrypoint: isEntrypoint},
			}},
		}))
		require.NoError(t, err)
	}
	deploy("env.driver", "v1", true)
	deploy("env.helper", "v1", false)
	// env.flip was an entrypoint at v1 but its latest version, v2, is not.
	deploy("env.flip", "v1", true)
	deploy("env.flip", "v2", false)
	_, err := testDB.Exec("UPDATE tasks SET created_at = created_at - INTERVAL '1 hour' WHERE name = 'env.flip' AND version = 'v1'")
	require.NoError(t, err)

	// Versions written without the column, before it existed or by an old replica during a rolling
	// upgrade, hold NULL until they are backfilled from task_spec; an undecodable spec is backfilled
	// as not an entrypoint.
	legacySpec, err := proto.Marshal(&task.TaskSpec{TaskTemplate: &core.TaskTemplate{
		Metadata: &core.TaskMetadata{IsEntrypoint: true},
	}})
	require.NoError(t, err)
	for name, spec := range map[string][]byte{"env.legacy_driver": legacySpec, "env.legacy_broken": []byte("not a proto")} {
		_, err = testDB.Exec(`INSERT INTO tasks (project, domain, name, version, task_spec, is_entrypoint)
			VALUES ('p', 'd', $1, 'v1', $2, NULL)`, name, spec)
		require.NoError(t, err)
	}

	list := func(isEntrypoint bool) ([]string, uint32) {
		resp, err := service.ListTasks(ctx, connect.NewRequest(&task.ListTasksRequest{
			ScopeBy: &task.ListTasksRequest_ProjectId{ProjectId: &common.ProjectIdentifier{Name: "p", Domain: "d"}},
			Request: &common.ListRequest{Limit: 10},
			KnownFilters: []*task.ListTasksRequest_KnownFilter{
				{FilterBy: &task.ListTasksRequest_KnownFilter_IsEntrypoint{IsEntrypoint: isEntrypoint}},
			},
		}))
		require.NoError(t, err)
		names := make([]string, 0, len(resp.Msg.GetTasks()))
		for _, tk := range resp.Msg.GetTasks() {
			names = append(names, tk.GetTaskId().GetName())
		}
		return names, resp.Msg.GetMetadata().GetFilteredTotal()
	}
	names, filteredTotal := list(true)
	assert.ElementsMatch(t, []string{"env.driver", "env.legacy_driver"}, names)
	assert.Equal(t, uint32(2), filteredTotal)
	names, filteredTotal = list(false)
	assert.ElementsMatch(t, []string{"env.helper", "env.flip", "env.legacy_broken"}, names)
	assert.Equal(t, uint32(3), filteredTotal)
}

// A replica from before is_entrypoint is redeploying a version whose flag is still NULL. The list must
// wait for that version and read its new spec, not leave the task out.
func TestListTasks_WaitsForLockedRowsWithoutEntrypoint(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	t.Cleanup(func() { testDB.Exec("DELETE FROM tasks") })
	spec := func(isEntrypoint bool) []byte {
		b, err := proto.Marshal(&task.TaskSpec{TaskTemplate: &core.TaskTemplate{
			Metadata: &core.TaskMetadata{IsEntrypoint: isEntrypoint},
		}})
		require.NoError(t, err)
		return b
	}
	redeploy := func(project, name, version string) *sqlx.Tx {
		_, err := testDB.Exec("INSERT INTO tasks (project, domain, name, version, task_spec) VALUES ($1, 'd', $2, $3, $4)",
			project, name, version, spec(false))
		require.NoError(t, err)
		tx, err := testDB.Beginx()
		require.NoError(t, err)
		_, err = tx.Exec("UPDATE tasks SET task_spec = $4 WHERE project = $1 AND name = $2 AND version = $3", project, name, version, spec(true))
		require.NoError(t, err)
		return tx
	}
	// Never committed: none of these can change the list, so they must not hold it up.
	for _, key := range [][3]string{{"other", "driver", "v1"}, {"p", "filtered_out", "v1"}, {"p", "driver", "v1"}} {
		tx := redeploy(key[0], key[1], key[2])
		defer func() { _ = tx.Rollback() }()
	}
	needed := redeploy("p", "driver", "v2")
	defer func() { _ = needed.Rollback() }()

	type result struct {
		list *models.TaskListResult
		err  error
	}
	done := make(chan result, 1)
	go func() {
		list, err := impl.NewTaskRepo(testDB).ListTasks(ctx, interfaces.ListResourceInput{
			ScopeByFilter: impl.NewEqualFilter("project", "p"), Filter: impl.NewEqualFilter("name", "driver"),
			LatestVersionFilter: impl.NewEqualFilter("is_entrypoint", true), Limit: 10,
		})
		done <- result{list, err}
	}()
	select {
	case r := <-done:
		require.NoError(t, r.err)
		t.Fatalf("listed %d tasks without waiting for the locked one", r.list.FilteredTotal)
	case <-time.After(300 * time.Millisecond):
	}
	require.NoError(t, needed.Commit())

	r := <-done
	require.NoError(t, r.err)
	require.Len(t, r.list.Tasks, 1)
	assert.Equal(t, "v2", r.list.Tasks[0].Version)
	assert.Equal(t, uint32(1), r.list.FilteredTotal)
}

func TestListTasks_CountsWithoutMatchingRows(t *testing.T) {
	ctx := context.Background()
	t.Cleanup(func() { testDB.Exec("DELETE FROM tasks") })
	repo := impl.NewTaskRepo(testDB)
	for _, name := range []string{"a", "b"} {
		require.NoError(t, repo.CreateTask(ctx, &models.Task{
			TaskKey:      models.TaskKey{Project: "p", Domain: "d", Name: name, Version: "v1"},
			TaskSpec:     []byte{},
			IsEntrypoint: sql.NullBool{Valid: true},
		}, nil))
	}
	scope := impl.NewEqualFilter("project", "p")

	noMatch, err := repo.ListTasks(ctx, interfaces.ListResourceInput{
		ScopeByFilter: scope, LatestVersionFilter: impl.NewEqualFilter("is_entrypoint", true), Limit: 10,
	})
	require.NoError(t, err)
	assert.Empty(t, noMatch.Tasks)
	assert.Equal(t, uint32(0), noMatch.FilteredTotal)
	assert.Equal(t, uint32(2), noMatch.Total)

	pastTheEnd, err := repo.ListTasks(ctx, interfaces.ListResourceInput{
		ScopeByFilter: scope, LatestVersionFilter: impl.NewEqualFilter("is_entrypoint", false), Limit: 10, Offset: 10,
	})
	require.NoError(t, err)
	assert.Empty(t, pastTheEnd.Tasks)
	assert.Equal(t, uint32(2), pastTheEnd.FilteredTotal)
	assert.Equal(t, uint32(2), pastTheEnd.Total)
}

// A filter with an OR must still see only the latest version of each task.
func TestListTasks_LatestVersionFilterWithOr(t *testing.T) {
	ctx := context.Background()
	t.Cleanup(func() { testDB.Exec("DELETE FROM tasks") })
	for i, version := range []string{"v1", "v2"} {
		_, err := testDB.Exec(`INSERT INTO tasks (project, domain, name, version, task_spec, is_entrypoint, created_at)
			VALUES ('p', 'd', 'a', $1, '', true, NOW() + $2 * INTERVAL '1 minute')`, version, i)
		require.NoError(t, err)
	}
	list, err := impl.NewTaskRepo(testDB).ListTasks(ctx, interfaces.ListResourceInput{
		LatestVersionFilter: impl.NewEqualFilter("version", "none").Or(impl.NewEqualFilter("is_entrypoint", true)), Limit: 10,
	})
	require.NoError(t, err)
	require.Len(t, list.Tasks, 1)
	assert.Equal(t, "v2", list.Tasks[0].Version)
	assert.Equal(t, uint32(1), list.FilteredTotal)
}

// Of two versions created at the same time, the check for NULL flags and the list must pick the same
// one, or the list drops the task.
func TestListTasks_EntrypointWithEqualCreationTimes(t *testing.T) {
	ctx := context.Background()
	t.Cleanup(func() { testDB.Exec("DELETE FROM tasks") })
	for version, isEntrypoint := range map[string]any{"v1": true, "v2": nil, "v3": true, "v4": nil} {
		_, err := testDB.Exec(`INSERT INTO tasks (project, domain, name, version, task_spec, is_entrypoint, created_at)
			VALUES ('p', 'd', 'a', $1, '', $2, '2026-01-01')`, version, isEntrypoint)
		require.NoError(t, err)
	}
	list, err := impl.NewTaskRepo(testDB).ListTasks(ctx, interfaces.ListResourceInput{
		LatestVersionFilter: impl.NewEqualFilter("is_entrypoint", false), Limit: 10,
	})
	require.NoError(t, err)
	require.Len(t, list.Tasks, 1)
	assert.Equal(t, "v4", list.Tasks[0].Version)
}

func TestBackfillTaskEntrypoints_SeveralBatches(t *testing.T) {
	ctx := context.Background()
	t.Cleanup(func() { testDB.Exec("DELETE FROM tasks") })
	entrypointSpec, err := proto.Marshal(&task.TaskSpec{TaskTemplate: &core.TaskTemplate{
		Metadata: &core.TaskMetadata{IsEntrypoint: true},
	}})
	require.NoError(t, err)
	_, err = testDB.Exec(`INSERT INTO tasks (project, domain, name, version, task_spec)
		SELECT 'p', 'd', 't' || i % 7, 'v' || i, $1 FROM generate_series(1, 1201) AS i`, entrypointSpec)
	require.NoError(t, err)

	// Through RunMigrations, to cover that it runs the backfill.
	require.NoError(t, runsmigrations.RunMigrations(ctx, testDB))

	var filled int
	require.NoError(t, testDB.Get(&filled, "SELECT COUNT(*) FROM tasks WHERE is_entrypoint"))
	assert.Equal(t, 1201, filled)
}

func TestListVersions(t *testing.T) {
	ctx := context.Background()
	mockRepo := mocks.NewRepository(t)
	mockTaskRepo := mocks.NewTaskRepo(t)

	now := time.Now()
	versions := []*models.TaskVersion{
		{
			Version:   "v1",
			CreatedAt: now,
		},
		{
			Version:   "v2",
			CreatedAt: now.Add(time.Hour),
		},
	}

	mockRepo.EXPECT().TaskRepo().Return(mockTaskRepo)
	mockTaskRepo.EXPECT().ListVersions(ctx, mock.AnythingOfType("interfaces.ListResourceInput")).Return(versions, nil)

	service := NewTaskService(mockRepo, nil)

	req := &task.ListVersionsRequest{
		TaskName: &task.TaskName{
			Org:     "test-org",
			Project: "test-project",
			Domain:  "test-domain",
			Name:    "test-task",
		},
		Request: &common.ListRequest{
			Limit: 10,
		},
	}

	resp, err := service.ListVersions(ctx, connect.NewRequest(req))
	require.NoError(t, err)
	assert.NotNil(t, resp)
	assert.Len(t, resp.Msg.Versions, 2)
	assert.Equal(t, "v1", resp.Msg.Versions[0].Version)
	assert.Equal(t, "v2", resp.Msg.Versions[1].Version)
}
