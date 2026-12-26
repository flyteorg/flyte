package impl

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	taskpb "github.com/flyteorg/flyte/v2/gen/go/flyteidl2/task"
	triggerpb "github.com/flyteorg/flyte/v2/gen/go/flyteidl2/trigger"
	"github.com/flyteorg/flyte/v2/runs/repository/interfaces"
	"github.com/flyteorg/flyte/v2/runs/repository/models"
)

func setupDB(t *testing.T) *sqlx.DB {
	t.Helper()
	return testDB
}

func setupTestDB(t *testing.T) *sqlx.DB {
	db := setupDB(t)
	t.Cleanup(func() {
		db.Exec("DELETE FROM task_specs")
		db.Exec("DELETE FROM tasks")
	})
	return db
}

func TestCreateTask(t *testing.T) {
	db := setupTestDB(t)
	repo := NewTaskRepo(db)
	ctx := context.Background()

	task := &models.Task{
		TaskKey: models.TaskKey{
			Project: "test-project",
			Domain:  "test-domain",
			Name:    "test-task",
			Version: "v1",
		},
		Environment:  "production",
		FunctionName: "my_function",
		DeployedBy:   "user@example.com",
		TaskSpec:     []byte(`{"type": "python"}`),
	}

	startTime := time.Now()
	err := repo.CreateTask(ctx, task, nil)
	assert.NoError(t, err)

	retrieved, err := repo.GetTask(ctx, task.TaskKey)
	require.NoError(t, err)
	assert.Equal(t, task.Environment, retrieved.Environment)
	assert.Equal(t, task.FunctionName, retrieved.FunctionName)
	assert.WithinDuration(t, startTime, retrieved.CreatedAt, 1*time.Second, "created_at should be close to now")
	assert.Equal(t, retrieved.CreatedAt, retrieved.UpdatedAt, "created_at and updated_at should be equal")
}

func TestGetTask_NotFound(t *testing.T) {
	db := setupTestDB(t)
	repo := NewTaskRepo(db)
	ctx := context.Background()

	key := models.TaskKey{
		Project: "test",
		Domain:  "test",
		Name:    "test",
		Version: "v1",
	}

	_, err := repo.GetTask(ctx, key)
	assert.ErrorIs(t, err, interfaces.ErrTaskNotFound)
}

func TestListTasks(t *testing.T) {
	db := setupTestDB(t)
	repo := NewTaskRepo(db)
	ctx := context.Background()

	task1 := &models.Task{
		TaskKey: models.TaskKey{
			Project: "proj1",
			Domain:  "domain1",
			Name:    "task1",
			Version: "v1",
		},
		Environment: "prod",
		TaskSpec:    []byte("{}"),
	}

	task2 := &models.Task{
		TaskKey: models.TaskKey{
			Project: "proj1",
			Domain:  "domain1",
			Name:    "task2",
			Version: "v1",
		},
		Environment: "dev",
		TaskSpec:    []byte("{}"),
	}

	require.NoError(t, repo.CreateTask(ctx, task1, nil))
	require.NoError(t, repo.CreateTask(ctx, task2, nil))

	result, err := repo.ListTasks(ctx, interfaces.ListResourceInput{
		Limit:  10,
		Offset: 0,
	})

	require.NoError(t, err)
	assert.Len(t, result.Tasks, 2)
	assert.Equal(t, uint32(2), result.Total)
}

func TestCreateTaskSpec(t *testing.T) {
	db := setupTestDB(t)
	repo := NewTaskRepo(db)
	ctx := context.Background()

	spec := &models.TaskSpec{
		Digest: "abc123",
		Spec:   []byte(`{"task": "spec"}`),
	}

	err := repo.CreateTaskSpec(ctx, spec)
	assert.NoError(t, err)

	retrieved, err := repo.GetTaskSpec(ctx, "abc123")
	require.NoError(t, err)
	assert.Equal(t, spec.Digest, retrieved.Digest)
	assert.Equal(t, spec.Spec, retrieved.Spec)
}

