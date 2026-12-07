package impl

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	triggerpb "github.com/flyteorg/flyte/v2/gen/go/flyteidl2/trigger"
	"github.com/flyteorg/flyte/v2/runs/repository/interfaces"
	"github.com/flyteorg/flyte/v2/runs/repository/models"
)

func TestInsertTriggerRevision_DuplicateIsConflict(t *testing.T) {
	db := setupDB(t)
	t.Cleanup(func() { db.Exec("DELETE FROM trigger_revisions") })
	ctx := context.Background()
	trigger := &models.Trigger{Project: "p", Domain: "d", TaskName: "t", Name: "dup", LatestRevision: 1, Spec: []byte{}, AutomationSpec: []byte{}}

	insert := func() error {
		tx, err := db.BeginTxx(ctx, nil)
		require.NoError(t, err)
		defer tx.Rollback()
		if err := insertTriggerRevision(ctx, tx, trigger, triggerpb.TriggerRevisionAction_TRIGGER_REVISION_ACTION_DEPLOY); err != nil {
			return err
		}
		return tx.Commit()
	}

	require.NoError(t, insert())
	require.ErrorIs(t, insert(), interfaces.ErrTriggerRevisionConflict)
}
