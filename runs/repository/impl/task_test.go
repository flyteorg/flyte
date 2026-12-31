package impl

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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

func TestCreateTask_RefreshesTriggerSummaryOfEveryAffectedVersion(t *testing.T) {
	db := setupTestDB(t)
	t.Cleanup(func() {
		db.Exec("DELETE FROM trigger_revisions")
		db.Exec("DELETE FROM triggers")
	})
	repo := NewTaskRepo(db)
	ctx := context.Background()

	newTask := func(version string) *models.Task {
		return &models.Task{
			TaskKey:  models.TaskKey{Project: "p", Domain: "d", Name: "t", Version: version},
			TaskSpec: []byte(`{}`),
		}
	}
	newTrigger := func(name, version string) *models.Trigger {
		return &models.Trigger{
			Project: "p", Domain: "d", TaskName: "t", Name: name,
			Spec: []byte{}, TaskVersion: version, Active: true, AutomationType: "TYPE_SCHEDULE",
		}
	}
	totalTriggers := func(version string) uint32 {
		got, err := repo.GetTask(ctx, models.TaskKey{Project: "p", Domain: "d", Name: "t", Version: version})
		require.NoError(t, err)
		return got.TotalTriggers
	}

	require.NoError(t, repo.CreateTask(ctx, newTask("v1"), []*models.Trigger{newTrigger("moves", "v1")}))
	assert.Equal(t, uint32(1), totalTriggers("v1"))

	// Deploy v2: "pinned" stays on v1 and is listed first, "moves" follows the deployed version.
	require.NoError(t, repo.CreateTask(ctx, newTask("v2"), []*models.Trigger{
		newTrigger("pinned", "v1"),
		newTrigger("moves", "v2"),
	}))
	assert.Equal(t, uint32(1), totalTriggers("v1"), "v1 keeps only the pinned trigger")
	assert.Equal(t, uint32(1), totalTriggers("v2"), "v2 gets the trigger that followed the deploy")

	// Deploy v3 with only "moves": "pinned" is pruned and "moves" leaves v2.
	require.NoError(t, repo.CreateTask(ctx, newTask("v3"), []*models.Trigger{newTrigger("moves", "v3")}))
	assert.Equal(t, uint32(0), totalTriggers("v1"))
	assert.Equal(t, uint32(0), totalTriggers("v2"))
	assert.Equal(t, uint32(1), totalTriggers("v3"))
}

func TestCreateTask_ConcurrentDeploysOfSameTaskDoNotDeadlock(t *testing.T) {
	db := setupTestDB(t)
	t.Cleanup(func() {
		db.Exec("DELETE FROM trigger_revisions")
		db.Exec("DELETE FROM triggers")
	})
	repo := NewTaskRepo(db)
	ctx := context.Background()

	deploy := func(version string) error {
		// "pinned" always targets v1; "follows" targets the deployed version.
		return repo.CreateTask(ctx, &models.Task{
			TaskKey:  models.TaskKey{Project: "p", Domain: "d", Name: "t", Version: version},
			TaskSpec: []byte(`{}`),
		}, []*models.Trigger{
			{Project: "p", Domain: "d", TaskName: "t", Name: "pinned", Spec: []byte{}, TaskVersion: "v1", Active: true, AutomationType: "TYPE_SCHEDULE"},
			{Project: "p", Domain: "d", TaskName: "t", Name: "follows", Spec: []byte{}, TaskVersion: version, Active: true, AutomationType: "TYPE_SCHEDULE"},
		})
	}

	for i := 0; i < 10; i++ {
		var wg sync.WaitGroup
		errs := make([]error, 2)
		for j, version := range []string{"v1", "v2"} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs[j] = deploy(version)
			}()
		}
		wg.Wait()
		require.NoError(t, errs[0])
		require.NoError(t, errs[1])
	}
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

