package impl

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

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
