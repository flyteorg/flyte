package impl

import (
	"context"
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
