package service

import (
	"context"
	"errors"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/workflow"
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