func TestCreateTask_UpdatePreservesCreatedAt(t *testing.T) {
	db := setupTestDB(t)
	repo := NewTaskRepo(db)
	ctx := context.Background()

	task := &models.Task{
		TaskKey: models.TaskKey{
			Project: "test-project",
			Domain:  "test-domain",
			Name:    "test-task",
			Version: "v1",
		},
		Environment:  "production",
		FunctionName: "original_function",
		TaskSpec:     []byte(`{}`),
	}

	err := repo.CreateTask(ctx, task, nil)
	require.NoError(t, err)

	original, err := repo.GetTask(ctx, task.TaskKey)
	require.NoError(t, err)

	time.Sleep(100 * time.Millisecond)

	task.FunctionName = "updated_function"
	err = repo.CreateTask(ctx, task, nil)
	require.NoError(t, err)

	updated, err := repo.GetTask(ctx, task.TaskKey)
	require.NoError(t, err)

	assert.Equal(t, original.CreatedAt, updated.CreatedAt, "create time shouldn't change")
	assert.True(t, updated.UpdatedAt.After(original.UpdatedAt))
	assert.Equal(t, "updated_function", updated.FunctionName)
}

func setupTriggerTestDB(t *testing.T) *sqlx.DB {
	db := setupTestDB(t)
	t.Cleanup(func() {
		db.Exec("DELETE FROM trigger_revisions")
		db.Exec("DELETE FROM triggers")
	})
	return db
}

func newTaskTrigger(name, version string, active bool) *models.Trigger {
	return newTaskTriggerWithConfig(name, version, active, "nightly run", "0 0 * * ? *")
}

// newTaskTriggerWithConfig builds a trigger as buildTriggerModels does, with the given
// description (part of the spec) and cron expression (part of the automation spec).
func newTaskTriggerWithConfig(name, version string, active bool, description, cron string) *models.Trigger {
	spec, err := proto.Marshal(&triggerpb.TriggerSpec{
		Active:      active,
		TaskVersion: version,
		Description: description,
	})
	if err != nil {
		panic(err)
	}
	automation, err := proto.Marshal(&taskpb.TriggerAutomationSpec{
		Type: taskpb.TriggerAutomationSpecType_TYPE_SCHEDULE,
		Automation: &taskpb.TriggerAutomationSpec_Schedule{Schedule: &taskpb.Schedule{
			Expression: &taskpb.Schedule_Cron{Cron: &taskpb.Cron{Expression: cron}},
		}},
	})
	if err != nil {
		panic(err)
	}
	return &models.Trigger{
		Project:        "trigger-project",
		Domain:         "trigger-domain",
		TaskName:       "trigger-task",
		Name:           name,
		TaskVersion:    version,
		Active:         active,
		Spec:           spec,
		AutomationSpec: automation,
		AutomationType: taskpb.TriggerAutomationSpecType_TYPE_SCHEDULE.String(),
	}
}

// deployTaskVersion deploys a version of the task with the given triggers, as DeployTask does.
func deployTaskVersion(t *testing.T, repo interfaces.TaskRepo, version string, triggers ...*models.Trigger) {
	t.Helper()
	task := &models.Task{
		TaskKey: models.TaskKey{
			Project: "trigger-project",
			Domain:  "trigger-domain",
			Name:    "trigger-task",
			Version: version,
		},
		TaskSpec: []byte(`{}`),
	}
	require.NoError(t, repo.CreateTask(context.Background(), task, triggers))
}

func triggerKey(name string) interfaces.TriggerNameKey {
	return interfaces.TriggerNameKey{
		Project:  "trigger-project",
		Domain:   "trigger-domain",
		TaskName: "trigger-task",
		Name:     name,
	}
}

