package impl

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/flyteorg/flyte/v2/runs/repository/interfaces"
	"github.com/flyteorg/flyte/v2/runs/repository/models"
)

func TestSaveTrigger_RetargetRefreshesPreviousVersionSummary(t *testing.T) {
	db := setupTestDB(t)
	t.Cleanup(func() {
		db.Exec("DELETE FROM trigger_revisions")
		db.Exec("DELETE FROM triggers")
	})
	taskRepo := NewTaskRepo(db)
	triggerRepo := NewTriggerRepo(db)
	ctx := context.Background()

	for _, version := range []string{"v1", "v2"} {
		require.NoError(t, taskRepo.CreateTask(ctx, &models.Task{
			TaskKey:  models.TaskKey{Project: "p", Domain: "d", Name: "t", Version: version},
			TaskSpec: []byte("{}"),
		}, nil))
	}
	triggerSummary := func(version string) (uint32, uint32) {
		got, err := taskRepo.GetTask(ctx, models.TaskKey{Project: "p", Domain: "d", Name: "t", Version: version})
		require.NoError(t, err)
		return got.TotalTriggers, got.ActiveTriggers
	}
	deploy := func(version string) {
		_, err := triggerRepo.SaveTrigger(ctx, &models.Trigger{
			Project:        "p",
			Domain:         "d",
			TaskName:       "t",
			Name:           "nightly",
			Spec:           []byte("{}"),
			AutomationSpec: []byte("{}"),
			TaskVersion:    version,
			Active:         true,
			AutomationType: "TYPE_SCHEDULE",
		}, 0)
		require.NoError(t, err)
	}

	deploy("v2")
	total, active := triggerSummary("v2")
	require.Equal(t, uint32(1), total)
	require.Equal(t, uint32(1), active)

	// Retargeting the trigger to v1 moves it off v2.
	deploy("v1")
	total, active = triggerSummary("v1")
	require.Equal(t, uint32(1), total)
	require.Equal(t, uint32(1), active)
	total, active = triggerSummary("v2")
	require.Equal(t, uint32(0), total, "v2 no longer has the trigger")
	require.Equal(t, uint32(0), active, "v2 no longer has the trigger")

	// Redeploying to the same version keeps its summary.
	deploy("v1")
	total, _ = triggerSummary("v1")
	require.Equal(t, uint32(1), total)
}

func TestSaveTrigger_ConcurrentDeploysKeepSummariesConsistent(t *testing.T) {
	db := setupTestDB(t)
	t.Cleanup(func() {
		db.Exec("DELETE FROM trigger_revisions")
		db.Exec("DELETE FROM triggers")
	})
	taskRepo := NewTaskRepo(db)
	triggerRepo := NewTriggerRepo(db)
	ctx := context.Background()

	for _, version := range []string{"v1", "v2"} {
		require.NoError(t, taskRepo.CreateTask(ctx, &models.Task{
			TaskKey:  models.TaskKey{Project: "p", Domain: "d", Name: "t", Version: version},
			TaskSpec: []byte("{}"),
		}, nil))
	}
	deploy := func(name, version string) error {
		_, err := triggerRepo.SaveTrigger(ctx, &models.Trigger{
			Project:        "p",
			Domain:         "d",
			TaskName:       "t",
			Name:           name,
			Spec:           []byte("{}"),
			AutomationSpec: []byte("{}"),
			TaskVersion:    version,
			Active:         true,
			AutomationType: "TYPE_SCHEDULE",
		}, 0)
		return err
	}
	concurrently := func(a, b func() error) {
		var wg sync.WaitGroup
		errs := make([]error, 2)
		for i, f := range []func() error{a, b} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs[i] = f()
			}()
		}
		wg.Wait()
		require.NoError(t, errs[0])
		require.NoError(t, errs[1])
	}
	requireConsistent := func() {
		for _, version := range []string{"v1", "v2"} {
			var want uint32
			require.NoError(t, db.Get(&want, `SELECT COUNT(*) FROM triggers
				WHERE project = 'p' AND domain = 'd' AND task_name = 't' AND task_version = $1 AND deleted_at IS NULL`, version))
			got, err := taskRepo.GetTask(ctx, models.TaskKey{Project: "p", Domain: "d", Name: "t", Version: version})
			require.NoError(t, err)
			require.Equal(t, want, got.TotalTriggers, "trigger summary of %s", version)
		}
	}

	require.NoError(t, deploy("a", "v1"))
	require.NoError(t, deploy("b", "v2"))
	for i := 0; i < 20; i++ {
		// Two first deployments of the same new trigger to different versions.
		fresh := fmt.Sprintf("fresh-%d", i)
		concurrently(func() error { return deploy(fresh, "v1") }, func() error { return deploy(fresh, "v2") })
		requireConsistent()

		// Two triggers retargeted in opposite directions.
		from, to := "v1", "v2"
		if i%2 == 1 {
			from, to = to, from
		}
		concurrently(func() error { return deploy("a", to) }, func() error { return deploy("b", from) })
		requireConsistent()
	}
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

func TestTriggerWriters_ConcurrentRetargetAndBulkUpdate(t *testing.T) {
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
				_, err := triggerRepo.SaveTrigger(ctx, newTrigger("a", to), 0)
				return err
			},
			func() error {
				_, err := triggerRepo.SaveTrigger(ctx, newTrigger("extra", to), 0)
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