func TestTriggerWriters_WaitForTaskLock(t *testing.T) {
	db := setupTestDB(t)
	t.Cleanup(func() {
		db.Exec("DELETE FROM trigger_revisions")
		db.Exec("DELETE FROM triggers")
	})
	taskRepo := NewTaskRepo(db)
	triggerRepo := NewTriggerRepo(db)
	ctx := context.Background()

	newTrigger := func() *models.Trigger {
		return &models.Trigger{
			Project: "p", Domain: "d", TaskName: "t", Name: "nightly",
			Spec: []byte("{}"), TaskVersion: "v1", Active: true, AutomationType: "TYPE_SCHEDULE",
		}
	}
	keys := []interfaces.TriggerNameKey{
		{Project: "p", Domain: "d", TaskName: "other", Name: "nightly"},
		{Project: "p", Domain: "d", TaskName: "t", Name: "nightly"},
	}
	writers := []struct {
		name  string
		write func(ctx context.Context) error
	}{
		{"CreateTask", func(ctx context.Context) error {
			return taskRepo.CreateTask(ctx, &models.Task{
				TaskKey:  models.TaskKey{Project: "p", Domain: "d", Name: "t", Version: "v1"},
				TaskSpec: []byte("{}"),
			}, []*models.Trigger{newTrigger()})
		}},
		{"SaveTrigger", func(ctx context.Context) error {
			_, err := triggerRepo.SaveTrigger(ctx, newTrigger(), 0)
			return err
		}},
		{"UpdateTriggers", func(ctx context.Context) error { return triggerRepo.UpdateTriggers(ctx, keys, false) }},
		{"DeleteTriggers", func(ctx context.Context) error { return triggerRepo.DeleteTriggers(ctx, keys) }},
	}

	holder, err := db.BeginTxx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = holder.Rollback() }()
	require.NoError(t, lockTaskTriggers(ctx, holder, "p", "d", "t"))
	for _, w := range writers {
		waitCtx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
		require.ErrorIs(t, w.write(waitCtx), context.DeadlineExceeded, "%s must wait for the task lock", w.name)
		cancel()
	}

	require.NoError(t, holder.Rollback())
	for _, w := range writers {
		require.NoError(t, w.write(ctx), w.name)
	}
}

func TestTriggerWriters_ConcurrentWithCreateTask(t *testing.T) {
	db := setupTestDB(t)
	t.Cleanup(func() {
		db.Exec("DELETE FROM trigger_revisions")
		db.Exec("DELETE FROM triggers")
	})
	taskRepo := NewTaskRepo(db)
	triggerRepo := NewTriggerRepo(db)
	ctx := context.Background()

	newTask := func(version string) *models.Task {
		return &models.Task{
			TaskKey:  models.TaskKey{Project: "p", Domain: "d", Name: "t", Version: version},
			TaskSpec: []byte("{}"),
		}
	}
	newTrigger := func(name, version string) *models.Trigger {
		return &models.Trigger{
			Project: "p", Domain: "d", TaskName: "t", Name: name,
			Spec: []byte("{}"), TaskVersion: version, Active: true, AutomationType: "TYPE_SCHEDULE",
		}
	}
	key := func(name string) interfaces.TriggerNameKey {
		return interfaces.TriggerNameKey{Project: "p", Domain: "d", TaskName: "t", Name: name}
	}
	require.NoError(t, taskRepo.CreateTask(ctx, newTask("v1"), nil))
	require.NoError(t, taskRepo.CreateTask(ctx, newTask("v2"), nil))
	for name, version := range map[string]string{"a": "v1", "b": "v2", "c": "v1"} {
		_, err := triggerRepo.SaveTrigger(ctx, newTrigger(name, version), 0)
		require.NoError(t, err)
	}

	for i := 0; i < 30; i++ {
		to := []string{"v2", "v1"}[i%2]
		writes := []func() error{
			func() error {
				return taskRepo.CreateTask(ctx, newTask(to), []*models.Trigger{
					newTrigger("a", to), newTrigger("b", "v2"), newTrigger("c", "v1"),
				})
			},
			func() error {
				_, err := triggerRepo.SaveTrigger(ctx, newTrigger("extra", "v1"), 0)
				return err
			},
			func() error {
				return triggerRepo.UpdateTriggers(ctx, []interfaces.TriggerNameKey{key("b"), key("c")}, i%2 == 1)
			},
			func() error {
				return triggerRepo.UpdateTriggers(ctx, []interfaces.TriggerNameKey{key("c"), key("b")}, i%2 == 1)
			},
			func() error { return triggerRepo.DeleteTriggers(ctx, []interfaces.TriggerNameKey{key("extra")}) },
		}
		errs := make([]error, len(writes))
		var wg sync.WaitGroup
		for j, write := range writes {
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs[j] = write()
			}()
		}
		wg.Wait()
		for _, err := range errs {
			require.NoError(t, err)
		}

		for _, version := range []string{"v1", "v2"} {
			var want struct {
				Total  uint32 `db:"total"`
				Active uint32 `db:"active"`
			}
			require.NoError(t, db.Get(&want, `SELECT COUNT(*) AS total, COUNT(*) FILTER (WHERE active) AS active FROM triggers
				WHERE project = 'p' AND domain = 'd' AND task_name = 't' AND task_version = $1 AND deleted_at IS NULL`, version))
			got, err := taskRepo.GetTask(ctx, newTask(version).TaskKey)
			require.NoError(t, err)
			require.Equal(t, want.Total, got.TotalTriggers, "total triggers of %s", version)
			require.Equal(t, want.Active, got.ActiveTriggers, "active triggers of %s", version)
		}
	}
}