func TestCreateTask_RedeployTrigger(t *testing.T) {
	tests := []struct {
		name          string
		activeBefore  bool
		redeployed    bool
		description   string
		cron          string
		wantVersion   string
		wantActive    bool
		wantRevisions int
	}{
		{
			// auto_activate=False must not move or deactivate a running trigger whose config is unchanged.
			name:          "inactive redeploy with same config keeps an active trigger on its version",
			activeBefore:  true,
			redeployed:    false,
			wantVersion:   "v1",
			wantActive:    true,
			wantRevisions: 1,
		},
		{
			// A changed spec may not fit the version the trigger runs, so the trigger is deactivated.
			name:          "inactive redeploy with changed spec deactivates an active trigger",
			activeBefore:  true,
			redeployed:    false,
			description:   "nightly run with new inputs",
			wantVersion:   "v2",
			wantActive:    false,
			wantRevisions: 2,
		},
		{
			name:          "inactive redeploy with changed schedule deactivates an active trigger",
			activeBefore:  true,
			redeployed:    false,
			cron:          "0 6 * * ? *",
			wantVersion:   "v2",
			wantActive:    false,
			wantRevisions: 2,
		},
		{
			name:          "inactive redeploy moves an inactive trigger",
			activeBefore:  false,
			redeployed:    false,
			wantVersion:   "v2",
			wantActive:    false,
			wantRevisions: 2,
		},
		{
			name:          "active redeploy moves an active trigger",
			activeBefore:  true,
			redeployed:    true,
			wantVersion:   "v2",
			wantActive:    true,
			wantRevisions: 2,
		},
		{
			name:          "active redeploy activates an inactive trigger",
			activeBefore:  false,
			redeployed:    true,
			wantVersion:   "v2",
			wantActive:    true,
			wantRevisions: 2,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := setupTriggerTestDB(t)
			taskRepo := NewTaskRepo(db)
			triggerRepo := NewTriggerRepo(db)
			ctx := context.Background()

			original := newTaskTrigger("nightly", "v1", tt.activeBefore)
			deployTaskVersion(t, taskRepo, "v1", original)

			redeploy := newTaskTrigger("nightly", "v2", tt.redeployed)
			if tt.description != "" || tt.cron != "" {
				description, cron := "nightly run", "0 0 * * ? *"
				if tt.description != "" {
					description = tt.description
				}
				if tt.cron != "" {
					cron = tt.cron
				}
				redeploy = newTaskTriggerWithConfig("nightly", "v2", tt.redeployed, description, cron)
			}
			deployTaskVersion(t, taskRepo, "v2", redeploy)

			trigger, err := triggerRepo.GetTrigger(ctx, triggerKey("nightly"))
			require.NoError(t, err)
			assert.Equal(t, tt.wantVersion, trigger.TaskVersion)
			assert.Equal(t, tt.wantActive, trigger.Active)
			assert.Equal(t, uint64(tt.wantRevisions), trigger.LatestRevision)

			revisions, err := triggerRepo.ListTriggerRevisions(ctx,
				"trigger-project", "trigger-domain", "trigger-task", "nightly", interfaces.ListResourceInput{Limit: 10})
			require.NoError(t, err)
			assert.Len(t, revisions, tt.wantRevisions)
		})
	}
}

func TestCreateTask_RedeployPrunesDetachedTriggers(t *testing.T) {
	db := setupTriggerTestDB(t)
	taskRepo := NewTaskRepo(db)
	triggerRepo := NewTriggerRepo(db)
	ctx := context.Background()

	deployTaskVersion(t, taskRepo, "v1",
		newTaskTrigger("kept", "v1", true),
		newTaskTrigger("dropped", "v1", true))
	deployTaskVersion(t, taskRepo, "v2", newTaskTrigger("kept", "v2", false))

	kept, err := triggerRepo.GetTrigger(ctx, triggerKey("kept"))
	require.NoError(t, err)
	assert.Equal(t, "v1", kept.TaskVersion)
	assert.True(t, kept.Active)

	_, err = triggerRepo.GetTrigger(ctx, triggerKey("dropped"))
	assert.ErrorIs(t, err, sql.ErrNoRows)
}
