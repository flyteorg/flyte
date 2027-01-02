package service

import (
	"context"
	"errors"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/common"
	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/workflow"
	"github.com/flyteorg/flyte/v2/runs/repository/models"
)

func TestRecordActionReturnsRepositoryFailureInBody(t *testing.T) {
	actionRepo, _, svc := newTestServiceWithTaskRepo(t)
	actionRepo.On("CreateAction", mock.Anything, mock.Anything, false).
		Return(nil, errors.New("relation \"actions\" does not exist"))

	resp, err := svc.RecordAction(context.Background(), connect.NewRequest(&workflow.RecordActionRequest{
		ActionId: testActionID,
		Parent:   "a0",
		Spec:     &workflow.RecordActionRequest_Condition{Condition: testCondition},
	}))

	require.NoError(t, err)
	assert.EqualValues(t, connect.CodeInternal, resp.Msg.GetStatus().GetCode())
}

func TestRecordAction_TraceRecordsReportedPhase(t *testing.T) {
	for _, tc := range []struct {
		name     string
		reported common.ActionPhase
		want     common.ActionPhase
	}{
		{name: "failed trace stays failed", reported: common.ActionPhase_ACTION_PHASE_FAILED, want: common.ActionPhase_ACTION_PHASE_FAILED},
		{name: "succeeded trace", reported: common.ActionPhase_ACTION_PHASE_SUCCEEDED, want: common.ActionPhase_ACTION_PHASE_SUCCEEDED},
		{name: "no phase from an older SDK", want: common.ActionPhase_ACTION_PHASE_SUCCEEDED},
	} {
		t.Run(tc.name, func(t *testing.T) {
			actionRepo, _, svc := newTestServiceWithTaskRepo(t)
			var created *models.Action
			actionRepo.On("CreateAction", mock.Anything, mock.Anything, false).
				Run(func(args mock.Arguments) { created = args.Get(1).(*models.Action) }).
				Return(&models.Action{}, nil)

			resp, err := svc.RecordAction(context.Background(), connect.NewRequest(&workflow.RecordActionRequest{
				ActionId: testActionID,
				Parent:   "a0",
				Spec:     &workflow.RecordActionRequest_Trace{Trace: &workflow.TraceAction{Name: "step", Phase: tc.reported}},
			}))

			require.NoError(t, err)
			assert.EqualValues(t, 0, resp.Msg.GetStatus().GetCode())
			require.NotNil(t, created)
			assert.Equal(t, int32(tc.want), created.Phase)
		})
	}
}
