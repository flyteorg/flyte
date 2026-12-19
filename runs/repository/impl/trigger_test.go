package impl

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/common"
	triggerpb "github.com/flyteorg/flyte/v2/gen/go/flyteidl2/trigger"
	"github.com/flyteorg/flyte/v2/runs/repository/interfaces"
	"github.com/flyteorg/flyte/v2/runs/repository/models"
)

func TestListTriggerRevisions_AppliesFiltersAndSort(t *testing.T) {
	db := setupDB(t)
	t.Cleanup(func() {
		db.Exec("DELETE FROM trigger_revisions")
		db.Exec("DELETE FROM triggers")
	})

	repo := NewTriggerRepo(db)
	ctx := context.Background()
	key := interfaces.NewTriggerNameKey("p", "d", "task", "trig")

	_, err := repo.SaveTrigger(ctx, &models.Trigger{
		Project: key.Project, Domain: key.Domain, TaskName: key.TaskName, Name: key.Name,
		TaskVersion: "v1", Active: true, AutomationType: "TYPE_SCHEDULE",
		Spec: []byte{}, AutomationSpec: []byte{},
	}, 0)
	require.NoError(t, err)
	require.NoError(t, repo.UpdateTriggers(ctx, []interfaces.TriggerNameKey{key}, false))
	require.NoError(t, repo.UpdateTriggers(ctx, []interfaces.TriggerNameKey{key}, true))

	list := func(req *common.ListRequest) []uint64 {
		input, err := NewListResourceInputFromProto(req, models.TriggerRevisionColumns)
		require.NoError(t, err)
		revs, err := repo.ListTriggerRevisions(ctx, key.Project, key.Domain, key.TaskName, key.Name, input)
		require.NoError(t, err)
		out := make([]uint64, 0, len(revs))
		for _, r := range revs {
			out = append(out, r.Revision)
		}
		return out
	}

	require.Equal(t, []uint64{3, 2, 1}, list(nil))
	require.Equal(t, []uint64{1, 2, 3}, list(&common.ListRequest{
		SortByFields: []*common.Sort{{Key: "revision", Direction: common.Sort_ASCENDING}},
	}))
	require.Equal(t, []uint64{2}, list(&common.ListRequest{
		Filters: []*common.Filter{{
			Function: common.Filter_EQUAL,
			Field:    "action",
			Values:   []string{triggerpb.TriggerRevisionAction_TRIGGER_REVISION_ACTION_DEACTIVATE.String()},
		}},
	}))
}
